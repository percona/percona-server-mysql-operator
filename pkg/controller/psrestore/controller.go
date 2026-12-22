/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package psrestore

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sretry "k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
	"github.com/percona/percona-server-mysql-operator/pkg/haproxy"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
	"github.com/percona/percona-server-mysql-operator/pkg/pitr"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
	"github.com/percona/percona-server-mysql-operator/pkg/router"
	utilk8s "github.com/percona/percona-server-mysql-operator/pkg/util/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/xtrabackup"
	"github.com/percona/percona-server-mysql-operator/pkg/xtrabackup/storage"
)

// PerconaServerMySQLRestoreReconciler reconciles a PerconaServerMySQLRestore object
type PerconaServerMySQLRestoreReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	ServerVersion    *platform.ServerVersion
	ClientCmd        clientcmd.Client
	NewStorageClient storage.NewClientFunc
	// APIReader reads directly from the API server, bypassing the cache.
	// It is used where a stale read is unsafe and must be set.
	APIReader client.Reader

	sm sync.Map
}

// binlogPurgeInProgress reports whether the binlog server of the cluster is
// stopped for a binlog purge, reading the cluster directly from the API server.
func (r *PerconaServerMySQLRestoreReconciler) binlogPurgeInProgress(ctx context.Context, cluster *apiv1.PerconaServerMySQL) (bool, error) {
	actual := new(apiv1.PerconaServerMySQL)
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(cluster), actual); err != nil {
		return false, errors.Wrapf(err, "get cluster %s", cluster.Name)
	}
	return actual.BinlogPurgeInProgress(), nil
}

var ErrWaitingTermination error = errors.New("waiting for MySQL pods to terminate")

//+kubebuilder:rbac:groups=ps.percona.com,resources=perconaservermysqlrestores;perconaservermysqlrestores/status;perconaservermysqlrestores/finalizers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the PerconaServerMySQLRestore object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.9.2/pkg/reconcile
func (r *PerconaServerMySQLRestoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithName("PerconaServerMySQLRestore").WithValues("name", req.Name, "namespace", req.Namespace)

	cr := &apiv1.PerconaServerMySQLRestore{}
	err := r.Get(ctx, req.NamespacedName, cr)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, errors.Wrapf(err, "get CR %s", req.NamespacedName)
	}

	status := cr.Status
	if status.State == apiv1.RestoreError {
		if cr.Generation == status.ErroredGeneration || status.ErroredGeneration == 0 {
			log.V(1).Info("Restore errored out and its spec has not changed since, not retrying it",
				"stateDesc", status.StateDesc, "generation", cr.Generation)
			return ctrl.Result{}, nil
		}
		status.State = apiv1.RestoreNew
	}

	defer func() {
		if status.State == apiv1.RestoreError {
			status.ErroredGeneration = cr.Generation
		}

		if !status.Equals(cr.Status) {
			retriable := func(err error) bool {
				return err != nil
			}
			err := k8sretry.OnError(k8sretry.DefaultRetry, retriable, func() error {
				cr := &apiv1.PerconaServerMySQLRestore{}
				if err := r.Get(ctx, req.NamespacedName, cr); err != nil {
					return errors.Wrapf(err, "get %v", req.String())
				}

				cr.Status = status
				log.Info("Updating status", "state", cr.Status.State)
				if err := r.Status().Update(ctx, cr); err != nil {
					return errors.Wrap(err, "update status")
				}

				if err := r.Get(ctx, req.NamespacedName, cr); err != nil {
					return errors.Wrapf(err, "get %v", req.String())
				}
				if cr.Status.State != status.State || cr.Status.StateDesc != status.StateDesc {
					return fmt.Errorf(
						"status was not updated to %s (%q); got %s (%q)",
						status.State, status.StateDesc, cr.Status.State, cr.Status.StateDesc,
					)
				}
				return nil
			})
			if err != nil {
				log.Error(err, "failed to update status")
				return
			}

			log.V(1).Info("status updated", "state", status.State)
		}

		switch status.State {
		case apiv1.RestoreFailed, apiv1.RestoreSucceeded, apiv1.RestoreError:
			if err := k8s.ReleaseLease(ctx, r.Client, naming.RestoreLeaseName(cr.Spec.ClusterName), naming.LeaseHolderName(cr.Name, string(cr.GetUID())), cr.Namespace); err != nil && !errors.Is(err, k8s.ErrLeaseAlreadyHeld) {
				log.Error(err, "failed to release restore lease")
			}
		default:
		}
	}()

	switch status.State {
	case apiv1.RestoreFailed, apiv1.RestoreSucceeded:
		cluster := new(apiv1.PerconaServerMySQL)
		nn := types.NamespacedName{Name: cr.Spec.ClusterName, Namespace: cr.Namespace}
		if err := r.Get(ctx, nn, cluster); err != nil {
			if k8serrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, errors.Wrapf(err, "get cluster %s", nn)
		}
		if err := cluster.CheckNSetDefaults(ctx, r.ServerVersion); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "check n set defaults")
		}
		if err := r.cleanupPITRConfigSecret(ctx, cr, cluster); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "cleanup pitr config secret")
		}
		return ctrl.Result{}, nil
	}

	status.StateDesc = ""

	cluster := &apiv1.PerconaServerMySQL{}
	nn := types.NamespacedName{Name: cr.Spec.ClusterName, Namespace: cr.Namespace}
	if err := r.Get(ctx, nn, cluster); err != nil {
		if k8serrors.IsNotFound(err) {
			status.State = apiv1.RestoreError
			status.StateDesc = fmt.Sprintf("PerconaServerMySQL %s in namespace %s is not found", cr.Spec.ClusterName, cr.Namespace)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, errors.Wrapf(err, "get cluster %s", nn)
	}
	if err := cluster.CheckNSetDefaults(ctx, r.ServerVersion); err != nil {
		return ctrl.Result{}, errors.Wrap(err, "check n set defaults")
	}

	if ok, err := r.tryAcquireLease(ctx, cr, &status); err != nil {
		return ctrl.Result{}, errors.Wrap(err, "try to acquire lease")
	} else if !ok {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	job := &batchv1.Job{
		Name:      xtrabackup.RestoreJobName(cluster, cr),
		Namespace: req.Namespace,
	}
	err = r.Get(ctx, client.ObjectKeyFromObject(job), job)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, errors.Wrapf(err, "get job %s", job.Name)
	}
	restoreJobNotFound := k8serrors.IsNotFound(err)

	restoreJobCompleted := false
	if !restoreJobNotFound {
		for _, cond := range job.Status.Conditions {
			if cond.Type != batchv1.JobComplete || cond.Status != corev1.ConditionTrue {
				continue
			}
			restoreJobCompleted = true
			break
		}
	}

	if restoreJobCompleted {
		if err := r.reconcilePITRConfigSecret(ctx, cr, cluster); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "reconcile pitr config secret")
		}

		// The prepare job was added in 1.3.0. Older init images don't have run-prepare-restore.sh.
		if cluster.CompareVersion("1.3.0") >= 0 {
			if state, err := r.reconcilePrepareJob(ctx, cr, cluster); err != nil {
				return ctrl.Result{}, errors.Wrap(err, "reconcile prepare job")
			} else if state != apiv1.RestoreSucceeded {
				status.State = state
				if state == apiv1.RestoreFailed {
					status.StateDesc = fmt.Sprintf("prepare job %s failed", xtrabackup.PrepareJobName(cr))
					return ctrl.Result{}, nil
				}
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
		}

		if cr.Spec.PITR != nil {
			pitrState, err := r.reconcilePITRJob(ctx, cr, cluster)
			if err != nil {
				return ctrl.Result{}, errors.Wrap(err, "reconcile pitr job")
			}
			status.State = pitrState
			if pitrState != apiv1.RestoreSucceeded {
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
		}

		if cluster.Spec.Pause {
			if cluster.CompareVersion("1.1.0") >= 0 || cluster.AppliedIsGR() {
				if err := r.deletePVCs(ctx, cluster); err != nil {
					return ctrl.Result{}, errors.Wrap(err, "delete PVCs")
				}
			}
			if err := r.unpauseCluster(ctx, cluster); err != nil {
				return ctrl.Result{}, errors.Wrap(err, "unpause cluster")
			}
		}

		if cond := meta.FindStatusCondition(cluster.Status.Conditions, apiv1.ConditionBootstrapFailed); bootstrapFailedAfter(cond, job.Status.CompletionTime) {
			status.State = apiv1.RestoreFailed
			status.StateDesc = fmt.Sprintf("cluster failed to bootstrap after restore: %s", cond.Message)
			log.Info("Cluster failed to bootstrap after restore", "restore", cr.Name, "cluster", cluster.Name, "reason", cond.Reason)
			return ctrl.Result{}, nil
		}

		if !clusterReadyAfterRestore(cluster) {
			status.State = apiv1.RestoreRunning
			status.StateDesc = "Waiting for cluster to become ready after restore"
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		if err := r.cleanupPITRConfigSecret(ctx, cr, cluster); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "cleanup pitr config secret")
		}
		status.State = apiv1.RestoreSucceeded
		log.Info("PerconaServerMySQLRestore is finished", "restore", cr.Name, "cluster", cluster.Name)
		return ctrl.Result{}, nil
	}

	if status.State == apiv1.RestoreNew {
		backup, err := utilk8s.GetRunningBackup(ctx, r.Client, cr.Spec.ClusterName, cr.Namespace)
		if err != nil {
			return ctrl.Result{}, errors.Wrap(err, "get running backups list")
		}
		if backup != nil {
			status.State = apiv1.RestoreNew
			status.StateDesc = fmt.Sprintf("PerconaServerMySQLBackup %s is still running", backup.Name)
			log.Info("PerconaServerMySQLBackup is still running", "backup", backup.Name)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		// The restore lease is held at this point. The cluster is read from the
		// API server, not from the cache: the binlog purge sets its condition
		// before it re-checks the restore lease, so either the purge sees this
		// restore and backs off, or this restore sees the purge and waits.
		if cr.Status.State == apiv1.RestoreError {
			reset := cr.DeepCopy()
			reset.Status = status
			if err := r.Status().Update(ctx, reset); err != nil {
				return ctrl.Result{}, errors.Wrap(err, "reset restore status before checking binlog purge")
			}
			cr = reset
		}

		purgeInProgress, err := r.binlogPurgeInProgress(ctx, cluster)
		if err != nil {
			return ctrl.Result{}, errors.Wrap(err, "check binlog purge")
		}
		if purgeInProgress {
			status.State = apiv1.RestoreNew
			status.StateDesc = "Binlog purge is in progress"
			log.Info("Binlog purge is in progress, waiting for it to finish")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		if err := r.validate(ctx, cr, cluster); err != nil {
			status.State = apiv1.RestoreError
			status.StateDesc = errors.Cause(err).Error()
			return ctrl.Result{}, nil
		}

		if cr.Spec.PITR != nil {
			if !cluster.PiTREnabled() && restoreBinlogServer(cr) == nil {
				status.State = apiv1.RestoreError
				status.StateDesc = "Binlog server is not enabled for the cluster"
				return ctrl.Result{}, nil
			}

			if err := r.reconcilePITRConfigSecret(ctx, cr, cluster); err != nil {
				status.State = apiv1.RestoreError
				status.StateDesc = errors.Wrap(err, "reconcile pitr config secret").Error()
				return ctrl.Result{}, nil
			}

			if err := r.validatePITRTarget(ctx, cr, cluster); err != nil {
				status.State = apiv1.RestoreError
				status.StateDesc = errors.Wrap(err, "validate pitr target").Error()
				return ctrl.Result{}, nil
			}
		}
	}

	// The above code is to prevent multiple restores from running at the same time. It works only if restore job is created.
	// But if multiple restores are created at the same time, then the above code will not work, because there are no restore jobs yet.
	// Therefore, we need to use sync.Map to prevent multiple restores from creating restore jobs at the same time.
	if _, ok := r.sm.LoadOrStore(cr.Spec.ClusterName, 1); ok {
		return ctrl.Result{RequeueAfter: time.Second * 5}, nil
	}
	defer r.sm.Delete(cr.Spec.ClusterName)

	// Every check has passed. From here on the restore is stopping the cluster
	// and says so, and the checks above are not run again. A Running restore
	// is further along than that and keeps its state.
	if status.State == apiv1.RestoreNew {
		status.State = apiv1.RestoreStarting
	}

	log.Info("Pausing cluster", "cluster", cluster.Name)
	if err := r.pauseCluster(ctx, cluster); err != nil {
		if errors.Is(err, ErrWaitingTermination) {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return ctrl.Result{}, errors.Wrap(err, "pause cluster")
	}
	log.Info("Cluster paused", "cluster", cluster.Name)

	if cluster.AppliedIsGR() {
		if err := r.removeBootstrapCondition(ctx, cluster); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "remove bootstrap condition")
		}
	}

	if restoreJobNotFound {
		log.Info("Creating restore job", "jobName", job.Name)

		// The cluster is already stopped, so an error here ends the attempt
		// for good: Failed is final, and the cluster keeps its pause, the
		// operator never starts a cluster on its own. A short retry rides out
		// an API hiccup, so only what is really gone, like a backup deleted
		// while the pods were stopping, gets there.
		var job *batchv1.Job
		err := k8sretry.OnError(k8sretry.DefaultBackoff, func(error) bool { return true }, func() error {
			restorer, err := r.getRestorer(ctx, cr, cluster)
			if err != nil {
				return errors.Wrap(err, "get restorer")
			}
			job, err = restorer.Job(ctx)
			return errors.Wrap(err, "get job")
		})
		if err != nil {
			status.State = apiv1.RestoreFailed
			status.StateDesc = err.Error()
			return ctrl.Result{}, nil
		}

		if err := r.Create(ctx, job); err != nil {
			return ctrl.Result{}, errors.Wrapf(err, "create job %s/%s", job.Namespace, job.Name)
		}

		return ctrl.Result{}, nil
	}

	switch status.State {
	case apiv1.RestoreStarting, apiv1.RestoreRunning:
		if job.Status.Active > 0 {
			status.State = apiv1.RestoreRunning
			return ctrl.Result{}, nil
		}

		for _, cond := range job.Status.Conditions {
			if cond.Status != corev1.ConditionTrue {
				continue
			}

			switch cond.Type {
			case batchv1.JobFailed:
				status.State = apiv1.RestoreFailed
			}
		}
	case apiv1.RestoreFailed, apiv1.RestoreSucceeded:
		return ctrl.Result{}, nil
	default:
		status.State = apiv1.RestoreStarting
	}

	return ctrl.Result{}, nil
}

func (r *PerconaServerMySQLRestoreReconciler) reconcilePITRConfigSecret(ctx context.Context,
	cr *apiv1.PerconaServerMySQLRestore,
	cluster *apiv1.PerconaServerMySQL,
) error {
	if cr.Spec.PITR == nil || binlogserver.RestoreSpec(cluster, cr) == nil {
		return nil
	}

	spec := binlogserver.RestoreSpec(cluster, cr)
	if spec.Image == "" {
		return errors.New("binlogServer.image is not specified")
	}
	spec.SetDefaults()

	config, err := binlogserver.GetConfiguration(ctx, r.Client, cluster, spec)
	if err != nil {
		return errors.Wrap(err, "configuration from spec")
	}

	configSecret := &corev1.Secret{
		Name:        binlogserver.RestoreConfigSecretName(cluster, cr),
		Namespace:   cluster.Namespace,
		Labels:      cluster.GlobalLabels(),
		Annotations: cluster.GlobalAnnotations(),
	}

	configBytes, err := json.Marshal(config)
	if err != nil {
		return errors.Wrap(err, "marshal binlog server config")
	}

	configSecret.Data = map[string][]byte{
		binlogserver.ConfigKey: configBytes,
	}
	if err := controllerutil.SetOwnerReference(cr, configSecret, r.Scheme); err != nil {
		return errors.Wrap(err, "set owner reference")
	}

	if err := k8s.EnsureObjectWithHash(ctx, r.Client, cr, configSecret, r.Scheme); err != nil {
		return errors.Wrap(err, "reconcile secret")
	}

	return nil
}

func (r *PerconaServerMySQLRestoreReconciler) cleanupPITRConfigSecret(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLRestore,
	cluster *apiv1.PerconaServerMySQL,
) error {
	if cr.Spec.PITR == nil {
		return nil
	}

	if err := r.Delete(ctx, &appsv1.StatefulSet{
		Name:      binlogserver.RestoreName(cluster, cr),
		Namespace: cluster.Namespace,
	}); err != nil && !k8serrors.IsNotFound(err) {
		return errors.Wrap(err, "delete statefulset")
	}

	if err := r.Delete(ctx, &corev1.Secret{
		Name:      binlogserver.RestoreConfigSecretName(cluster, cr),
		Namespace: cluster.Namespace,
	}); err != nil && !k8serrors.IsNotFound(err) {
		return errors.Wrap(err, "delete config secret")
	}

	return nil
}

func restoreBinlogServer(cr *apiv1.PerconaServerMySQLRestore) *apiv1.BinlogServerSpec {
	if cr.Spec.PITR == nil || cr.Spec.PITR.BackupSource == nil {
		return nil
	}
	return cr.Spec.PITR.BackupSource.BinlogServer
}

func (r *PerconaServerMySQLRestoreReconciler) validatePITRTarget(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLRestore,
	cluster *apiv1.PerconaServerMySQL,
) error {
	if _, _, err := binlogserver.SearchArgs(cr); err != nil {
		return errors.Wrap(binlogserver.ErrInvalidTarget, err.Error())
	}

	st, err := r.binlogArchiveStorage(ctx, cr, cluster)
	if err != nil {
		return err
	}

	return binlogserver.ValidateTarget(ctx, st, cr)
}

func (r *PerconaServerMySQLRestoreReconciler) binlogArchiveStorage(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLRestore,
	cluster *apiv1.PerconaServerMySQL,
) (storage.Storage, error) {
	if r.NewStorageClient == nil {
		return nil, errors.New("storage client is not configured")
	}

	spec := binlogserver.RestoreSpec(cluster, cr)
	if spec == nil || spec.Storage.S3 == nil {
		return nil, errors.New("binlog server S3 storage is not configured")
	}

	bcp, err := getBackup(ctx, r.Client, cr, cluster)
	if err != nil {
		return nil, err
	}
	verifyTLS := true
	if bcp.Status.Storage != nil && bcp.Status.Storage.VerifyTLS != nil {
		verifyTLS = *bcp.Status.Storage.VerifyTLS
	}
	opts, err := storage.GetS3OptionsFromSpec(ctx, r.Client, cluster.Namespace, spec.Storage.S3, verifyTLS)
	if err != nil {
		return nil, err
	}
	return r.NewStorageClient(ctx, opts)
}

func (r *PerconaServerMySQLRestoreReconciler) reconcilePrepareJob(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLRestore,
	cluster *apiv1.PerconaServerMySQL,
) (apiv1.RestoreState, error) {
	prepareJob := &batchv1.Job{}
	nn := types.NamespacedName{Name: xtrabackup.PrepareJobName(cr), Namespace: cr.Namespace}
	err := r.Get(ctx, nn, prepareJob)
	if err == nil {
		if prepareJob.Status.Active > 0 {
			return apiv1.RestoreRunning, nil
		}

		for _, cond := range prepareJob.Status.Conditions {
			if cond.Status != corev1.ConditionTrue {
				continue
			}

			switch cond.Type {
			case batchv1.JobFailed:
				return apiv1.RestoreFailed, nil
			case batchv1.JobComplete:
				return apiv1.RestoreSucceeded, nil
			}
		}

		return apiv1.RestoreRunning, nil
	}

	if !k8serrors.IsNotFound(err) {
		return "", errors.Wrapf(err, "get prepare job %s", nn)
	}

	bcp, err := getBackup(ctx, r.Client, cr, cluster)
	if err != nil {
		return "", errors.Wrap(err, "get backup")
	}

	initImage, err := k8s.InitImage(ctx, r.Client, cluster, cluster.Spec.Backup)
	if err != nil {
		return "", errors.Wrap(err, "get operator image")
	}

	job := xtrabackup.PrepareJob(cluster, cr, bcp.Status.Storage, initImage)
	if err := controllerutil.SetControllerReference(cr, job, r.Scheme); err != nil {
		return "", errors.Wrapf(err, "set controller reference to Job %s/%s", job.Namespace, job.Name)
	}

	if err := r.Create(ctx, job); err != nil {
		return "", errors.Wrapf(err, "create prepare job %s/%s", job.Namespace, job.Name)
	}
	return apiv1.RestoreRunning, nil
}

func (r *PerconaServerMySQLRestoreReconciler) reconcilePITRJob(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLRestore,
	cluster *apiv1.PerconaServerMySQL,
) (apiv1.RestoreState, error) {
	log := logf.FromContext(ctx)

	pitrJob := &batchv1.Job{}
	nn := types.NamespacedName{Name: pitr.JobName(cr), Namespace: cr.Namespace}
	err := r.Get(ctx, nn, pitrJob)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return "", errors.Wrapf(err, "get pitr job %s", nn)
		}

		log.Info("Creating PITR restore job", "jobName", nn.Name)

		bcp, err := getBackup(ctx, r.Client, cr, cluster)
		if err != nil {
			return "", errors.Wrap(err, "get backup")
		}

		initImage, err := k8s.InitImage(ctx, r.Client, cluster, cluster.Spec.Backup)
		if err != nil {
			return "", errors.Wrap(err, "get operator image")
		}

		job, err := pitr.RestoreJob(cluster, cr, bcp.Status.Storage, initImage)
		if err != nil {
			return "", errors.Wrap(err, "pitr restore job")
		}
		if err := controllerutil.SetControllerReference(cr, job, r.Scheme); err != nil {
			return "", errors.Wrapf(err, "set controller reference to Job %s/%s", job.Namespace, job.Name)
		}

		if err := r.Create(ctx, job); err != nil {
			return "", errors.Wrapf(err, "create pitr job %s/%s", job.Namespace, job.Name)
		}

		return apiv1.RestoreRunning, nil
	}

	if pitrJob.Status.Active > 0 {
		return apiv1.RestoreRunning, nil
	}

	for _, cond := range pitrJob.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}

		switch cond.Type {
		case batchv1.JobFailed:
			return apiv1.RestoreFailed, nil
		case batchv1.JobComplete:
			return apiv1.RestoreSucceeded, nil
		}
	}

	return apiv1.RestoreRunning, nil
}

func (r *PerconaServerMySQLRestoreReconciler) deletePVCs(ctx context.Context, cluster *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx)

	pvcs, err := k8s.PVCsByLabels(ctx, r.Client, mysql.MatchLabels(cluster), cluster.Namespace)
	if err != nil {
		return errors.Wrap(err, "get PVC list")
	}

	for _, pvc := range pvcs {
		if pvc.Name == fmt.Sprintf("%s-%s-mysql-0", mysql.DataVolumeName, cluster.Name) {
			continue
		}

		if err := r.Delete(ctx, &pvc); err != nil {
			if !k8serrors.IsNotFound(err) {
				log.Error(err, "failed to delete PVC")
			}
			continue
		}

		log.Info("Deleted PVC after restore", "pvc", pvc.Name)
	}

	return nil
}

func (r *PerconaServerMySQLRestoreReconciler) removeBootstrapCondition(ctx context.Context, cluster *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx)

	err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		c := &apiv1.PerconaServerMySQL{}
		nn := types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}
		if err := r.Get(ctx, nn, c); err != nil {
			return err
		}

		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type:    apiv1.ConditionInnoDBClusterBootstrapped,
			Status:  metav1.ConditionFalse,
			Reason:  apiv1.ConditionInnoDBClusterBootstrapped,
			Message: "InnoDB cluster is not bootstrapped after restore",
		})

		return r.Client.Status().Update(ctx, c)
	})

	log.Info("Set condition to false", "condition", apiv1.ConditionInnoDBClusterBootstrapped)

	return err
}

func (r *PerconaServerMySQLRestoreReconciler) pauseCluster(ctx context.Context, cluster *apiv1.PerconaServerMySQL) error {
	err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		c := &apiv1.PerconaServerMySQL{}
		nn := types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}
		if err := r.Get(ctx, nn, c); err != nil {
			return err
		}

		c.Spec.Pause = true

		if err := r.Patch(ctx, c, client.MergeFrom(cluster)); err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return errors.Wrapf(err, "patch cluster %s/%s", cluster.Namespace, cluster.Name)
	}

	sts := &appsv1.StatefulSet{}
	nn := types.NamespacedName{Name: mysql.Name(cluster), Namespace: cluster.Namespace}
	if err := r.Get(ctx, nn, sts); err != nil {
		return errors.Wrapf(err, "get statefulset %s", nn)
	}

	if sts.Status.Replicas != 0 {
		return ErrWaitingTermination
	}

	switch cluster.Spec.MySQL.ClusterType {
	case apiv1.ClusterTypeAsync:
		nn = types.NamespacedName{Name: orchestrator.Name(cluster), Namespace: cluster.Namespace}
		err := r.Get(ctx, nn, sts)
		if client.IgnoreNotFound(err) != nil {
			return errors.Wrapf(err, "get statefulset %s", nn)
		}
		if !k8serrors.IsNotFound(err) && sts.Status.Replicas != 0 {
			return ErrWaitingTermination
		}
	case apiv1.ClusterTypeGR:
		if cluster.HAProxyEnabled() {
			sts := new(appsv1.StatefulSet)
			nn = types.NamespacedName{Name: haproxy.Name(cluster), Namespace: cluster.Namespace}
			if err := r.Get(ctx, nn, sts); err != nil {
				return errors.Wrapf(err, "get deployment %s", nn)
			}
			if sts.Status.Replicas != 0 {
				return ErrWaitingTermination
			}
		}

		if cluster.RouterEnabled() {
			deployment := new(appsv1.Deployment)
			nn = types.NamespacedName{Name: router.Name(cluster), Namespace: cluster.Namespace}
			if err := r.Get(ctx, nn, deployment); err != nil {
				return errors.Wrapf(err, "get deployment %s", nn)
			}
			if deployment.Status.Replicas != 0 {
				return ErrWaitingTermination
			}
		}
	}

	return nil
}

func (r *PerconaServerMySQLRestoreReconciler) unpauseCluster(ctx context.Context, cluster *apiv1.PerconaServerMySQL) error {
	return k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		c := &apiv1.PerconaServerMySQL{}
		nn := types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}
		if err := r.Get(ctx, nn, c); err != nil {
			return err
		}

		c.Spec.Pause = false

		return r.Patch(ctx, c, client.MergeFrom(cluster))
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *PerconaServerMySQLRestoreReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&apiv1.PerconaServerMySQLRestore{}).
		Named("psrestore-controller").
		Owns(&batchv1.Job{}).
		Complete(r)
}

func (r *PerconaServerMySQLRestoreReconciler) validate(ctx context.Context, cr *apiv1.PerconaServerMySQLRestore, cluster *apiv1.PerconaServerMySQL) error {
	bcp, err := getBackup(ctx, r.Client, cr, cluster)
	if err != nil {
		return err
	}

	if bs := cr.Spec.BackupSource; bs != nil {
		storage := bs.Storage
		destination := bs.Destination
		if destination == "" {
			return errors.New("backupSource.destination is empty")
		}
		if storage == nil {
			return errors.New("backupSource.storage is empty")
		}
	} else {
		storageName := bcp.Spec.StorageName
		var ok bool
		_, ok = cluster.Spec.Backup.Storages[storageName]
		if !ok {
			return errors.Errorf("%s not found in spec.backup.storages in PerconaServerMySQL CustomResource", storageName)
		}
	}
	if bcp.Status.Storage == nil {
		return errors.New("backup's status.storage is empty")
	}
	restorer, err := r.getRestorer(ctx, cr, cluster)
	if err != nil {
		return errors.Wrap(err, "get restorer")
	}
	if err := restorer.Validate(ctx); err != nil {
		return err
	}

	return nil
}

func (r *PerconaServerMySQLRestoreReconciler) tryAcquireLease(ctx context.Context, cr *apiv1.PerconaServerMySQLRestore, status *apiv1.PerconaServerMySQLRestoreStatus) (bool, error) {
	log := logf.FromContext(ctx).WithName("tryAcquireLease")

	leaseHolder := naming.LeaseHolderName(cr.Name, string(cr.GetUID()))
	activeRestore := ""
	checkStale := func(ctx context.Context, lease *coordv1.Lease) (bool, error) {
		if lease.Spec.HolderIdentity == nil {
			return true, nil
		}
		restoreName, restoreUID := naming.ParseLeaseHolder(*lease.Spec.HolderIdentity)
		if restoreName == "" || restoreUID == "" {
			log.Info("Restore lease holder is malformed, acquiring lease anyway")
			return true, nil
		}
		if *lease.Spec.HolderIdentity == leaseHolder {
			return true, nil
		}
		activeRestore = restoreName
		active, err := utilk8s.IsRestoreActive(ctx, r.Client, restoreName, lease.Namespace)
		if err != nil {
			return false, err
		}
		return !active, nil
	}

	if err := k8s.AcquireLease(ctx, r.Client, naming.RestoreLeaseName(cr.Spec.ClusterName), leaseHolder, cr.Namespace, checkStale); err != nil {
		if errors.Is(err, k8s.ErrLeaseAlreadyHeld) || k8serrors.IsAlreadyExists(err) || k8serrors.IsConflict(err) {
			status.State = apiv1.RestoreNew
			status.StateDesc = fmt.Sprintf("PerconaServerMySQLRestore %s is already running", activeRestore)
			log.Info("PerconaServerMySQLRestore is already running", "restore", activeRestore)
			return false, nil
		} else {
			return false, errors.Wrap(err, "failed to acquire lease")
		}
	}
	return true, nil
}

// clusterReadyAfterRestore reports whether the restore can be marked complete.
// For auto bootstrap we wait for the cluster to actually come back: StateReady,
// plus a re-bootstrapped InnoDB cluster for GR (the restore resets that condition).
// For manual bootstrap the cluster never self-bootstraps, so once it's awaiting
// external bootstrap we stop waiting and let the restore finish.
func clusterReadyAfterRestore(cluster *apiv1.PerconaServerMySQL) bool {
	if cluster.IsAwaitingExternalBootstrap() {
		return true
	}
	if cluster.Status.State != apiv1.StateReady {
		return false
	}
	if cluster.AppliedIsGR() {
		return meta.IsStatusConditionTrue(cluster.Status.Conditions, apiv1.ConditionInnoDBClusterBootstrapped)
	}
	return true
}

func bootstrapFailedAfter(cond *metav1.Condition, jobCompletion *metav1.Time) bool {
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return false
	}
	return jobCompletion == nil || cond.LastTransitionTime.After(jobCompletion.Time)
}
