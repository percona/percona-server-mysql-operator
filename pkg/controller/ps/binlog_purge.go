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
)

//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete

var binlogNameRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// reconcileBinlogPurge purges binary logs from the binlog server storage
// when the cluster is annotated with percona.com/purge-binlogs-up-to=<binlog name>.
//
// Binlog and index operations are not atomic in the binlog server, so the
// binlog server must not run while binary logs are purged. The purge goes
// through the following steps:
//  1. The Job of the previous purge (if any) is deleted.
//  2. The binlog server StatefulSet is deleted and the operator waits for its pod to terminate.
//  3. A dedicated config secret (<cluster>-binlog-purger-config) and a Job running
//     "binlog_server purge_binlogs" are created.
//  4. Once the Job finishes, the config secret and the annotation are removed
//     and the binlog server is started again by reconcileBinlogServer.
//
// The progress and the result are reported in the BinlogsPurged condition:
// Unknown while the purge is in progress, True if it succeeded, False if it failed.
// The Job is kept until the next purge, so its logs contain the full output.
func (r *PerconaServerMySQLReconciler) reconcileBinlogPurge(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("BinlogPurge")

	upTo, requested := cr.GetAnnotations()[naming.AnnotationPurgeBinlogsUpTo.String()]
	upTo = strings.TrimSpace(upTo)

	if !cr.BinlogPurgeInProgress() {
		if !requested {
			return nil
		}

		if cr.Spec.Pause {
			log.V(1).Info("Cluster is paused, postponing binlog purge")
			return nil
		}

		if err := validateBinlogPurgeRequest(cr, upTo); err != nil {
			return r.finishBinlogPurge(ctx, cr, upTo, metav1.ConditionFalse, apiv1.BinlogPurgeReasonInvalidRequest,
				fmt.Sprintf("Invalid request to purge binary logs: %s", err))
		}

		restoreRunning, err := r.isRestoreRunning(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "check running restore")
		}
		if restoreRunning {
			log.Info("Restore is running, postponing binlog purge", "upTo", upTo)
			return nil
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

		log.Info("Starting binlog purge", "upTo", upTo)
		if err := r.setBinlogPurgeCondition(ctx, cr, metav1.ConditionUnknown, apiv1.BinlogPurgeReasonStopping,
			fmt.Sprintf("Stopping binlog server to purge binary logs up to %s", upTo)); err != nil {
			return err
		}
		r.Recorder.Eventf(cr, corev1.EventTypeNormal, "BinlogPurgeStarted", "Purging binary logs up to %s", upTo)
	}

	jobName := binlogserver.PurgeJobName(cr)
	job := new(batchv1.Job)
	err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: cr.Namespace}, job)
	if client.IgnoreNotFound(err) != nil {
		return errors.Wrapf(err, "get job %s", jobName)
	}

	if k8serrors.IsNotFound(err) {
		if !requested {
			if c := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionBinlogsPurged); c != nil && c.Reason == apiv1.BinlogPurgeReasonRunning {
				return r.finishBinlogPurge(ctx, cr, "", metav1.ConditionFalse, apiv1.BinlogPurgeReasonFailed,
					fmt.Sprintf("Purge job %s was deleted before it finished", jobName))
			}
			// The purge Job is not created yet, so the purge can be safely cancelled.
			return r.finishBinlogPurge(ctx, cr, "", metav1.ConditionFalse, apiv1.BinlogPurgeReasonCancelled,
				fmt.Sprintf("Binlog purge is cancelled: annotation %s was removed", naming.AnnotationPurgeBinlogsUpTo))
		}

		// The annotation can be changed while the binlog server is stopping.
		if err := validateBinlogPurgeRequest(cr, upTo); err != nil {
			return r.finishBinlogPurge(ctx, cr, upTo, metav1.ConditionFalse, apiv1.BinlogPurgeReasonInvalidRequest,
				fmt.Sprintf("Invalid request to purge binary logs: %s", err))
		}

		stopped, err := r.stopBinlogServer(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "stop binlog server")
		}
		if !stopped {
			log.V(1).Info("Waiting for binlog server to stop")
			return nil
		}

		// Creating an existing Job is a no-op, so it is safe to get here
		// again if the cache doesn't contain the created Job yet.
		if err := r.createBinlogPurgeJob(ctx, cr, upTo); err != nil {
			return r.finishBinlogPurge(ctx, cr, upTo, metav1.ConditionFalse, apiv1.BinlogPurgeReasonFailed,
				fmt.Sprintf("Failed to create purge job: %s", err))
		}
		return r.setBinlogPurgeCondition(ctx, cr, metav1.ConditionUnknown, apiv1.BinlogPurgeReasonRunning,
			fmt.Sprintf("Purging binary logs up to %s in job %s", upTo, jobName))
	}

	upTo = binlogserver.PurgeJobUpTo(job)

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
			fmt.Sprintf("Purging binary logs up to %s in job %s", upTo, job.Name))
	}

	output, err := r.binlogPurgeJobOutput(ctx, job, finished.Type == batchv1.JobComplete)
	if err != nil {
		log.Error(err, "failed to get purge job output", "job", job.Name)
	}
	resp, parseErr := binlogserver.ParsePurgeResponse(output)

	status, reason := metav1.ConditionFalse, apiv1.BinlogPurgeReasonFailed
	var msg string
	switch finished.Type {
	case batchv1.JobComplete:
		switch {
		case parseErr != nil:
			status, reason = metav1.ConditionTrue, apiv1.BinlogPurgeReasonSucceeded
			msg = fmt.Sprintf("Purged binary logs up to %s. See logs of job %s for details", upTo, job.Name)
		case resp.Status != "success":
			msg = purgeErrorMessage(resp, output)
		default:
			status, reason = metav1.ConditionTrue, apiv1.BinlogPurgeReasonSucceeded
			msg = purgeSuccessMessage(resp.BinlogNames(), upTo, job.Name)
		}
	case batchv1.JobFailed:
		switch {
		case parseErr == nil:
			msg = purgeErrorMessage(resp, output)
		case output != "":
			msg = output
		default:
			msg = fmt.Sprintf("Purge job %s failed: %s", job.Name, finished.Message)
		}
	}

	return r.finishBinlogPurge(ctx, cr, upTo, status, reason, msg)
}

// purgeSuccessMessage summarizes purged binary logs. The full list is
// available in the logs of the purge Job.
func purgeSuccessMessage(purged []string, upTo, jobName string) string {
	switch len(purged) {
	case 0:
		return fmt.Sprintf("No binary logs up to %s to purge. See logs of job %s for details", upTo, jobName)
	case 1:
		return fmt.Sprintf("Purged binary log %s. See logs of job %s for details", purged[0], jobName)
	default:
		return fmt.Sprintf("Purged %d binary logs (%s - %s). See logs of job %s for details",
			len(purged), purged[0], purged[len(purged)-1], jobName)
	}
}

func purgeErrorMessage(resp *binlogserver.PurgeResponse, output string) string {
	if resp.Message != "" {
		return resp.Message
	}
	if output != "" {
		return output
	}
	return fmt.Sprintf("purge finished with status %q", resp.Status)
}

// finishBinlogPurge cleans up after a purge and reports its result.
// The binlog server is started again by reconcileBinlogServer once
// the condition is no longer Unknown.
func (r *PerconaServerMySQLReconciler) finishBinlogPurge(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	upTo string,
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
	if err := r.removeBinlogPurgeAnnotation(ctx, cr, upTo); err != nil {
		return err
	}

	if err := r.setBinlogPurgeCondition(ctx, cr, status, reason, msg); err != nil {
		return err
	}

	if status == metav1.ConditionTrue {
		log.Info("Binlog purge succeeded", "upTo", upTo, "message", msg)
		r.Recorder.Event(cr, corev1.EventTypeNormal, "BinlogPurgeSucceeded", msg)
	} else {
		log.Info("Binlog purge failed", "upTo", upTo, "reason", reason, "message", msg)
		r.Recorder.Event(cr, corev1.EventTypeWarning, "BinlogPurge"+reason, msg)
	}

	return nil
}

func validateBinlogPurgeRequest(cr *apiv1.PerconaServerMySQL, upTo string) error {
	if upTo == "" {
		return errors.Errorf("annotation %s must contain the name of a binary log", naming.AnnotationPurgeBinlogsUpTo)
	}
	if len(upTo) > 255 || !binlogNameRegexp.MatchString(upTo) {
		return errors.Errorf("invalid binary log name %q", upTo)
	}
	if cr.Spec.Backup == nil || cr.Spec.Backup.PiTR.BinlogServer == nil {
		return errors.New("spec.backup.pitr.binlogServer is not configured")
	}
	return nil
}

// removeBinlogPurgeAnnotation removes the purge annotation if it still requests
// a purge up to upTo. If the user changed the annotation in the meantime,
// it is kept so that the new request is processed.
func (r *PerconaServerMySQLReconciler) removeBinlogPurgeAnnotation(ctx context.Context, cr *apiv1.PerconaServerMySQL, upTo string) error {
	key := naming.AnnotationPurgeBinlogsUpTo

	actual := new(apiv1.PerconaServerMySQL)
	if err := r.Get(ctx, client.ObjectKeyFromObject(cr), actual); err != nil {
		return errors.Wrap(err, "get cluster")
	}
	value, ok := actual.GetAnnotations()[key.String()]
	if !ok || strings.TrimSpace(value) != upTo {
		return nil
	}

	if err := k8s.DeannotateObject(ctx, r.Client, cr, key); err != nil {
		return errors.Wrapf(err, "remove annotation %s", key)
	}
	if a := cr.GetAnnotations(); a != nil {
		delete(a, key.String())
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

// isRestoreRunning checks whether a restore holds the restore lease of the cluster.
func (r *PerconaServerMySQLReconciler) isRestoreRunning(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	lease, err := k8s.GetLease(ctx, r.Client, naming.RestoreLeaseName(cr.Name), cr.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, errors.Wrap(err, "get restore lease")
	}
	return lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != "", nil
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

func (r *PerconaServerMySQLReconciler) createBinlogPurgeJob(ctx context.Context, cr *apiv1.PerconaServerMySQL, upTo string) error {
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

	job := binlogserver.PurgeJob(cr, spec, initImage, upTo)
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

// binlogPurgeJobOutput returns the termination message of the purge container.
// The purge container stores the JSON response of binlog_server there.
func (r *PerconaServerMySQLReconciler) binlogPurgeJobOutput(ctx context.Context, job *batchv1.Job, succeeded bool) (string, error) {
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
			if succeeded && cs.State.Terminated.ExitCode != 0 {
				continue
			}
			return strings.TrimSpace(cs.State.Terminated.Message), nil
		}
	}

	return "", errors.Errorf("no terminated %s container found for job %s", binlogserver.PurgeContainerName, job.Name)
}
