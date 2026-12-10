package ps

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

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

var binlogNameRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// reconcileBinlogPurge purges binary logs from the binlog server storage
// when the cluster is annotated with one of:
//   - percona.com/purge-binlogs-up-to=<binlog name>: purges binary logs up to
//     the given one (inclusive);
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
//     the binlog-purger helper are created. For a purge by timestamp, the helper
//     resolves the timestamp with "binlog_server list". Then it runs
//     "binlog_server purge_binlogs" and writes the result to the termination
//     message of the container.
//  4. Once the Job finishes and all its pods are gone, the config secret and
//     the annotation are removed and the binlog server is started again by
//     reconcileBinlogServer.
//
// Binary logs are not collected while the binlog server is stopped, so the Job
// has a deadline (PSO_BINLOG_PURGE_TIMEOUT, 1h by default). If it is exceeded, the
// purge fails with PurgeDeadlineExceeded and the binlog server is started again.
// A running purge can be canceled by removing the annotation and deleting the Job.
//
// The progress and the result are reported in the BinlogsPurged condition:
// Unknown while the purge is in progress, True if it succeeded, False if it failed.
// The Job is kept until the next purge, so its logs contain the full output.
func (r *PerconaServerMySQLReconciler) reconcileBinlogPurge(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("BinlogPurge")

	requested := binlogPurgeAnnotations(cr)

	if !cr.BinlogPurgeInProgress() {
		if len(requested) == 0 {
			if cr.BinlogPurgeWaitingForRestore() {
				return r.finishBinlogPurge(ctx, cr, nil, metav1.ConditionFalse, apiv1.BinlogPurgeReasonCanceled,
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
			return r.finishBinlogPurge(ctx, cr, requested, metav1.ConditionFalse, apiv1.BinlogPurgeReasonInvalidRequest,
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

		// Don't stop the binlog server if there is nothing to purge.
		if req.before != "" && r.nothingToPurgeBefore(ctx, cr, req.before) {
			return r.finishBinlogPurge(ctx, cr, requested, metav1.ConditionTrue, apiv1.BinlogPurgeReasonNothingToPurge,
				nothingToPurgeMessage(req.before))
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
		if err := r.setBinlogPurgeCondition(ctx, cr, metav1.ConditionUnknown, apiv1.BinlogPurgeReasonStopping,
			fmt.Sprintf("Stopping binlog server to purge binary logs %s", req)); err != nil {
			return err
		}
		r.Recorder.Eventf(cr, corev1.EventTypeNormal, "BinlogPurgeStarted", "Purging binary logs %s", req)
	}

	jobName := binlogserver.PurgeJobName(cr)
	job := new(batchv1.Job)
	err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: cr.Namespace}, job)
	if client.IgnoreNotFound(err) != nil {
		return errors.Wrapf(err, "get job %s", jobName)
	}

	if k8serrors.IsNotFound(err) {
		if c := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionBinlogsPurged); c != nil && c.Reason == apiv1.BinlogPurgeReasonRunning {
			// The Job may have been created already and not be in the cache yet.
			exists, err := r.binlogPurgeJobExists(ctx, cr)
			if err != nil {
				return err
			}
			if exists {
				log.V(1).Info("Waiting for the purge job to appear in the cache")
				return nil
			}
			// To cancel a running purge, the annotation is removed and the Job is
			// deleted. If the annotation is still set, the Job is (re)created below.
			if len(requested) == 0 {
				return r.cancelDeletedBinlogPurgeJob(ctx, cr, jobName)
			}
		} else if len(requested) == 0 {
			// The purge Job is not created yet, so the purge can be safely canceled.
			return r.finishBinlogPurge(ctx, cr, nil, metav1.ConditionFalse, apiv1.BinlogPurgeReasonCanceled,
				"Binlog purge is canceled: the purge annotation was removed")
		}

		// The annotation can be changed while the binlog server is stopping.
		req, err := validateBinlogPurgeRequest(cr, requested)
		if err != nil {
			return r.finishBinlogPurge(ctx, cr, requested, metav1.ConditionFalse, apiv1.BinlogPurgeReasonInvalidRequest,
				fmt.Sprintf("Invalid request to purge binary logs: %s", err))
		}

		// The Stopping condition is persisted at this point. A restore checks the
		// condition after acquiring the restore lease, so re-checking the lease
		// directly in the API server guarantees that either the restore sees the
		// purge and waits, or the purge sees the restore and backs off. Once the
		// condition moves to Running (before the Job is created), the restore
		// can't start anymore and the check is no longer needed.
		if c := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionBinlogsPurged); c != nil && c.Reason == apiv1.BinlogPurgeReasonStopping {
			restore, err := activeRestore(ctx, r.apiReader(), cr)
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
		if err := r.setBinlogPurgeCondition(ctx, cr, metav1.ConditionUnknown, apiv1.BinlogPurgeReasonRunning,
			fmt.Sprintf("Purging binary logs %s in job %s", req, jobName)); err != nil {
			return err
		}

		// Creating an existing Job is a no-op, so it is safe to get here
		// again if the cache doesn't contain the created Job yet.
		if err := r.createBinlogPurgeJob(ctx, cr, req.upTo, req.before); err != nil {
			return r.finishBinlogPurge(ctx, cr, requested, metav1.ConditionFalse, apiv1.BinlogPurgeReasonFailed,
				fmt.Sprintf("Failed to create purge job: %s", err))
		}
		return nil
	}

	upTo, before := binlogserver.PurgeJobRequest(job)
	req := binlogPurgeRequest{upTo: upTo, before: before}
	jobRequest := map[naming.AnnotationKey]string{naming.AnnotationPurgeBinlogsUpTo: upTo}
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
		return r.setBinlogPurgeCondition(ctx, cr, metav1.ConditionUnknown, apiv1.BinlogPurgeReasonRunning,
			fmt.Sprintf("Purging binary logs %s in job %s", req, job.Name))
	}

	// A failed Job (e.g. after its deadline) may still have a terminating pod.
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

	status, reason, msg := binlogPurgeOutcome(req, job.Name, binlogserver.PurgeJobDeadline(job), finished, output)
	return r.finishBinlogPurge(ctx, cr, jobRequest, status, reason, msg)
}

// binlogPurgeOutcome returns the BinlogsPurged condition for a finished purge Job.
// output is the termination message of the purge container, which normally
// holds the PurgeResult reported by the purge helper. deadline is the
// activeDeadlineSeconds of the Job.
func binlogPurgeOutcome(req binlogPurgeRequest, jobName string, deadline time.Duration, finished *batchv1.JobCondition, output string) (metav1.ConditionStatus, string, string) {
	if finished.Type == batchv1.JobFailed && finished.Reason == batchv1.JobReasonDeadlineExceeded {
		return metav1.ConditionFalse, apiv1.BinlogPurgeReasonDeadlineExceeded,
			fmt.Sprintf("Purge job %s didn't finish in %s and was stopped. Some of the binary logs %s may have been purged. "+
				"Set PSO_BINLOG_PURGE_TIMEOUT on the operator to allow more time. See logs of job %s for details",
				jobName, deadline, req, jobName)
	}

	result, err := binlogserver.ParsePurgeResult(output)
	if err != nil {
		// The helper didn't report the result: rely on the Job status.
		if finished.Type == batchv1.JobComplete {
			return metav1.ConditionTrue, apiv1.BinlogPurgeReasonSucceeded,
				fmt.Sprintf("Purged binary logs %s. See logs of job %s for details", req, jobName)
		}
		return metav1.ConditionFalse, apiv1.BinlogPurgeReasonFailed, purgeErrorMessage(output, jobName, finished.Message)
	}

	requestedMsg := ""
	if req.before != "" {
		requestedMsg = fmt.Sprintf(" (requested to purge binary logs before %s)", req.before)
	}

	switch result.Status {
	case binlogserver.PurgeStatusSuccess:
		return metav1.ConditionTrue, apiv1.BinlogPurgeReasonSucceeded,
			fmt.Sprintf("Purged %d binary logs from %s up to %s%s. See logs of job %s for details",
				result.Purged, result.First, result.UpTo, requestedMsg, jobName)
	case binlogserver.PurgeStatusNothingToPurge:
		return metav1.ConditionTrue, apiv1.BinlogPurgeReasonNothingToPurge, nothingToPurgeMessage(req.before)
	case binlogserver.PurgeStatusWarning:
		return metav1.ConditionFalse, apiv1.BinlogPurgeReasonPartiallyFailed,
			fmt.Sprintf("Some of the %d binary logs from %s up to %s%s may not have been purged: %s. See logs of job %s for details",
				result.Purged, result.First, result.UpTo, requestedMsg, result.Message, jobName)
	default:
		msg := result.Message
		if msg == "" {
			msg = fmt.Sprintf("Purge job %s failed: %s", jobName, finished.Message)
		}
		return metav1.ConditionFalse, apiv1.BinlogPurgeReasonFailed, msg
	}
}

func nothingToPurgeMessage(before string) string {
	return fmt.Sprintf("No binary logs to purge before %s: all binary logs except the latest one contain newer events", before)
}

// nothingToPurgeBefore reports whether the running binlog server has no binary
// logs to purge before the timestamp. It is a best-effort check that avoids
// stopping the binlog server needlessly: if the binary logs can't be listed,
// false is returned and the purge Job resolves the timestamp itself.
func (r *PerconaServerMySQLReconciler) nothingToPurgeBefore(ctx context.Context, cr *apiv1.PerconaServerMySQL, before string) bool {
	log := logf.FromContext(ctx).WithName("BinlogPurge")

	if r.ClientCmd == nil {
		return false
	}
	timestamp, err := binlogserver.ParsePurgeTimestamp(before)
	if err != nil {
		return false
	}

	resp, err := binlogserver.ListBinlogs(ctx, r.Client, r.ClientCmd, cr)
	if err != nil {
		log.V(1).Info("Failed to list binary logs, the purge job will resolve the timestamp", "error", err.Error())
		return false
	}

	_, err = binlogserver.LastBinlogBefore(resp.Result, timestamp)
	return errors.Is(err, binlogserver.ErrNothingToPurge)
}

// binlogPurgeRequest is a validated request to purge binary logs.
// Exactly one of the fields is set.
type binlogPurgeRequest struct {
	upTo   string
	before string
}

func (r binlogPurgeRequest) String() string {
	if r.before != "" {
		return "before " + r.before
	}
	return "up to " + r.upTo
}

// binlogPurgeAnnotations returns the purge annotations set on the cluster.
func binlogPurgeAnnotations(cr *apiv1.PerconaServerMySQL) map[naming.AnnotationKey]string {
	requested := make(map[naming.AnnotationKey]string)
	for _, key := range []naming.AnnotationKey{naming.AnnotationPurgeBinlogsUpTo, naming.AnnotationPurgeBinlogsBefore} {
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
// The binlog server is started again by reconcileBinlogServer once
// the condition is no longer Unknown.
func (r *PerconaServerMySQLReconciler) finishBinlogPurge(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	requested map[naming.AnnotationKey]string,
	status metav1.ConditionStatus,
	reason, msg string,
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

	if err := r.setBinlogPurgeCondition(ctx, cr, status, reason, msg); err != nil {
		return err
	}

	if status == metav1.ConditionTrue {
		eventReason := "BinlogPurgeSucceeded"
		if reason != apiv1.BinlogPurgeReasonSucceeded {
			eventReason = "BinlogPurge" + reason
		}
		log.Info("Binlog purge succeeded", "request", requested, "reason", reason, "message", msg)
		r.Recorder.Event(cr, corev1.EventTypeNormal, eventReason, msg)
	} else {
		log.Info("Binlog purge failed", "request", requested, "reason", reason, "message", msg)
		r.Recorder.Event(cr, corev1.EventTypeWarning, "BinlogPurge"+reason, msg)
	}

	return nil
}

// validateBinlogPurgeRequest validates the purge annotations set on the cluster.
func validateBinlogPurgeRequest(cr *apiv1.PerconaServerMySQL, requested map[naming.AnnotationKey]string) (binlogPurgeRequest, error) {
	if cr.CompareVersion("1.4.0") < 0 {
		return binlogPurgeRequest{}, errors.Errorf("binlog purge requires crVersion 1.4.0 or newer, current crVersion is %s", cr.Spec.CRVersion)
	}

	upTo, hasUpTo := requested[naming.AnnotationPurgeBinlogsUpTo]
	before, hasBefore := requested[naming.AnnotationPurgeBinlogsBefore]

	var req binlogPurgeRequest
	switch {
	case hasUpTo && hasBefore:
		return req, errors.Errorf("annotations %s and %s can't be used together",
			naming.AnnotationPurgeBinlogsUpTo, naming.AnnotationPurgeBinlogsBefore)
	case hasUpTo:
		if upTo == "" {
			return req, errors.Errorf("annotation %s must contain the name of a binary log", naming.AnnotationPurgeBinlogsUpTo)
		}
		if len(upTo) > 255 || !binlogNameRegexp.MatchString(upTo) {
			return req, errors.Errorf("invalid binary log name %q", upTo)
		}
		req.upTo = upTo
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

	if cr.Spec.Backup == nil || cr.Spec.Backup.PiTR.BinlogServer == nil {
		return req, errors.New("spec.backup.pitr.binlogServer is not configured")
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
	if err := r.Get(ctx, client.ObjectKeyFromObject(cr), actual); err != nil {
		return errors.Wrap(err, "get cluster")
	}

	for key, requestedValue := range requested {
		value, ok := actual.GetAnnotations()[key.String()]
		if !ok || strings.TrimSpace(value) != requestedValue {
			continue
		}

		if err := k8s.DeannotateObject(ctx, r.Client, cr, key); err != nil {
			return errors.Wrapf(err, "remove annotation %s", key)
		}
		if a := cr.GetAnnotations(); a != nil {
			delete(a, key.String())
		}
	}
	return nil
}

// setBinlogPurgeCondition sets the BinlogsPurged condition, both in the API
// and in cr, so the following reconcile steps see the purge state.
func (r *PerconaServerMySQLReconciler) setBinlogPurgeCondition(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	status metav1.ConditionStatus,
	reason, msg string,
) error {
	cond := metav1.Condition{
		Type:               apiv1.ConditionBinlogsPurged,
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
	return r.setBinlogPurgeCondition(ctx, cr, metav1.ConditionUnknown, apiv1.BinlogPurgeReasonWaitingForRestore,
		fmt.Sprintf("Waiting for restore %s to finish before purging binary logs %s", restore, req))
}

func (r *PerconaServerMySQLReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// binlogPurgeJobExists checks the purge Job in the API server, bypassing the cache.
func (r *PerconaServerMySQLReconciler) binlogPurgeJobExists(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	name := binlogserver.PurgeJobName(cr)
	err := r.apiReader().Get(ctx, types.NamespacedName{Name: name, Namespace: cr.Namespace}, new(batchv1.Job))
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
	if err := r.apiReader().List(ctx, pods,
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

	return r.finishBinlogPurge(ctx, cr, nil, metav1.ConditionFalse, apiv1.BinlogPurgeReasonCanceled,
		fmt.Sprintf("Binlog purge is canceled: purge job %s was deleted before it finished. "+
			"Some of the binary logs may have been purged", jobName))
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
	err := r.Get(ctx, types.NamespacedName{Name: binlogserver.Name(cr) + "-0", Namespace: cr.Namespace}, pod)
	if k8serrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, errors.Wrap(err, "get binlog server pod")
	}
	return false, nil
}

func (r *PerconaServerMySQLReconciler) createBinlogPurgeJob(ctx context.Context, cr *apiv1.PerconaServerMySQL, upTo, before string) error {
	if cr.Spec.Backup == nil || cr.Spec.Backup.PiTR.BinlogServer == nil {
		return errors.New("spec.backup.pitr.binlogServer is not configured")
	}
	spec := cr.Spec.Backup.PiTR.BinlogServer.DeepCopy()
	spec.SetDefaults()

	if spec.Image == "" {
		return errors.New("spec.backup.pitr.binlogServer.image is not specified")
	}

	config, err := binlogserver.GetConfiguration(ctx, r.Client, cr, spec)
	if err != nil {
		return errors.Wrap(err, "get binlog server configuration")
	}
	configBytes, err := json.Marshal(config)
	if err != nil {
		return errors.Wrap(err, "marshal binlog server config")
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
		return errors.Wrap(err, "reconcile purge config secret")
	}

	initImage, err := k8s.InitImage(ctx, r.Client, cr, &spec.PodSpec)
	if err != nil {
		return errors.Wrap(err, "get init image")
	}

	job := binlogserver.PurgeJob(cr, spec, initImage, upTo, before, r.BinlogPurgeTimeout)
	if err := controllerutil.SetControllerReference(cr, job, r.Scheme); err != nil {
		return errors.Wrapf(err, "set controller reference to job %s", job.Name)
	}
	if err := r.Create(ctx, job); err != nil && !k8serrors.IsAlreadyExists(err) {
		return errors.Wrapf(err, "create job %s", job.Name)
	}

	return nil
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
func (r *PerconaServerMySQLReconciler) binlogPurgeJobOutput(ctx context.Context, job *batchv1.Job) (string, error) {
	if job.Spec.Selector == nil {
		return "", errors.New("job has no selector")
	}
	selector, err := metav1.LabelSelectorAsSelector(job.Spec.Selector)
	if err != nil {
		return "", errors.Wrap(err, "parse job selector")
	}

	pods := new(corev1.PodList)
	if err := r.List(ctx, pods, client.InNamespace(job.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return "", errors.Wrap(err, "list job pods")
	}

	// newest pods first
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int {
		return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
	})

	for _, pod := range pods.Items {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name != binlogserver.PurgeContainerName || cs.State.Terminated == nil {
				continue
			}
			return strings.TrimSpace(cs.State.Terminated.Message), nil
		}
	}

	return "", errors.Errorf("no terminated %s container found for job %s", binlogserver.PurgeContainerName, job.Name)
}
