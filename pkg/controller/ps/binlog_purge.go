package ps

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	k8sutil "github.com/percona/percona-server-mysql-operator/pkg/util/k8s"
)

//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete

// Reasons of the binlog purge events. Apart from BinlogPurgeStarted, they report
// the outcome of a finished purge, see purgeOutcome.
const (
	eventBinlogPurgeStarted        = "BinlogPurgeStarted"
	eventBinlogPurgeSucceeded      = "BinlogPurgeSucceeded"
	eventBinlogPurgeNothingToPurge = "BinlogPurgeNothingToPurge"
	eventBinlogPurgeFailed         = "BinlogPurgeFailed"
	// eventBinlogPurgePartiallyFailed means that binlog_server failed to delete
	// some of the binary logs. Deleted binary logs can't be restored.
	eventBinlogPurgePartiallyFailed = "BinlogPurgePartiallyFailed"
	eventBinlogPurgeInvalidRequest  = "BinlogPurgeInvalidRequest"
	eventBinlogPurgeCanceled        = "BinlogPurgeCanceled"
	// eventBinlogPurgeResultUnknown means that the purge Job completed, but its
	// result is not available, so the purge may have been partial.
	eventBinlogPurgeResultUnknown = "BinlogPurgeResultUnknown"
)

// purgeOutcome is the outcome of a finished purge.
type purgeOutcome struct {
	// event is the reason of the event reporting the outcome.
	event string
	// eventType is the type of the event: Normal or Warning.
	eventType string
	// failureReason is set for a failed purge: the BinlogPurgeInProgress condition
	// is set to False with it, so the failure stays visible until the next purge
	// starts. The condition is removed for the other outcomes.
	failureReason string
}

var (
	outcomeSucceeded       = purgeOutcome{event: eventBinlogPurgeSucceeded, eventType: corev1.EventTypeNormal}
	outcomeNothingToPurge  = purgeOutcome{event: eventBinlogPurgeNothingToPurge, eventType: corev1.EventTypeNormal}
	outcomeCanceled        = purgeOutcome{event: eventBinlogPurgeCanceled, eventType: corev1.EventTypeWarning}
	outcomeFailed          = purgeOutcome{event: eventBinlogPurgeFailed, eventType: corev1.EventTypeWarning, failureReason: apiv1.BinlogPurgeReasonFailed}
	outcomePartiallyFailed = purgeOutcome{event: eventBinlogPurgePartiallyFailed, eventType: corev1.EventTypeWarning, failureReason: apiv1.BinlogPurgeReasonPartiallyFailed}
	outcomeInvalidRequest  = purgeOutcome{event: eventBinlogPurgeInvalidRequest, eventType: corev1.EventTypeWarning, failureReason: apiv1.BinlogPurgeReasonInvalidRequest}
	outcomeResultUnknown   = purgeOutcome{event: eventBinlogPurgeResultUnknown, eventType: corev1.EventTypeWarning, failureReason: apiv1.BinlogPurgeReasonResultUnknown}
)

var binlogNameRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// reconcileBinlogPurge purges binary logs from the binlog server storage
// when the cluster is annotated with one of:
//   - percona.com/purge-binlogs-to=<binlog name>: purges binary logs before the
//     given one, which is kept, like MySQL's PURGE BINARY LOGS TO;
//   - percona.com/purge-binlogs-before=<timestamp>: purges binary logs that contain
//     only events older than the timestamp.
//
// Binlog and index operations are not atomic in the binlog server, so the
// binlog server must not run while binary logs are purged. The purge goes
// through the following steps:
//  0. If a restore is active, the purge waits (Unknown/WaitingForRestore) with
//     the binlog server running.
//  1. The Job of the previous purge (if any) is deleted.
//  2. The Stopping condition is set, the restore lease is re-checked in the
//     API server (a restore started concurrently wins and the purge waits),
//     then the binlog server StatefulSet is deleted and the operator waits
//     for its pod to terminate.
//  3. A dedicated config secret (<cluster>-binlog-purger-config) and a Job running
//     the binlog-purger helper are created. The helper lists the binary logs with
//     "binlog_server list" and resolves the last binary log to purge. Then it runs
//     "binlog_server purge_binlogs" and writes the result to the termination
//     message of the container.
//  4. Once the Job finishes and all its pods are gone, the config secret and
//     the annotation are removed and the binlog server is started again by
//     reconcileBinlogServer.
//
// The Job has no deadline: interrupting binlog_server in the middle of a purge
// could leave the storage in an inconsistent state. Instead, the condition shows
// whether the purge is actually running (PurgeJobRunning, see the Job logs for
// progress) or its pod can't start (PurgeJobPending, with the reason, e.g.
// Unschedulable or ImagePullBackOff). A purge that hasn't started is canceled by
// removing the annotation: the operator deletes the Job (Canceling) and starts
// the binlog server again once its pod is gone. A purge that has started is
// never interrupted: the operator doesn't delete its Job, and the purge helper
// ignores termination signals once "binlog_server purge_binlogs" has started
// (the pod has a long termination grace period). Starting the purge and
// canceling it are mutually exclusive in the helper, so a Job deleted right
// when the purge starts either doesn't purge anything or completes the purge.
//
// The progress is reported in the BinlogPurgeInProgress condition, which is True
// while the purge is in progress. Once the purge is finished, the outcome is
// reported in an event and the condition is removed, unless the purge failed:
// then it is set to False with the failure reason until the next purge starts.
// A purge whose Job completed without a readable result is reported as
// PurgeResultUnknown, not as a success, since it may have been partial.
// The Job is kept until the next purge, so its logs contain the full output.
func (r *PerconaServerMySQLReconciler) reconcileBinlogPurge(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("BinlogPurge")

	requested := binlogPurgeAnnotations(cr)

	if !cr.BinlogPurgeInProgress() {
		if len(requested) == 0 {
			if cr.BinlogPurgeWaitingForRestore() {
				return r.finishBinlogPurge(ctx, cr, nil, outcomeCanceled,
					"Binlog purge is canceled: the purge annotation was removed")
			}
			return nil
		}

		if cr.Spec.Pause {
			log.V(1).Info("Cluster is paused, postponing binlog purge")
			return nil
		}

		req, err := validateBinlogPurgeRequest(cr, requested)
		if err != nil {
			return r.finishBinlogPurge(ctx, cr, requested, outcomeInvalidRequest,
				fmt.Sprintf("Invalid request to purge binary logs: %s", err))
		}

		restore, err := activeRestore(ctx, r.Client, cr)
		if err != nil {
			return errors.Wrap(err, "check running restore")
		}
		if restore != "" {
			log.Info("Restore is running, postponing binlog purge", "request", req, "restore", restore)
			return r.waitForRestore(ctx, cr, req, restore)
		}

		// Don't stop the binlog server if there is nothing to purge
		// or the requested binary log doesn't exist.
		switch err := r.checkBinlogPurgeTarget(ctx, cr, req); {
		case errors.Is(err, binlogserver.ErrNothingToPurge):
			return r.finishBinlogPurge(ctx, cr, requested, outcomeNothingToPurge,
				nothingToPurgeMessage(req))
		case errors.Is(err, binlogserver.ErrBinlogNotFound):
			return r.finishBinlogPurge(ctx, cr, requested, outcomeInvalidRequest,
				fmt.Sprintf("Invalid request to purge binary logs: %s", err))
		}

		// The Job of the previous purge must be gone before the purge starts,
		// otherwise it would be mistaken for the Job of this purge.
		deleted, err := r.deletePreviousBinlogPurgeJob(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "delete previous purge job")
		}
		if !deleted {
			log.V(1).Info("Waiting for the previous purge job to be deleted")
			return nil
		}

		log.Info("Starting binlog purge", "request", req)
		if err := r.setBinlogPurgeCondition(ctx, cr, apiv1.BinlogPurgeReasonStopping,
			fmt.Sprintf("Stopping binlog server to purge binary logs %s", req)); err != nil {
			return err
		}
		r.Recorder.Eventf(cr, corev1.EventTypeNormal, eventBinlogPurgeStarted, "Purging binary logs %s", req)
	}

	jobName := binlogserver.PurgeJobName(cr)
	job := new(batchv1.Job)
	err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: cr.Namespace}, job)
	if client.IgnoreNotFound(err) != nil {
		return errors.Wrapf(err, "get job %s", jobName)
	}

	if k8serrors.IsNotFound(err) {
		if c := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionBinlogPurgeInProgress); c != nil && binlogPurgeJobMayExist(c.Reason) {
			// The Job may have been created already and not be in the cache yet.
			exists, err := r.binlogPurgeJobExists(ctx, cr)
			if err != nil {
				return err
			}
			if exists {
				log.V(1).Info("Waiting for the purge job to appear in the cache")
				return nil
			}
			if c.Reason == apiv1.BinlogPurgeReasonCanceling {
				// The operator deleted the Job before the purge started.
				return r.finishCanceledBinlogPurge(ctx, cr, jobName)
			}
			// The Job was deleted by the user. If the annotation is still set,
			// the Job is (re)created below.
			if len(requested) == 0 {
				return r.cancelDeletedBinlogPurgeJob(ctx, cr, jobName)
			}
		} else if len(requested) == 0 {
			// The purge Job is not created yet, so the purge can be safely canceled.
			return r.finishBinlogPurge(ctx, cr, nil, outcomeCanceled,
				"Binlog purge is canceled: the purge annotation was removed")
		}

		// The annotation can be changed while the binlog server is stopping
		// or after the user deleted a running purge Job.
		req, err := validateBinlogPurgeRequest(cr, requested)
		if err != nil {
			// Finishing the purge starts the binlog server again, so a pod of
			// a deleted purge Job, which may still be purging, must be gone first.
			podsRunning, perr := r.binlogPurgePodsRunning(ctx, cr)
			if perr != nil {
				return perr
			}
			if podsRunning {
				log.Info("Invalid purge request, waiting for pods of the previous purge job to terminate", "error", err.Error())
				return nil
			}
			return r.finishBinlogPurge(ctx, cr, requested, outcomeInvalidRequest,
				fmt.Sprintf("Invalid request to purge binary logs: %s", err))
		}

		// The Stopping condition is persisted at this point. A restore checks the
		// condition after acquiring the restore lease, so re-checking the lease
		// directly in the API server guarantees that either the restore sees the
		// purge and waits, or the purge sees the restore and backs off. Once the
		// condition moves to Running (before the Job is created), the restore
		// can't start anymore and the check is no longer needed.
		if c := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionBinlogPurgeInProgress); c != nil && c.Reason == apiv1.BinlogPurgeReasonStopping {
			restore, err := activeRestore(ctx, r.APIReader, cr)
			if err != nil {
				return errors.Wrap(err, "check running restore")
			}
			if restore != "" {
				log.Info("Restore started concurrently, postponing binlog purge", "request", req, "restore", restore)
				return r.waitForRestore(ctx, cr, req, restore)
			}
		}

		stopped, err := r.stopBinlogServer(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "stop binlog server")
		}
		if !stopped {
			log.V(1).Info("Waiting for binlog server to stop")
			return nil
		}

		// A pod of a deleted purge Job may still be terminating.
		// Two purges must never run at the same time.
		podsRunning, err := r.binlogPurgePodsRunning(ctx, cr)
		if err != nil {
			return err
		}
		if podsRunning {
			log.Info("Waiting for pods of the previous purge job to terminate")
			return nil
		}

		// The condition is moved to Running before the Job is created, so the
		// purge never backs off for a restore once the Job may exist.
		if err := r.setBinlogPurgeCondition(ctx, cr, apiv1.BinlogPurgeReasonRunning,
			fmt.Sprintf("Purging binary logs %s in job %s", req, jobName)); err != nil {
			return err
		}

		// Creating an existing Job is a no-op, so it is safe to get here
		// again if the cache doesn't contain the created Job yet.
		if err := r.createBinlogPurgeJob(ctx, cr, req.to, req.before); err != nil {
			if isPurgeJobNotCreated(err) {
				return r.finishBinlogPurge(ctx, cr, requested, outcomeFailed,
					fmt.Sprintf("Failed to create purge job: %s", err))
			}
			// The Job may have been created despite the error (e.g. a timeout
			// or a lost response). The Running condition is kept, so the binlog
			// server stays stopped, and the next reconcile checks the Job in the
			// API server and either tracks it or creates it again.
			return errors.Wrap(err, "create purge job")
		}
		return nil
	}

	to, before := binlogserver.PurgeJobRequest(job)
	req := binlogPurgeRequest{to: to, before: before}
	jobRequest := map[naming.AnnotationKey]string{naming.AnnotationPurgeBinlogsTo: to}
	if before != "" {
		jobRequest = map[naming.AnnotationKey]string{naming.AnnotationPurgeBinlogsBefore: before}
	}

	var finished *batchv1.JobCondition
	for i, cond := range job.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		if cond.Type == batchv1.JobComplete || cond.Type == batchv1.JobFailed {
			finished = &job.Status.Conditions[i]
			break
		}
	}

	if finished == nil {
		return r.reconcileUnfinishedBinlogPurgeJob(ctx, cr, job, req, len(requested) == 0)
	}

	// A failed Job may still have a terminating pod.
	// The binlog server must not start until it is gone.
	podsRunning, err := r.binlogPurgePodsRunning(ctx, cr)
	if err != nil {
		return err
	}
	if podsRunning {
		log.Info("Purge job is finished, waiting for its pods to terminate", "job", job.Name)
		return nil
	}

	output, err := r.binlogPurgeJobOutput(ctx, job)
	if err != nil {
		log.Error(err, "failed to get purge job output", "job", job.Name)
	}

	outcome, msg := binlogPurgeOutcome(req, job.Name, finished, output)
	return r.finishBinlogPurge(ctx, cr, jobRequest, outcome, msg)
}

// binlogPurgeJobMayExist reports whether the purge Job may have been created
// when the BinlogPurgeInProgress condition has the given reason.
func binlogPurgeJobMayExist(reason string) bool {
	switch reason {
	case apiv1.BinlogPurgeReasonRunning, apiv1.BinlogPurgeReasonPending, apiv1.BinlogPurgeReasonCanceling:
		return true
	}
	return false
}

// reconcileUnfinishedBinlogPurgeJob reports whether the purge Job actually runs
// or its pod can't start. A Job that hasn't started the purge is deleted if
// the purge annotation was removed. A purge that has started is never interrupted.
func (r *PerconaServerMySQLReconciler) reconcileUnfinishedBinlogPurgeJob(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	job *batchv1.Job,
	req binlogPurgeRequest,
	annotationRemoved bool,
) error {
	log := logf.FromContext(ctx).WithName("BinlogPurge")

	canceling := false
	if c := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionBinlogPurgeInProgress); c != nil && c.Reason == apiv1.BinlogPurgeReasonCanceling {
		canceling = true
	}

	// The pods are read from the API server: the decision to cancel must not
	// be based on a stale pod state.
	pods, err := binlogPurgeJobPods(ctx, r.APIReader, job)
	if err != nil {
		return err
	}
	state := binlogPurgeJobState(pods)

	if canceling && state.started && job.DeletionTimestamp == nil {
		// The purge started before the Job was deleted (e.g. the deletion
		// failed on the previous reconcile). A started purge is never interrupted.
		log.Info("Purge started before the purge job was deleted, the purge is not canceled", "job", job.Name)
		canceling = false
	}

	if canceling || (annotationRemoved && !state.started) {
		if state.started {
			// The purge started right before the Job was deleted. The helper
			// doesn't interrupt it, and the binlog server stays stopped until
			// the pod is gone.
			log.Info("Purge started while being canceled, waiting for it to finish", "job", job.Name)
		}
		if !canceling {
			log.Info("Purge annotation was removed before the purge started, deleting the purge job", "job", job.Name)
			if err := r.setBinlogPurgeCondition(ctx, cr, apiv1.BinlogPurgeReasonCanceling,
				fmt.Sprintf("Canceling binlog purge: deleting purge job %s that hasn't started", job.Name)); err != nil {
				return err
			}
		}
		if job.DeletionTimestamp == nil {
			if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
				return errors.Wrapf(err, "delete job %s", job.Name)
			}
		}
		return nil
	}

	if !state.started {
		msg := fmt.Sprintf("Purge job %s hasn't started: %s. Binary logs are not collected while the purge is pending. "+
			"Remove the purge annotation to cancel the purge", job.Name, state.detail)
		return r.setBinlogPurgeCondition(ctx, cr, apiv1.BinlogPurgeReasonPending, msg)
	}

	msg := fmt.Sprintf("Purging binary logs %s in job %s: %s. See the job logs for progress", req, job.Name, state.detail)
	if annotationRemoved {
		msg += ". The purge annotation was removed, but a running purge is not interrupted"
	}
	return r.setBinlogPurgeCondition(ctx, cr, apiv1.BinlogPurgeReasonRunning, msg)
}

// purgeJobState describes the pods of an unfinished purge Job.
type purgeJobState struct {
	// started is true if the purge container has started in any pod of the
	// Job, so binlog_server may be purging binary logs.
	started bool
	// detail describes the newest pod for the BinlogPurgeInProgress condition.
	detail string
}

// maxPurgeStateDetail keeps the pod details in the condition message short.
const maxPurgeStateDetail = 512

// binlogPurgeJobState returns the state of the purge Job from its pods,
// sorted newest first.
//
// The purge container counts as started once it is running or terminated, or
// while it is being created (ContainerCreating), since it may start any moment.
// The init container only copies the purge helper, so it is safe to interrupt.
func binlogPurgeJobState(pods []corev1.Pod) purgeJobState {
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name != binlogserver.PurgeContainerName {
				continue
			}
			if cs.State.Running != nil || cs.State.Terminated != nil || cs.LastTerminationState.Terminated != nil ||
				(cs.State.Waiting != nil && cs.State.Waiting.Reason == "ContainerCreating") {
				return purgeJobState{started: true, detail: fmt.Sprintf("pod %s is %s", pods[0].Name, strings.ToLower(string(pods[0].Status.Phase)))}
			}
		}
	}

	if len(pods) == 0 {
		return purgeJobState{detail: "its pod is not created yet"}
	}

	pod := pods[0]
	detail := fmt.Sprintf("pod %s is %s", pod.Name, pod.Status.Phase)
	if why := podNotStartedReason(pod); why != "" {
		detail += ": " + why
	}
	if len(detail) > maxPurgeStateDetail {
		detail = detail[:maxPurgeStateDetail] + "..."
	}
	return purgeJobState{detail: detail}
}

// podNotStartedReason explains why the containers of the pod are not running,
// e.g. "Unschedulable: 0/3 nodes are available..." or "container binlog-purger: ImagePullBackOff: ...".
func podNotStartedReason(pod corev1.Pod) string {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return joinNonEmpty(c.Reason, c.Message)
		}
	}

	statuses := append(slices.Clone(pod.Status.InitContainerStatuses), pod.Status.ContainerStatuses...)
	for _, cs := range statuses {
		w := cs.State.Waiting
		if w == nil || w.Reason == "" || w.Reason == "PodInitializing" {
			continue
		}
		return "container " + cs.Name + ": " + joinNonEmpty(w.Reason, w.Message)
	}

	if pod.Status.Message != "" || pod.Status.Reason != "" {
		return joinNonEmpty(pod.Status.Reason, pod.Status.Message)
	}
	return ""
}

func joinNonEmpty(reason, message string) string {
	switch {
	case reason == "":
		return message
	case message == "":
		return reason
	}
	return reason + ": " + message
}

// finishCanceledBinlogPurge finishes a purge whose Job was deleted by the
// operator before the purge started, once all purge pods are gone.
func (r *PerconaServerMySQLReconciler) finishCanceledBinlogPurge(ctx context.Context, cr *apiv1.PerconaServerMySQL, jobName string) error {
	running, err := r.binlogPurgePodsRunning(ctx, cr)
	if err != nil {
		return err
	}
	if running {
		logf.FromContext(ctx).WithName("BinlogPurge").Info("Purge job is deleted, waiting for its pods to terminate", "job", jobName)
		return nil
	}

	return r.finishBinlogPurge(ctx, cr, nil, outcomeCanceled,
		fmt.Sprintf("Binlog purge is canceled: the purge annotation was removed before purge job %s started. "+
			"No binary logs were purged, unless the purge had started right before the job was deleted: "+
			"a started purge is never interrupted and was completed", jobName))
}

// binlogPurgeOutcome returns the outcome of a finished purge Job and the message reporting it.
// output is the termination message of the purge container, which normally
// holds the PurgeResult reported by the purge helper.
func binlogPurgeOutcome(req binlogPurgeRequest, jobName string, finished *batchv1.JobCondition, output string) (purgeOutcome, string) {
	result, err := binlogserver.ParsePurgeResult(output)
	if err != nil {
		// The result of the helper is not available. A completed Job doesn't
		// prove that all binary logs were purged: the helper also exits
		// successfully when only some of them were purged, so a success
		// can't be reported without the result.
		if finished.Type == batchv1.JobComplete {
			return outcomeResultUnknown,
				fmt.Sprintf("Purge job %s completed, but its result is not available: binary logs %s "+
					"may have been purged fully or partially. See logs of job %s for the result", jobName, req, jobName)
		}
		return outcomeFailed, purgeErrorMessage(output, jobName, finished.Message)
	}

	requestedMsg := fmt.Sprintf(" (requested to purge binary logs %s)", req)

	switch result.Status {
	case binlogserver.PurgeStatusSuccess:
		return outcomeSucceeded,
			fmt.Sprintf("Purged %d binary logs from %s up to %s%s. See logs of job %s for details",
				result.Purged, result.First, result.UpTo, requestedMsg, jobName)
	case binlogserver.PurgeStatusNothingToPurge:
		return outcomeNothingToPurge, nothingToPurgeMessage(req)
	case binlogserver.PurgeStatusInvalidRequest:
		return outcomeInvalidRequest, fmt.Sprintf("Invalid request to purge binary logs: %s", result.Message)
	case binlogserver.PurgeStatusWarning:
		return outcomePartiallyFailed,
			fmt.Sprintf("Some of the %d binary logs from %s up to %s%s may not have been purged: %s. See logs of job %s for details",
				result.Purged, result.First, result.UpTo, requestedMsg, result.Message, jobName)
	default:
		msg := result.Message
		if msg == "" {
			msg = fmt.Sprintf("Purge job %s failed: %s", jobName, finished.Message)
		}
		return outcomeFailed, msg
	}
}

func nothingToPurgeMessage(req binlogPurgeRequest) string {
	if req.before != "" {
		return fmt.Sprintf("No binary logs to purge before %s: all binary logs except the latest one contain newer events", req.before)
	}
	return fmt.Sprintf("No binary logs to purge before %s: it is the oldest binary log", req.to)
}

// checkBinlogPurgeTarget checks the request against the binary logs of the running
// binlog server. It returns binlogserver.ErrNothingToPurge if there is nothing to
// purge and binlogserver.ErrBinlogNotFound if the requested binary log doesn't
// exist. It is a best-effort check that avoids stopping the binlog server
// needlessly: if the binary logs can't be listed, nil is returned and the purge
// Job resolves the request itself. The list mode is read-only, so it is safe
// to run while the binlog server pulls binary logs.
func (r *PerconaServerMySQLReconciler) checkBinlogPurgeTarget(ctx context.Context, cr *apiv1.PerconaServerMySQL, req binlogPurgeRequest) error {
	log := logf.FromContext(ctx).WithName("BinlogPurge")

	if r.ClientCmd == nil {
		return nil
	}

	resp, err := binlogserver.ListBinlogs(ctx, r.Client, r.ClientCmd, cr)
	if err != nil {
		log.V(1).Info("Failed to list binary logs, the purge job will resolve the request", "error", err.Error())
		return nil
	}

	// New binary logs are only appended while the binlog server runs, so the
	// result can only change from "nothing to purge" to "something to purge"
	// before the purge Job lists the binary logs again. Both cases are handled there.
	_, err = binlogserver.ResolvePurgeTarget(resp.Result, req.to, req.before)
	if errors.Is(err, binlogserver.ErrNothingToPurge) || errors.Is(err, binlogserver.ErrBinlogNotFound) {
		return err
	}
	return nil
}

// binlogPurgeRequest is a validated request to purge binary logs.
// Exactly one of the fields is set.
type binlogPurgeRequest struct {
	// to is the binary log to purge binary logs before, which is kept.
	to string
	// before is the timestamp to purge binary logs before.
	before string
}

func (r binlogPurgeRequest) String() string {
	if r.before != "" {
		return "before " + r.before
	}
	return "before " + r.to
}

// binlogPurgeAnnotations returns the purge annotations set on the cluster.
func binlogPurgeAnnotations(cr *apiv1.PerconaServerMySQL) map[naming.AnnotationKey]string {
	requested := make(map[naming.AnnotationKey]string)
	for _, key := range []naming.AnnotationKey{naming.AnnotationPurgeBinlogsTo, naming.AnnotationPurgeBinlogsBefore} {
		if value, ok := cr.GetAnnotations()[key.String()]; ok {
			requested[key] = strings.TrimSpace(value)
		}
	}
	return requested
}

// purgeErrorMessage returns the error reported by binlog_server. The output is
// the tail of the purge container logs, which contains the JSON response.
func purgeErrorMessage(output, jobName, jobMessage string) string {
	if resp, err := binlogserver.ParsePurgeResponse(output); err == nil && resp.Message != "" {
		return resp.Message
	}
	if output != "" {
		return output
	}
	return fmt.Sprintf("Purge job %s failed: %s", jobName, jobMessage)
}

// finishBinlogPurge cleans up after a purge and reports its result.
// The purge annotations listed in requested are removed if they weren't changed.
// The outcome is reported in an event. If the purge failed, the condition is set
// to False with the failure reason until the next purge starts, otherwise it is removed.
// The binlog server is started again by reconcileBinlogServer once
// the purge is no longer in progress.
func (r *PerconaServerMySQLReconciler) finishBinlogPurge(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	requested map[naming.AnnotationKey]string,
	outcome purgeOutcome,
	msg string,
) error {
	log := logf.FromContext(ctx).WithName("BinlogPurge")

	if err := r.Delete(ctx, &corev1.Secret{
		Name:      binlogserver.PurgeConfigSecretName(cr),
		Namespace: cr.Namespace,
	}); client.IgnoreNotFound(err) != nil {
		return errors.Wrap(err, "delete purge config secret")
	}

	// The annotation is removed before the condition is updated: if updating
	// the condition fails, the purge is still in progress and gets finalized
	// again on the next reconcile instead of being triggered a second time.
	if err := r.removeBinlogPurgeAnnotations(ctx, cr, requested); err != nil {
		return err
	}

	if outcome.failureReason != "" {
		// The failure stays visible in the condition until the next purge starts.
		if err := r.writeBinlogPurgeCondition(ctx, cr, metav1.ConditionFalse, outcome.failureReason, msg); err != nil {
			return err
		}
	} else if err := r.removeBinlogPurgeCondition(ctx, cr); err != nil {
		return err
	}

	log.Info("Binlog purge finished", "request", requested, "outcome", outcome.event, "message", msg)
	r.Recorder.Event(cr, outcome.eventType, outcome.event, msg)

	return nil
}

// validateBinlogPurgeRequest validates the purge annotations set on the cluster.
func validateBinlogPurgeRequest(cr *apiv1.PerconaServerMySQL, requested map[naming.AnnotationKey]string) (binlogPurgeRequest, error) {
	if cr.CompareVersion("1.4.0") < 0 {
		return binlogPurgeRequest{}, errors.Errorf("binlog purge requires crVersion 1.4.0 or newer, current crVersion is %s", cr.Spec.CRVersion)
	}
	if cr.Spec.Backup == nil || cr.Spec.Backup.PiTR.BinlogServer == nil {
		return binlogPurgeRequest{}, errors.New("spec.backup.pitr.binlogServer is not configured")
	}

	to, hasTo := requested[naming.AnnotationPurgeBinlogsTo]
	before, hasBefore := requested[naming.AnnotationPurgeBinlogsBefore]

	var req binlogPurgeRequest
	switch {
	case hasTo && hasBefore:
		return req, errors.Errorf("annotations %s and %s can't be used together",
			naming.AnnotationPurgeBinlogsTo, naming.AnnotationPurgeBinlogsBefore)
	case hasTo:
		if to == "" {
			return req, errors.Errorf("annotation %s must contain the name of a binary log", naming.AnnotationPurgeBinlogsTo)
		}
		if len(to) > 255 || !binlogNameRegexp.MatchString(to) {
			return req, errors.Errorf("invalid binary log name %q", to)
		}
		req.to = to
	case hasBefore:
		if before == "" {
			return req, errors.Errorf("annotation %s must contain a timestamp", naming.AnnotationPurgeBinlogsBefore)
		}
		if _, err := binlogserver.ParsePurgeTimestamp(before); err != nil {
			return req, err
		}
		req.before = before
	default:
		return req, errors.New("no purge annotation is set")
	}

	return req, nil
}

// removeBinlogPurgeAnnotations removes the purge annotations that still have
// the requested values. If the user changed an annotation in the meantime,
// it is kept so that the new request is processed.
func (r *PerconaServerMySQLReconciler) removeBinlogPurgeAnnotations(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	requested map[naming.AnnotationKey]string,
) error {
	if len(requested) == 0 {
		return nil
	}

	actual := new(apiv1.PerconaServerMySQL)
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(cr), actual); err != nil {
		return errors.Wrapf(err, "get cluster")
	}
	original := actual.DeepCopy()

	for key, requestedValue := range requested {
		value, ok := actual.GetAnnotations()[key.String()]
		if !ok || strings.TrimSpace(value) != requestedValue {
			continue
		}
		delete(actual.Annotations, key.String())
	}
	if err := r.Patch(ctx, actual, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return errors.Wrapf(err, "remove purge annotations")
	}
	cr.SetAnnotations(actual.GetAnnotations())

	return nil
}

// setBinlogPurgeCondition sets the BinlogPurgeInProgress condition to True with
// the given reason while the purge is in progress.
func (r *PerconaServerMySQLReconciler) setBinlogPurgeCondition(ctx context.Context, cr *apiv1.PerconaServerMySQL, reason, msg string) error {
	return r.writeBinlogPurgeCondition(ctx, cr, metav1.ConditionTrue, reason, msg)
}

// writeBinlogPurgeCondition writes the BinlogPurgeInProgress condition, both in
// the API and in cr, so the following reconcile steps see the purge state.
// ObservedGeneration is the generation of the cluster the condition is written for.
func (r *PerconaServerMySQLReconciler) writeBinlogPurgeCondition(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	status metav1.ConditionStatus,
	reason, msg string,
) error {
	cond := metav1.Condition{
		Type:               apiv1.ConditionBinlogPurgeInProgress,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: cr.Generation,
	}

	if c := meta.FindStatusCondition(cr.Status.Conditions, cond.Type); c != nil &&
		c.Status == cond.Status && c.Reason == cond.Reason && c.Message == cond.Message {
		return nil
	}

	if err := writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), func(status *apiv1.PerconaServerMySQLStatus) error {
		meta.SetStatusCondition(&status.Conditions, cond)
		return nil
	}); err != nil {
		return errors.Wrap(err, "write binlog purge condition")
	}
	meta.SetStatusCondition(&cr.Status.Conditions, cond)
	return nil
}

// removeBinlogPurgeCondition removes the BinlogPurgeInProgress condition once
// the purge succeeded or was canceled, both in the API and in cr.
func (r *PerconaServerMySQLReconciler) removeBinlogPurgeCondition(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionBinlogPurgeInProgress) == nil {
		return nil
	}

	if err := writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), func(status *apiv1.PerconaServerMySQLStatus) error {
		meta.RemoveStatusCondition(&status.Conditions, apiv1.ConditionBinlogPurgeInProgress)
		return nil
	}); err != nil {
		return errors.Wrap(err, "remove binlog purge condition")
	}
	meta.RemoveStatusCondition(&cr.Status.Conditions, apiv1.ConditionBinlogPurgeInProgress)
	return nil
}

// activeRestore returns the name of the restore holding the restore lease of
// the cluster, or an empty string if there is none. A lease left behind by a
// restore that is finished or deleted is ignored, as the restore controller
// itself does when it acquires the lease.
func activeRestore(ctx context.Context, cl client.Reader, cr *apiv1.PerconaServerMySQL) (string, error) {
	lease, err := k8s.GetLease(ctx, cl, naming.RestoreLeaseName(cr.Name), cr.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return "", nil
		}
		return "", errors.Wrap(err, "get restore lease")
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity == "" {
		return "", nil
	}

	restoreName, _ := naming.ParseLeaseHolder(*lease.Spec.HolderIdentity)
	active, err := k8sutil.IsRestoreActive(ctx, cl, restoreName, cr.Namespace)
	if err != nil {
		return "", errors.Wrapf(err, "check restore %s", restoreName)
	}
	if !active {
		return "", nil
	}
	return restoreName, nil
}

// waitForRestore reports that the purge waits for a restore to finish.
// The binlog server is (re)started by reconcileBinlogServer in this state.
func (r *PerconaServerMySQLReconciler) waitForRestore(ctx context.Context, cr *apiv1.PerconaServerMySQL, req binlogPurgeRequest, restore string) error {
	return r.setBinlogPurgeCondition(ctx, cr, apiv1.BinlogPurgeReasonWaitingForRestore,
		fmt.Sprintf("Waiting for restore %s to finish before purging binary logs %s", restore, req))
}

// binlogPurgeJobExists checks the purge Job in the API server, bypassing the cache.
func (r *PerconaServerMySQLReconciler) binlogPurgeJobExists(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	name := binlogserver.PurgeJobName(cr)
	err := r.APIReader.Get(ctx, types.NamespacedName{Name: name, Namespace: cr.Namespace}, new(batchv1.Job))
	if k8serrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, errors.Wrapf(err, "get job %s", name)
	}
	return true, nil
}

// binlogPurgePodsRunning reports whether any purge pod of the cluster may still
// be running, including pods that are terminating or whose Job is deleted.
// Pods are listed in the API server, since a stale cache could miss a running pod.
func (r *PerconaServerMySQLReconciler) binlogPurgePodsRunning(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	pods := new(corev1.PodList)
	if err := r.APIReader.List(ctx, pods,
		client.InNamespace(cr.Namespace),
		client.MatchingLabels(cr.Labels(binlogserver.PurgeAppName, naming.ComponentPITR)),
	); err != nil {
		return false, errors.Wrap(err, "list purge pods")
	}

	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			return true, nil
		}
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			return true, nil
		}
	}
	return false, nil
}

// cancelDeletedBinlogPurgeJob finishes a purge whose Job was deleted while
// running, once all purge pods are gone.
func (r *PerconaServerMySQLReconciler) cancelDeletedBinlogPurgeJob(ctx context.Context, cr *apiv1.PerconaServerMySQL, jobName string) error {
	running, err := r.binlogPurgePodsRunning(ctx, cr)
	if err != nil {
		return err
	}
	if running {
		logf.FromContext(ctx).WithName("BinlogPurge").Info("Purge job is deleted, waiting for its pods to terminate", "job", jobName)
		return nil
	}

	return r.finishBinlogPurge(ctx, cr, nil, outcomeCanceled,
		fmt.Sprintf("Binlog purge is canceled: purge job %s was deleted before it finished. "+
			"A purge that had started is not interrupted, so the binary logs may have been purged", jobName))
}

// stopBinlogServer deletes the binlog server StatefulSet and reports
// whether its pod is gone. The binlog server config secret is preserved.
func (r *PerconaServerMySQLReconciler) stopBinlogServer(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	if err := r.Delete(ctx, &appsv1.StatefulSet{
		Name:      binlogserver.Name(cr),
		Namespace: cr.Namespace,
	}); client.IgnoreNotFound(err) != nil {
		return false, errors.Wrap(err, "delete binlog server statefulset")
	}

	pod := new(corev1.Pod)
	err := r.APIReader.Get(ctx, types.NamespacedName{Name: binlogserver.Name(cr) + "-0", Namespace: cr.Namespace}, pod)
	if k8serrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, errors.Wrap(err, "get binlog server pod")
	}
	return false, nil
}

// purgeJobNotCreatedError reports that the purge Job was definitely not created,
// so the purge can be finished without waiting for the Job.
type purgeJobNotCreatedError struct {
	err error
}

func (e *purgeJobNotCreatedError) Error() string { return e.err.Error() }
func (e *purgeJobNotCreatedError) Unwrap() error { return e.err }

// isPurgeJobNotCreated reports whether err proves that the purge Job was not
// created. Any other error is ambiguous: the Job may exist.
func isPurgeJobNotCreated(err error) bool {
	var notCreated *purgeJobNotCreatedError
	return errors.As(err, &notCreated)
}

// isJobCreateRejected reports whether the API server rejected the Job creation,
// so the Job was not created. Timeouts, connection errors, and internal or
// unavailable server errors don't prove that the Job was not persisted.
func isJobCreateRejected(err error) bool {
	return k8serrors.IsInvalid(err) ||
		k8serrors.IsBadRequest(err) ||
		k8serrors.IsForbidden(err) ||
		k8serrors.IsUnauthorized(err) ||
		k8serrors.IsNotFound(err) ||
		k8serrors.IsMethodNotSupported(err) ||
		k8serrors.IsRequestEntityTooLargeError(err) ||
		k8serrors.IsNotAcceptable(err) ||
		k8serrors.IsUnsupportedMediaType(err)
}

// createBinlogPurgeJob creates the purge config secret and the purge Job.
// Errors that prove the Job was not created are returned as
// *purgeJobNotCreatedError, see isPurgeJobNotCreated.
func (r *PerconaServerMySQLReconciler) createBinlogPurgeJob(ctx context.Context, cr *apiv1.PerconaServerMySQL, to, before string) error {
	job, err := r.prepareBinlogPurgeJob(ctx, cr, to, before)
	if err != nil {
		return &purgeJobNotCreatedError{err: err}
	}

	if err := r.Create(ctx, job); err != nil && !k8serrors.IsAlreadyExists(err) {
		rejected := isJobCreateRejected(err)
		err = errors.Wrapf(err, "create job %s", job.Name)
		if rejected {
			return &purgeJobNotCreatedError{err: err}
		}
		return err
	}

	return nil
}

// prepareBinlogPurgeJob reconciles the purge config secret and returns the purge Job to create.
func (r *PerconaServerMySQLReconciler) prepareBinlogPurgeJob(ctx context.Context, cr *apiv1.PerconaServerMySQL, to, before string) (*batchv1.Job, error) {
	if cr.Spec.Backup == nil || cr.Spec.Backup.PiTR.BinlogServer == nil {
		return nil, errors.New("spec.backup.pitr.binlogServer is not configured")
	}
	spec := cr.Spec.Backup.PiTR.BinlogServer.DeepCopy()
	spec.SetDefaults()

	if spec.Image == "" {
		return nil, errors.New("spec.backup.pitr.binlogServer.image is not specified")
	}

	config, err := binlogserver.GetConfiguration(ctx, r.Client, cr, spec)
	if err != nil {
		return nil, errors.Wrap(err, "get binlog server configuration")
	}
	configBytes, err := json.Marshal(config)
	if err != nil {
		return nil, errors.Wrap(err, "marshal binlog server config")
	}

	configSecret := &corev1.Secret{
		Name:        binlogserver.PurgeConfigSecretName(cr),
		Namespace:   cr.Namespace,
		Labels:      cr.GlobalLabels(),
		Annotations: cr.GlobalAnnotations(),
		Data: map[string][]byte{
			binlogserver.ConfigKey: configBytes,
		},
	}
	if err := k8s.EnsureObjectWithHash(ctx, r.Client, cr, configSecret, r.Scheme); err != nil {
		return nil, errors.Wrap(err, "reconcile purge config secret")
	}

	initImage, err := k8s.InitImage(ctx, r.Client, cr, &spec.PodSpec)
	if err != nil {
		return nil, errors.Wrap(err, "get init image")
	}

	job := binlogserver.PurgeJob(cr, spec, initImage, to, before)
	if err := controllerutil.SetControllerReference(cr, job, r.Scheme); err != nil {
		return nil, errors.Wrapf(err, "set controller reference to job %s", job.Name)
	}
	return job, nil
}

// deletePreviousBinlogPurgeJob deletes the Job of the previous purge
// and reports whether it is gone.
func (r *PerconaServerMySQLReconciler) deletePreviousBinlogPurgeJob(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	job := new(batchv1.Job)
	err := r.Get(ctx, types.NamespacedName{Name: binlogserver.PurgeJobName(cr), Namespace: cr.Namespace}, job)
	if k8serrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, errors.Wrapf(err, "get job %s", binlogserver.PurgeJobName(cr))
	}

	if job.DeletionTimestamp == nil {
		if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return false, errors.Wrapf(err, "delete job %s", job.Name)
		}
	}
	return false, nil
}

// binlogPurgeJobOutput returns the termination message of the purge container
// of the newest Job pod. It holds the PurgeResult written by the purge helper or,
// if the helper failed without writing it, the tail of the container logs.
// The pods are read from the API server: a stale cache could miss the
// terminated container and lose the result.
func (r *PerconaServerMySQLReconciler) binlogPurgeJobOutput(ctx context.Context, job *batchv1.Job) (string, error) {
	pods, err := binlogPurgeJobPods(ctx, r.APIReader, job)
	if err != nil {
		return "", err
	}

	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name != binlogserver.PurgeContainerName || cs.State.Terminated == nil {
				continue
			}
			return strings.TrimSpace(cs.State.Terminated.Message), nil
		}
	}

	return "", errors.Errorf("no terminated %s container found for job %s", binlogserver.PurgeContainerName, job.Name)
}

// binlogPurgeJobPods returns the pods of the purge Job, newest first.
func binlogPurgeJobPods(ctx context.Context, cl client.Reader, job *batchv1.Job) ([]corev1.Pod, error) {
	var selector client.ListOption = client.MatchingLabels(job.Spec.Template.Labels)
	if job.Spec.Selector != nil {
		s, err := metav1.LabelSelectorAsSelector(job.Spec.Selector)
		if err != nil {
			return nil, errors.Wrap(err, "parse job selector")
		}
		selector = client.MatchingLabelsSelector{Selector: s}
	}

	pods := new(corev1.PodList)
	if err := cl.List(ctx, pods, client.InNamespace(job.Namespace), selector); err != nil {
		return nil, errors.Wrap(err, "list job pods")
	}

	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int {
		return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
	})
	return pods.Items, nil
}
