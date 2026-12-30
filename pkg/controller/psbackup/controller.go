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

package psbackup

import (
	"context"
	"fmt"
	"strings"
	"time"

	humanize "github.com/dustin/go-humanize"
	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	k8sretry "k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
	k8sutil "github.com/percona/percona-server-mysql-operator/pkg/util/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/xtrabackup"
	xbstorage "github.com/percona/percona-server-mysql-operator/pkg/xtrabackup/storage"
)

// PerconaServerMySQLBackupReconciler reconciles a PerconaServerMySQLBackup object
type PerconaServerMySQLBackupReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	ServerVersion    *platform.ServerVersion
	ClientCmd        clientcmd.Client
	NewStorageClient xbstorage.NewClientFunc

	NewSidecarClient xtrabackup.NewSidecarClientFunc
}

//+kubebuilder:rbac:groups=ps.percona.com,resources=perconaservermysqlbackups;perconaservermysqlbackups/status;perconaservermysqlbackups/finalizers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch

const controllerName = "psbackup-controller"

const backupSizeRetryTimeout = 5 * time.Minute

var ErrBackupSizeUnavailable = errors.New("backup_size not found in xtrabackup_info; PXB 8.4.0-6+ is required")

// SetupWithManager sets up the controller with the Manager.
func (r *PerconaServerMySQLBackupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&apiv1.PerconaServerMySQLBackup{}).
		Named(controllerName).
		Complete(r)
}

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the PerconaServerMySQLBackup object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.9.2/pkg/reconcile
func (r *PerconaServerMySQLBackupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithName("PerconaServerMySQLBackup")

	rr := ctrl.Result{RequeueAfter: 5 * time.Second}

	cr := &apiv1.PerconaServerMySQLBackup{}
	if err := r.Client.Get(ctx, req.NamespacedName, cr); err != nil {
		if k8serrors.IsNotFound(err) {
			return rr, nil
		}

		return rr, errors.Wrapf(err, "get %v", req.NamespacedName.String())
	}

	status := *cr.Status.DeepCopy()

	defer func() {
		if status.Equals(&cr.Status) {
			return
		}
		if status.State != cr.Status.State && status.StateDesc == cr.Status.StateDesc {
			status.StateDesc = ""
		}

		err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
			actual := &apiv1.PerconaServerMySQLBackup{}
			if err := r.Get(ctx, req.NamespacedName, actual); err != nil {
				return errors.Wrapf(err, "get %v", req.NamespacedName.String())
			}

			// The kube API contains a status different from what we observed.
			// We return an error since we could be reading from a stale cache, and may
			// potentially forcefully overwrite any previously set status.
			if !actual.Status.Equals(&cr.Status) {
				return errors.New("actual status different from initially observed status")
			}

			actual.Status = status
			log.Info("Updating status", "state", actual.Status.State)
			return r.Client.Status().Update(ctx, actual)
		})
		if err != nil {
			log.Error(err, "Failed to update backup status")
		}
	}()

	if err := r.checkFinalizers(ctx, cr); err != nil {
		return ctrl.Result{}, errors.Wrap(err, "run finalizers")
	}

	switch cr.Status.State {
	case apiv1.BackupFailed, apiv1.BackupSucceeded, apiv1.BackupError:
		if err := r.releaseLeaseIfAcquired(ctx, cr, &status); err != nil {
			return rr, errors.Wrap(err, "release lease")
		}
		return rr, nil
	}

	cluster := &apiv1.PerconaServerMySQL{}
	nn := types.NamespacedName{Name: cr.Spec.ClusterName, Namespace: cr.Namespace}
	if err := r.Client.Get(ctx, nn, cluster); err != nil {
		if k8serrors.IsNotFound(err) {
			status.State = apiv1.BackupError
			status.StateDesc = fmt.Sprintf("PerconaServerMySQL %s in namespace %s is not found", cr.Spec.ClusterName, cr.Namespace)
			return ctrl.Result{}, nil
		}
		return rr, errors.Wrapf(err, "get %v", nn.String())
	}

	if err := cluster.CheckNSetDefaults(ctx, r.ServerVersion); err != nil {
		return rr, errors.Wrapf(err, "check and set defaults for %v", nn.String())
	}

	if cluster.Spec.Backup == nil || !cluster.Spec.Backup.Enabled {
		status.State = apiv1.BackupError
		status.StateDesc = "spec.backup not found in PerconaServerMySQL CustomResource or backups are disabled"
		return ctrl.Result{}, nil
	}

	job := &batchv1.Job{}
	nn = xtrabackup.JobNamespacedName(cluster, cr)
	err := r.Get(ctx, nn, job)
	if err != nil && !k8serrors.IsNotFound(err) {
		return rr, errors.Wrapf(err, "get job %v", nn.String())
	}

	if k8serrors.IsNotFound(err) && cr.IsStartingDeadlineExceeded(cluster, time.Now()) {
		status.State = apiv1.BackupError
		status.StateDesc = "backup did not start before startingDeadlineSeconds expired"
		if err := r.releaseLeaseIfAcquired(ctx, cr, &status); err != nil {
			return rr, errors.Wrap(err, "release lease after starting deadline expired")
		}
		return ctrl.Result{}, nil
	}
	if err == nil && cr.IsSuspendedDeadlineExceeded(cluster, job, time.Now()) {
		if err := r.Delete(ctx, job); client.IgnoreNotFound(err) != nil {
			return rr, errors.Wrap(err, "delete backup job after suspended deadline expired")
		}
		status.State = apiv1.BackupFailed
		status.StateDesc = "backup did not resume before suspendedDeadlineSeconds expired"
		if err := r.releaseLeaseIfAcquired(ctx, cr, &status); err != nil {
			return rr, errors.Wrap(err, "release lease after suspended deadline expired")
		}
		return ctrl.Result{}, nil
	}

	if status.State == apiv1.BackupNew {
		if ok, err := r.tryAcquireLease(ctx, cr, &status); err != nil {
			return rr, errors.Wrap(err, "try to acquire lease")
		} else if !ok {
			return rr, nil
		}
	}

	if k8serrors.IsNotFound(err) {
		if err := cluster.CanBackup(); err != nil {
			log.Info("PerconaServerMySQL is not ready for backup", "backup", cr.Name, "cluster", cluster.Name, "namespace", cluster.Namespace, "reason", err.Error())
			return rr, nil
		}

		restoreName, err := r.getActiveRestore(ctx, cr)
		if err != nil {
			return ctrl.Result{}, errors.Wrap(err, "get active restore")
		}
		if restoreName != "" {
			status.State = apiv1.BackupError
			status.StateDesc = fmt.Sprintf("backup cannot run while restore %s is in progress", restoreName)
			return ctrl.Result{}, nil
		}

		storage, ok := cluster.Spec.Backup.Storages[cr.Spec.StorageName]
		if !ok {
			status.State = apiv1.BackupError
			status.StateDesc = fmt.Sprintf("%s not found in spec.backup.storages in PerconaServerMySQL CustomResource", cr.Spec.StorageName)
			return rr, nil
		}

		if err := r.setIncrementalBaseAnnotations(ctx, cr, storage); err != nil {
			status.State = apiv1.BackupError
			status.StateDesc = "failed to set incremental base annotations: " + err.Error()
			return rr, nil
		}

		backupSource, err := r.getBackupSource(ctx, cr, cluster)
		if err != nil {
			status.State = apiv1.BackupError
			status.StateDesc = fmt.Sprintf("failed to get the source host for backup: %v", err)
			return ctrl.Result{}, nil
		}

		if err := r.prepareStatus(cr, cluster, storage, &status, backupSource); err != nil {
			status.State = apiv1.BackupError
			status.StateDesc = "failed to prepare backup job: " + err.Error()
			return ctrl.Result{}, nil
		}

		if err := r.validateStorage(ctx, cr.Spec.StorageName, cluster, status); err != nil {
			status.State = apiv1.BackupError
			status.StateDesc = "failed to validate storage: " + err.Error()
			return ctrl.Result{}, nil
		}

		if cr.Status.State != apiv1.BackupStarting {
			// Set the state before creating the Job so restore can see that backup is starting.
			status.State = apiv1.BackupStarting
			status.StateDesc = ""
			return rr, nil
		}

		if cluster.OrchestratorEnabled() {
			if err := r.renewDowntime(ctx, cr, cluster, backupSource); err != nil {
				return rr, errors.Wrap(err, "renew downtime for backup source")
			}
		}

		log.Info("Creating backup job", "jobName", nn.Name)
		if err := r.createBackupJob(ctx, cr, cluster, storage, status.Destination, backupSource); err != nil {
			return rr, errors.Wrap(err, "failed to create backup job")
		}

		return rr, nil
	}

	var jobFinishState apiv1.BackupState
	for _, cond := range job.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}

		switch cond.Type {
		case batchv1.JobFailed:
			jobFinishState = apiv1.BackupFailed
		case batchv1.JobComplete:
			jobFinishState = apiv1.BackupSucceeded
		}
	}

	if isJobFinished(job) {
		status.CompletedAt = job.Status.CompletionTime
	} else {
		suspend, err := r.handleSuspend(ctx, cr, cluster, job, &status)
		if err != nil {
			return rr, errors.Wrap(err, "handle backup job suspension")
		}
		if suspend {
			return rr, nil
		}
	}

	switch {
	case status.State == apiv1.BackupStarting && jobFinishState == "":
		if job.Status.Active == 0 {
			return rr, nil
		}

		running, err := r.isBackupJobRunning(ctx, cluster, job)
		if err != nil {
			return rr, errors.Wrap(err, "check if backup job is running")
		}

		if running {
			status.State = apiv1.BackupRunning
		}
	case status.State == apiv1.BackupRunning && job.Status.Active > 0:
		// Backup is still running, check and renew downtime before it ends.
		if err := r.renewDowntime(ctx, cr, cluster, status.BackupSource); err != nil {
			return rr, errors.Wrap(err, "renew downtime for backup source")
		}
		return rr, nil
	case jobFinishState != "":
		log.Info("Running post finish tasks")
		status.State = jobFinishState
		if err := r.runPostFinishTasks(ctx, cr, cluster, &status); err != nil {
			// Keep backup in the previous state so post-finish tasks are retried
			// on the next reconcile.
			status.State = cr.Status.State
			return rr, errors.Wrap(err, "run post finish tasks")
		}
		return rr, nil
	default:
		status.State = apiv1.BackupStarting
		status.StateDesc = ""
	}

	return rr, nil
}

func isJobFinished(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Status == corev1.ConditionTrue && (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) {
			return true
		}
	}
	return false
}

func (r *PerconaServerMySQLBackupReconciler) handleSuspend(
	ctx context.Context,
	backup *apiv1.PerconaServerMySQLBackup,
	cluster *apiv1.PerconaServerMySQL,
	job *batchv1.Job,
	status *apiv1.PerconaServerMySQLBackupStatus,
) (bool, error) {
	suspend := false
	if err := cluster.CanBackup(); err != nil {
		logf.FromContext(ctx).Info("PerconaServerMySQL became unready during backup; suspending the backup job", "backup", backup.Name, "cluster", cluster.Name, "namespace", cluster.Namespace, "reason", err.Error())
		suspend = true
	}

	applied := false
	err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		j := &batchv1.Job{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(job), j); err != nil {
			return errors.Wrap(err, "get backup job")
		}
		if isJobFinished(j) {
			return nil
		}
		if ptr.Deref(j.Spec.Suspend, false) == suspend {
			applied = true
			return nil
		}

		j.Spec.Suspend = new(suspend)

		if err := r.Update(ctx, j); err != nil {
			return err
		}
		applied = true
		return nil
	})
	if err != nil {
		return false, errors.Wrap(err, "update backup job")
	}

	if applied && suspend {
		status.State = apiv1.BackupSuspended
		status.StateDesc = ""
	} else if applied && status.State == apiv1.BackupSuspended {
		status.State = apiv1.BackupStarting
		status.StateDesc = ""
	}

	return suspend, nil
}

func (r *PerconaServerMySQLBackupReconciler) validateStorage(ctx context.Context, storageName string, cluster *apiv1.PerconaServerMySQL, status apiv1.PerconaServerMySQLBackupStatus) error {
	storageOpts, err := xbstorage.GetOptionsFromBackupStatus(ctx, r.Client, cluster, storageName, status)
	if err != nil {
		return errors.Wrap(err, "get options")
	}
	if _, err = r.NewStorageClient(ctx, storageOpts); err != nil {
		return errors.Wrap(err, "new client")
	}
	return nil
}

func (r *PerconaServerMySQLBackupReconciler) isBackupJobRunning(ctx context.Context, cluster *apiv1.PerconaServerMySQL, job *batchv1.Job) (bool, error) {
	if len(job.Spec.Template.Spec.Containers) == 0 {
		return false, nil
	}

	srcNode := ""
	destination := ""
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		switch env.Name {
		case "SRC_NODE":
			srcNode = env.Value
		case "BACKUP_DEST":
			destination = env.Value
		}
	}

	sc, err := r.sidecarClient(ctx, cluster, srcNode)
	if err != nil {
		return false, err
	}
	cfg, err := sc.GetRunningBackupConfig(ctx)
	if err != nil {
		return false, errors.Wrap(err, "get running backup config")
	}

	if cfg == nil || cfg.Destination != destination {
		return false, nil
	}

	return true, nil
}

func (r *PerconaServerMySQLBackupReconciler) prepareStatus(
	cr *apiv1.PerconaServerMySQLBackup,
	cluster *apiv1.PerconaServerMySQL,
	storage *apiv1.BackupStorageSpec,
	status *apiv1.PerconaServerMySQLBackupStatus,
	backupSource string,
) error {
	if status.Destination == "" {
		destination, err := xtrabackup.GetDestination(storage, cr, time.Now())
		if err != nil {
			return errors.Wrap(err, "get backup destination")
		}
		status.Destination = destination

	}

	status.Image = cluster.Spec.Backup.Image
	status.Storage = storage.DeepCopy()
	status.BackupSource = backupSource
	status.Type = cr.Spec.Type
	status.Compressed = cr.IsCompressed(storage, cluster.Spec.MySQL.Configuration)

	if status.Storage.EncryptionKeySecret == nil {
		status.Storage.EncryptionKeySecret = cluster.Spec.Backup.EncryptionKeySecret
	}

	return nil
}

func (r *PerconaServerMySQLBackupReconciler) createBackupJob(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLBackup,
	cluster *apiv1.PerconaServerMySQL,
	storage *apiv1.BackupStorageSpec,
	destination apiv1.BackupDestination,
	backupSource string,
) error {
	initImage, err := k8s.InitImage(ctx, r.Client, cluster, cluster.Spec.Backup)
	if err != nil {
		return errors.Wrap(err, "get operator image")
	}
	job, err := xtrabackup.Job(cluster, cr, destination, initImage, storage)
	if err != nil {
		return errors.Wrap(err, "create backup job")
	}

	switch storage.Type {
	case apiv1.BackupStorageS3:
		if storage.S3 == nil {
			return errors.New("s3 is required in storage")
		}

		nn := types.NamespacedName{Name: storage.S3.CredentialsSecret, Namespace: cr.Namespace}
		exists, err := k8s.ObjectExists(ctx, r.Client, nn, &corev1.Secret{})
		if err != nil {
			return errors.Wrapf(err, "check %s exists", nn)
		}

		if !exists {
			return errors.Errorf("secret %s not found", nn)
		}

		if err := xtrabackup.SetStorageS3(job, storage.S3); err != nil {
			return errors.Wrap(err, "set storage S3")
		}

	case apiv1.BackupStorageGCS:
		if storage.GCS == nil {
			return errors.New("gcs is required in storage")
		}

		nn := types.NamespacedName{Name: storage.GCS.CredentialsSecret, Namespace: cr.Namespace}
		exists, err := k8s.ObjectExists(ctx, r.Client, nn, &corev1.Secret{})
		if err != nil {
			return errors.Wrapf(err, "check %s exists", nn)
		}

		if !exists {
			return errors.Errorf("secret %s not found", nn)
		}

		if err := xtrabackup.SetStorageGCS(job, storage.GCS); err != nil {
			return errors.Wrap(err, "set storage GCS")
		}
	case apiv1.BackupStorageAzure:
		if storage.Azure == nil {
			return errors.New("azure is required in storage")
		}

		nn := types.NamespacedName{Name: storage.Azure.CredentialsSecret, Namespace: cr.Namespace}
		exists, err := k8s.ObjectExists(ctx, r.Client, nn, &corev1.Secret{})
		if err != nil {
			return errors.Wrapf(err, "check %s exists", nn)
		}

		if !exists {
			return errors.Errorf("secret %s not found", nn)
		}

		if err := xtrabackup.SetStorageAzure(job, storage.Azure); err != nil {
			return errors.Wrap(err, "set storage Azure")
		}

	default:
		return errors.Errorf("storage type %s is not supported", storage.Type)
	}

	if err := xtrabackup.SetSourceNode(job, backupSource); err != nil {
		return errors.Wrap(err, "set backup source node")
	}

	if cr.Spec.Type == apiv1.BackupTypeIncremental {
		lsn, err := r.getPreviousBackupLSN(ctx, cr, cluster, backupSource, storage)
		if err != nil {
			return errors.Wrap(err, "get previous backup LSN")
		}
		if err := xtrabackup.SetIncrementalLsn(job, lsn); err != nil {
			return errors.Wrap(err, "set incremental LSN")
		}
	}

	if cluster.Spec.Backup.GetEncryptionEnabled(storage) {
		secret := &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{
			Namespace: cr.Namespace,
			Name:      naming.EncryptionKeyInternalSecretName(cluster.Name),
		}, secret); err != nil {
			return errors.Wrap(err, "get encryption key secret")
		}

		version, ok := secret.Data[naming.InternalEncryptionKeyVersionFileName]
		if !ok {
			return errors.Errorf("version not found in encryption key secret %s/%s", secret.Namespace, secret.Name)
		}
		if err := xtrabackup.SetEncryptionKeyFileVersion(job, string(version)); err != nil {
			return errors.Wrap(err, "set encryption key file version")
		}
	}

	if err := controllerutil.SetControllerReference(cr, job, r.Scheme); err != nil {
		return errors.Wrapf(err, "set controller reference to Job %s/%s", job.Namespace, job.Name)
	}

	if err := r.Client.Create(ctx, job); err != nil {
		return errors.Wrapf(err, "create job %s/%s", job.Namespace, job.Name)
	}

	return nil
}

func (r *PerconaServerMySQLBackupReconciler) getBackupSource(ctx context.Context, cr *apiv1.PerconaServerMySQLBackup, cluster *apiv1.PerconaServerMySQL) (string, error) {
	log := logf.FromContext(ctx)

	// Incremental backups must continue on the instance of their chain (LSNs are instance-local).
	if cr.Spec.Type == apiv1.BackupTypeIncremental {
		source, err := r.getIncrementalChainSource(ctx, cr, cluster)
		if err != nil {
			return "", errors.Wrap(err, "get incremental backup chain source")
		}
		if source != "" {
			return source, nil
		}
	}

	var sourcePod string
	switch {
	case cr.Spec.SourcePod != "":
		sourcePod = cr.Spec.SourcePod
	case cr.Spec.SourceRole != "":
		// An explicit role in the backup overrides the cluster-level source pod.
	case cluster.Spec.Backup.SourcePod != "":
		sourcePod = cluster.Spec.Backup.SourcePod
	}
	if sourcePod == "" && cluster.Spec.MySQL.Size == 1 {
		sourcePod = mysql.PodName(cluster, 0)
	}

	if sourcePod != "" {
		pod := &corev1.Pod{}
		err := r.Get(ctx, types.NamespacedName{Name: sourcePod, Namespace: cr.Namespace}, pod)
		if err != nil {
			return sourcePod, errors.Wrap(err, "get pod")
		}
		return fmt.Sprintf("%s.%s.%s", sourcePod, mysql.ServiceName(cluster), cluster.Namespace), nil
	}

	if cluster.AppliedIsAsync() && !cluster.OrchestratorEnabled() {
		return "", errors.New("Orchestrator is disabled. Please specify the backup source explicitly using either spec.backup.sourcePod in the cluster CR or spec.sourcePod in the PerconaServerMySQLBackup resource.")
	}

	operatorPass, err := k8s.UserPassword(ctx, r.Client, cluster, apiv1.UserOperator)
	if err != nil {
		return "", errors.Wrap(err, "get operator password")
	}

	top, err := getDBTopology(ctx, r.Client, r.ClientCmd, cluster, operatorPass)
	if err != nil {
		return "", errors.Wrap(err, "get topology")
	}

	role := cr.GetSourceRole(cluster)
	switch role {
	case apiv1.BackupSourceRolePrimary:
		if top.Primary == "" {
			return "", errors.New("primary not found")
		}
		return top.Primary, nil
	case apiv1.BackupSourceRoleReplica:
		if len(top.Replicas) < 1 {
			if top.Primary == "" {
				return "", errors.New("neither replicas nor primary found")
			}
			log.Info("no replicas found, using primary as the backup source", "primary", top.Primary)
			return top.Primary, nil
		}
		return top.Replicas[0], nil
	default:
		return "", errors.Errorf("unknown backup source role %q", role)
	}
}

func (r *PerconaServerMySQLBackupReconciler) renewDowntime(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLBackup,
	cluster *apiv1.PerconaServerMySQL,
	backupSource string,
) error {
	if !cluster.OrchestratorEnabled() {
		return nil
	}

	orcPod, err := orchestrator.GetReadyPod(ctx, r.Client, cluster)
	if err != nil {
		return errors.Wrap(err, "get ready orchestrator pod")
	}

	instance, err := orchestrator.GetInstance(ctx, r.ClientCmd, orcPod, backupSource, mysql.DefaultPort)
	if err != nil {
		return errors.Wrapf(err, "get instance for backup source %s", backupSource)
	}

	log := logf.FromContext(ctx)

	// Never downtime the primary: orchestrator skips recovery of downtimed
	// instances, so it would block failover while the backup is running.
	if instance.MasterKey.Hostname == "" {
		log.V(1).Info("Backup source is the primary, skipping downtime", "source", backupSource)
		return nil
	}

	renewalThreshold := 1 * time.Minute

	if instance.IsDowntimed {
		downtimeEnd, err := time.Parse(mysql.DatetimeFormat, instance.DowntimeEndTimestamp)
		if err != nil {
			return errors.Wrap(err, "parse downtime end timestamp")
		}

		if time.Until(downtimeEnd) >= renewalThreshold {
			return nil
		}
	}

	owner := controllerName
	reason := fmt.Sprintf("ps-backup-%s", cr.Name)

	duration := 600

	log.Info("Starting downtime for backup source", "source", backupSource, "owner", owner, "reason", reason, "durationSeconds", duration)
	err = orchestrator.BeginDowntime(
		ctx, r.ClientCmd, orcPod,
		backupSource, mysql.DefaultPort,
		owner, reason, duration)
	if err != nil {
		return errors.Wrapf(err, "begin downtime for %s", backupSource)
	}

	return nil
}

func (r *PerconaServerMySQLBackupReconciler) runPostFinishTasks(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLBackup,
	cluster *apiv1.PerconaServerMySQL,
	status *apiv1.PerconaServerMySQLBackupStatus,
) error {
	log := logf.FromContext(ctx)

	if status.State == apiv1.BackupSucceeded && status.Size == "" {
		if err := r.fetchAndSetBackupSize(ctx, cr, cluster, status); err != nil {
			if status.CompletedAt != nil && time.Since(status.CompletedAt.Time) < backupSizeRetryTimeout {
				return errors.Wrap(err, "fetch backup size")
			}
			log.Error(err, "Failed to get backup size after retries, giving up")
		}
	}

	if !cluster.OrchestratorEnabled() {
		return nil
	}

	pod, err := orchestrator.GetReadyPod(ctx, r.Client, cluster)
	if err != nil {
		return errors.Wrap(err, "get ready orchestrator pod")
	}

	log.Info("Ending downtime for backup source", "source", cr.Status.BackupSource)

	err = orchestrator.EndDowntime(ctx, r.ClientCmd, pod, cr.Status.BackupSource, mysql.DefaultPort)
	if err != nil {
		return errors.Wrapf(err, "end downtime for %s", cr.Status.BackupSource)
	}

	return nil
}

func (r *PerconaServerMySQLBackupReconciler) fetchAndSetBackupSize(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLBackup,
	cluster *apiv1.PerconaServerMySQL,
	status *apiv1.PerconaServerMySQLBackupStatus,
) error {
	if cluster.CompareVersion("1.3.0") < 0 {
		return nil
	}

	size, uncompressedSize, err := r.getBackupSize(ctx, cr, cluster)
	if err != nil {
		if errors.Is(err, ErrBackupSizeUnavailable) {
			return nil
		}
		return err
	}

	status.Size = size
	status.UncompressedSize = uncompressedSize
	return nil
}

func (r *PerconaServerMySQLBackupReconciler) getBackupSize(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLBackup,
	cluster *apiv1.PerconaServerMySQL,
) (string, string, error) {
	backupConf, err := xtrabackup.GetBackupConfig(ctx, r.Client, cr)
	if err != nil {
		return "", "", errors.Wrap(err, "get backup config")
	}

	pod, err := mysql.GetReadyPod(ctx, r.Client, cluster)
	if err != nil {
		return "", "", errors.Wrap(err, "get ready mysql pod")
	}
	src := mysql.PodFQDN(cluster, pod)
	sc, err := r.sidecarClient(ctx, cluster, src)
	if err != nil {
		return "", "", err
	}

	var info *xtrabackup.BackupInfo
	if cluster.CompareVersion("1.3.0") >= 0 {
		info, err = sc.GetBackupInfo(ctx, *backupConf)
	} else {
		info, err = sc.GetCheckpointInfo(ctx, *backupConf) //nolint:staticcheck
	}
	if err != nil {
		return "", "", errors.Wrap(err, "get backup info")
	}

	if info.BackupSize <= 0 {
		return "", "", ErrBackupSizeUnavailable
	}

	size := formatBytes(info.BackupSize)
	var uncompressedSize string
	if cr.Status.Compressed {
		if info.UncompressedBackupSize > 0 {
			uncompressedSize = formatBytes(info.UncompressedBackupSize)
		}
	} else {
		uncompressedSize = size
	}

	return size, uncompressedSize, nil
}

func (r *PerconaServerMySQLBackupReconciler) checkFinalizers(ctx context.Context, cr *apiv1.PerconaServerMySQLBackup) error {
	if cr.DeletionTimestamp == nil || cr.Status.State == apiv1.BackupRunning || cr.Status.State == apiv1.BackupSuspended || len(cr.Finalizers) == 0 {
		return nil
	}
	log := logf.FromContext(ctx).WithName("checkFinalizers")

	finalizers := sets.NewString()

	for _, finalizer := range cr.GetFinalizers() {
		var err error
		switch finalizer {
		case naming.FinalizerDeleteBackup:
			var ok bool
			ok, err = r.deleteBackup(ctx, cr)
			if !ok {
				finalizers.Insert(finalizer)
			}
		default:
			finalizers.Insert(finalizer)
		}
		if err != nil {
			log.Error(err, "failed to run finalizer "+finalizer)
			finalizers.Insert(finalizer)
		}
	}

	err := k8sretry.OnError(k8sretry.DefaultRetry, func(error) bool { return true }, func() error {
		c := new(apiv1.PerconaServerMySQLBackup)
		if err := r.Get(ctx, client.ObjectKeyFromObject(cr), c); err != nil {
			if k8serrors.IsNotFound(err) {
				return nil
			}
			return errors.Wrapf(err, "get %v", client.ObjectKeyFromObject(cr).String())
		}

		c.Finalizers = finalizers.List()
		if len(c.Finalizers) == 0 {
			c.Finalizers = nil
		}
		return r.Update(ctx, c)
	})
	if err != nil {
		return errors.Wrap(err, "failed to update finalizers for backup")
	}

	return nil
}

// canDeleteIncrementalBackup checks whether an incremental backup is safe to delete.
// Incremental backups form an ordered chain (each depends on its predecessor's LSN).
// Only the latest (most recent) backup in the chain can be deleted; removing one from the
// middle would leave a gap that makes all later incrementals in the chain unrestorable.
// Returns true immediately for non-incremental (full) backups.
func (r *PerconaServerMySQLBackupReconciler) canDeleteIncrementalBackup(
	ctx context.Context,
	backup *apiv1.PerconaServerMySQLBackup,
) (bool, error) {
	if backup.Status.Type != apiv1.BackupTypeIncremental {
		return true, nil
	}

	latestIncrementalBackup, err := k8sutil.GetLatestIncrementalBackupInChain(ctx, r.Client, backup)
	if err != nil {
		return false, errors.Wrap(err, "get latest incremental backup in chain")
	}
	return latestIncrementalBackup.GetName() == backup.GetName(), nil
}

// deleteDependentIncrementalBackups cascades deletion to all incremental backups that depend
// on this full backup as their base. Incremental backups are useless without their base full
// backup, so they must be cleaned up first.
// Returns (true, nil) when there are no remaining dependent backups (or when the backup
// itself is incremental, since incrementals don't have dependents).
// Returns (false, nil) when deletion has been initiated but dependents are still being removed.
func (r *PerconaServerMySQLBackupReconciler) deleteDependentIncrementalBackups(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLBackup,
) (bool, error) {
	if cr.GetType() == apiv1.BackupTypeIncremental {
		return true, nil
	}

	backups, err := k8sutil.ListDependentIncrementalBackups(ctx, r.Client, cr)
	if err != nil {
		return false, errors.Wrap(err, "list incremental backups in chain")
	}
	if len(backups) == 0 {
		return true, nil
	}

	latestBackup := backups[len(backups)-1]
	if !latestBackup.GetDeletionTimestamp().IsZero() { // already being deleted
		return false, nil
	}

	if err := r.Delete(ctx, latestBackup); err != nil {
		return false, errors.Wrap(err, "delete latest incremental backup")
	}
	return false, nil
}

func (r *PerconaServerMySQLBackupReconciler) deleteBackup(ctx context.Context, cr *apiv1.PerconaServerMySQLBackup) (bool, error) {
	if cr.Status.State != apiv1.BackupSucceeded {
		return true, nil
	}

	log := logf.FromContext(ctx)
	log.Info("Deleting backup")

	// Incremental backups form a chain rooted at a full backup. Deletion must respect chain ordering.
	// If this backup is incremental, only allow deletion if it is the latest (tail) of its chain.
	// Deleting from the middle would leave a gap, making subsequent incrementals in the chain unusable.
	// This check runs only if the deleted backup is an incremental backup.
	if can, err := r.canDeleteIncrementalBackup(ctx, cr); err != nil {
		return false, errors.Wrap(err, "failed to check if can delete incremental backup")
	} else if !can {
		log.Info("Cannot delete incremental backup which is in middle of the chain")
		return false, nil
	}

	// If this backup is a full backup, all dependent incremental backups in the chain must be
	// deleted first, since they reference this backup as their base and are useless without it.
	// This check runs only if the deleted backup is a full backup.
	if ok, err := r.deleteDependentIncrementalBackups(ctx, cr); err != nil {
		return false, errors.Wrap(err, "failed to delete dependent incremental backups")
	} else if !ok {
		log.Info("Awaiting deletion of dependent incremental backups")
		return false, nil
	}

	backupConf, err := xtrabackup.GetBackupConfig(ctx, r.Client, cr)
	if err != nil {
		return false, errors.Wrap(err, "failed to create sidecar backup config")
	}

	cluster := new(apiv1.PerconaServerMySQL)
	nn := types.NamespacedName{Name: cr.Spec.ClusterName, Namespace: cr.Namespace}
	err = r.Client.Get(ctx, nn, cluster)
	if client.IgnoreNotFound(err) != nil {
		return false, errors.Wrapf(err, "get cluster %s", nn)
	}
	if k8serrors.IsNotFound(err) {
		job := &batchv1.Job{}
		nn = types.NamespacedName{Name: xtrabackup.DeleteJobName(cr), Namespace: cr.Namespace}
		err = r.Client.Get(ctx, nn, job)
		if client.IgnoreNotFound(err) != nil {
			return false, errors.Wrapf(err, "get job %s", nn)
		}
		if k8serrors.IsNotFound(err) {
			initImage := ""
			if s := cr.Status.Storage; s.Type == apiv1.BackupStorageS3 && s.S3 != nil && s.S3.CABundle != nil {
				initImage, err = k8s.OperatorImage(ctx, r.Client)
				if err != nil {
					return false, errors.Wrap(err, "get operator image for backup deletion")
				}
			}
			job = xtrabackup.GetDeleteJob(cluster, cr, backupConf, initImage)
			if err := controllerutil.SetControllerReference(cr, job, r.Scheme); err != nil {
				return false, errors.Wrapf(err, "set controller reference to Job %s/%s", job.Namespace, job.Name)
			}

			if err := r.Client.Create(ctx, job); err != nil {
				return false, errors.Wrapf(err, "create job %s/%s", job.Namespace, job.Name)
			}
			return false, nil
		}

		complete := false
		for _, cond := range job.Status.Conditions {
			if cond.Status != corev1.ConditionTrue {
				continue
			}

			switch cond.Type {
			case batchv1.JobFailed:
				return false, errors.New("job failed")
			case batchv1.JobComplete:
				complete = true
			}
		}
		return complete, nil
	}

	pod, err := mysql.GetReadyPod(ctx, r.Client, cluster)
	if err != nil {
		return false, errors.Wrap(err, "get ready mysql pod")
	}
	src := mysql.PodFQDN(cluster, pod)
	sc, err := r.sidecarClient(ctx, cluster, src)
	if err != nil {
		return false, err
	}

	if err := sc.DeleteBackup(ctx, cr.Name, *backupConf); err != nil {
		return false, errors.Wrap(err, "delete backup")
	}
	return true, nil
}

func (r *PerconaServerMySQLBackupReconciler) sidecarClient(ctx context.Context, cluster *apiv1.PerconaServerMySQL, srcNode string) (xtrabackup.SidecarClient, error) {
	pass, err := k8s.UserPassword(ctx, r.Client, cluster, apiv1.UserXtraBackup)
	if err != nil {
		return nil, errors.Wrap(err, "get xtrabackup password")
	}
	return r.NewSidecarClient(srcNode, strings.TrimSpace(pass)), nil
}

func getBackupSourcePod(ctx context.Context, cl client.Client, namespace, src string) (*corev1.Pod, error) {
	s := strings.Split(src, ".")
	if len(s) < 1 {
		return nil, errors.Errorf("unexpected backup source '%s'", src)
	}
	podName := s[0]

	pod := &corev1.Pod{
		Name:      podName,
		Namespace: namespace,
	}
	err := cl.Get(ctx, client.ObjectKeyFromObject(pod), pod)
	if err != nil {
		return pod, errors.Wrap(err, "get pod")
	}

	return pod, nil
}

func (r *PerconaServerMySQLBackupReconciler) getPreviousBackupLSN(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLBackup,
	cluster *apiv1.PerconaServerMySQL,
	backupSource string,
	storage *apiv1.BackupStorageSpec,
) (string, error) {
	prevBackup, err := r.getPreviousBackupInChain(ctx, cr, storage)
	if err != nil {
		return "", err
	}

	req, err := xtrabackup.GetBackupConfig(ctx, r.Client, prevBackup)
	if err != nil {
		return "", errors.Wrap(err, "failed to create sidecar backup config")
	}

	sc, err := r.sidecarClient(ctx, cluster, backupSource)
	if err != nil {
		return "", err
	}

	var info *xtrabackup.BackupInfo
	if cluster.CompareVersion("1.3.0") >= 0 {
		info, err = sc.GetBackupInfo(ctx, *req)
	} else {
		info, err = sc.GetCheckpointInfo(ctx, *req) //nolint:staticcheck
	}
	if err != nil {
		return "", errors.Wrap(err, "failed to get backup info")
	}

	if info.ToLSN == "" {
		return "", errors.New("to_lsn is empty")
	}

	return info.ToLSN, nil
}

// getPreviousBackupInChain returns the backup an incremental backup continues from:
// the latest succeeded incremental backup in the chain, or the chain's base (full) backup.
func (r *PerconaServerMySQLBackupReconciler) getPreviousBackupInChain(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLBackup,
	storage *apiv1.BackupStorageSpec,
) (*apiv1.PerconaServerMySQLBackup, error) {
	// Start by using the base as the previous backup.
	prevBackup, err := r.getIncrementalBaseBackup(ctx, cr, storage)
	if err != nil {
		return nil, errors.Wrap(err, "get incremental base backup")
	}

	// If an incremental backup exists in the same chain, use the latest as the previous backup.
	lastIncremental, err := k8sutil.GetLatestIncrementalBackupInChain(ctx, r.Client, prevBackup)
	if err != nil && !errors.Is(err, k8sutil.ErrNoIncrBackupFound) {
		return nil, errors.Wrap(err, "get latest incremental backup in chain")
	} else if err == nil {
		prevBackup = lastIncremental
	}

	return prevBackup, nil
}

// getIncrementalChainSource returns the instance an incremental backup must be taken from.
// InnoDB LSNs are instance-local, so an incremental backup is only valid if it is taken
// from the same instance as the previous backup in its chain. The chain's source therefore
// takes precedence over sourceRole and the cluster-level sourcePod. An explicit sourcePod
// in the backup that points to a different instance is rejected.
// An empty result means the chain's source is unknown and the regular selection applies.
func (r *PerconaServerMySQLBackupReconciler) getIncrementalChainSource(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLBackup,
	cluster *apiv1.PerconaServerMySQL,
) (string, error) {
	storage := cluster.Spec.Backup.Storages[cr.Spec.StorageName]
	prevBackup, err := r.getPreviousBackupInChain(ctx, cr, storage)
	if err != nil {
		return "", err
	}

	source := prevBackup.Status.BackupSource
	if source == "" {
		return "", nil
	}
	sourcePod, err := r.resolveBackupSourcePod(ctx, cluster, source)
	if err != nil {
		return "", errors.Wrapf(err, "resolve source %s of the previous backup %s in the incremental backup chain", source, prevBackup.Name)
	}
	if cluster.AppliedIsGR() {
		// The recorded source may be an advertised address: use the pod's internal address,
		// as the regular source selection does for an explicit sourcePod.
		source = sourcePod + "." + mysql.ServiceFQDN(cluster)
	}

	if cr.Spec.SourcePod != "" && cr.Spec.SourcePod != sourcePod {
		return "", errors.Errorf(
			"incremental backup must be taken from %s, the source of the previous backup %s in its chain; "+
				"take a new full backup to change the backup source", sourcePod, prevBackup.Name)
	}

	if _, err := getBackupSourcePod(ctx, r.Client, cr.Namespace, source); err != nil {
		return "", errors.Wrapf(err, "get source pod %s of the incremental backup chain", sourcePod)
	}

	logf.FromContext(ctx).V(1).Info("Incremental backup uses the source of its chain, sourceRole is not applied",
		"source", source, "previousBackup", prevBackup.Name)

	return source, nil
}

// resolveBackupSourcePod returns the name of the pod a recorded backup source belongs to.
// With Group Replication the source may be the address a pod advertises (e.g. a LoadBalancer
// IP such as 34.14.1.2) instead of its internal FQDN, so it is resolved through the
// advertised addresses ConfigMap. Otherwise the source is "<pod>.<service>.<namespace>".
func (r *PerconaServerMySQLBackupReconciler) resolveBackupSourcePod(
	ctx context.Context,
	cluster *apiv1.PerconaServerMySQL,
	source string,
) (string, error) {
	if !cluster.AppliedIsGR() {
		sourcePod, _, _ := strings.Cut(source, ".")
		return sourcePod, nil
	}

	advertised := &corev1.ConfigMap{}
	nn := types.NamespacedName{Namespace: cluster.Namespace, Name: mysql.AdvertisedAddressesConfigMapName(cluster)}
	if err := r.Get(ctx, nn, advertised); client.IgnoreNotFound(err) != nil {
		return "", errors.Wrapf(err, "get advertised addresses config map %s", nn)
	}

	sourcePod, ok := mysql.PodNameFromMemberAddress(cluster, source, advertised.Data)
	if !ok {
		return "", errors.Errorf("%s is neither a pod address nor an address advertised by a pod; "+
			"take a new full backup to start a new incremental backup chain", source)
	}
	return sourcePod, nil
}

func (r *PerconaServerMySQLBackupReconciler) getIncrementalBaseBackup(ctx context.Context, cr *apiv1.PerconaServerMySQLBackup, storage *apiv1.BackupStorageSpec) (*apiv1.PerconaServerMySQLBackup, error) {
	if cr.Spec.IncrementalBaseBackupName != nil && *cr.Spec.IncrementalBaseBackupName != "" {
		backup := &apiv1.PerconaServerMySQLBackup{}
		nn := types.NamespacedName{Name: *cr.Spec.IncrementalBaseBackupName, Namespace: cr.Namespace}
		if err := r.Get(ctx, nn, backup); err != nil {
			return nil, errors.Wrapf(err, "get backup %s", nn)
		}
		if backup.GetType() != apiv1.BackupTypeFull {
			return nil, errors.New("specified base backup is not a full backup")
		}
		return backup, nil
	}
	lastFullBackup, err := k8sutil.GetLastFullBackup(ctx, r.Client, cr.Spec.ClusterName, cr.GetNamespace(), storage)
	if err != nil {
		return nil, errors.Wrap(err, "get last full backup")
	}
	return lastFullBackup, nil
}

func (r *PerconaServerMySQLBackupReconciler) setIncrementalBaseAnnotations(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQLBackup,
	storage *apiv1.BackupStorageSpec,
) error {
	if cr.Spec.Type != apiv1.BackupTypeIncremental {
		return nil
	}

	annots := cr.GetAnnotations()
	if annots == nil {
		annots = make(map[string]string)
	}

	if _, ok := annots[string(naming.AnnotationBaseBackupName)]; ok {
		return nil
	}

	baseBackup, err := r.getIncrementalBaseBackup(ctx, cr, storage)
	if err != nil {
		return errors.Wrap(err, "get incremental base backup")
	}
	if baseBackup.Status.State != apiv1.BackupSucceeded {
		return errors.New("base backup is not succeeded")
	}
	if !storage.Equals(baseBackup.Status.Storage) {
		return errors.New("base backup has different storage than the incremental backup")
	}

	if err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		backup := &apiv1.PerconaServerMySQLBackup{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(cr), backup); err != nil {
			return errors.Wrap(err, "get backup")
		}
		annots := backup.GetAnnotations()
		if annots == nil {
			annots = make(map[string]string)
		}
		annots[string(naming.AnnotationBaseBackupName)] = baseBackup.Status.Destination.BackupName()
		backup.SetAnnotations(annots)
		if err := r.Update(ctx, backup); err != nil {
			return errors.Wrap(err, "update backup")
		}

		*cr = *backup.DeepCopy()
		return nil
	}); err != nil {
		return errors.Wrap(err, "update backup")
	}
	return nil
}

func (r *PerconaServerMySQLBackupReconciler) tryAcquireLease(
	ctx context.Context,
	backup *apiv1.PerconaServerMySQLBackup,
	status *apiv1.PerconaServerMySQLBackupStatus,
) (bool, error) {
	log := logf.FromContext(ctx)
	leaseName := naming.BackupLeaseName(backup.Spec.ClusterName)
	leaseHolderID := naming.LeaseHolderName(backup.Name, string(backup.GetUID()))

	checkStale := func(ctx context.Context, lease *coordv1.Lease) (bool, error) {
		if lease.Spec.HolderIdentity == nil {
			return true, nil
		}
		backupName, backupUID := naming.ParseLeaseHolder(*lease.Spec.HolderIdentity)
		if backupName == "" || backupUID == "" {
			log.Info("Backup lease holder is malformed, acquiring lease anyway")
			return true, nil
		}

		holderBackup := &apiv1.PerconaServerMySQLBackup{}
		if err := r.Get(ctx, client.ObjectKey{Name: backupName, Namespace: backup.GetNamespace()}, holderBackup); k8serrors.IsNotFound(err) {
			return true, nil
		} else if err != nil {
			return false, errors.Wrap(err, "failed to get backup")
		} else if holderBackup.GetUID() != backupUID {
			// We found a backup with the same name, but different UID.
			// So this isn't the same backup that was holding the lease.
			return true, nil
		}

		// We found the backup that holds the lease. Check if it has completed fully before we acquire the lease.
		return holderBackup.Status.State.IsTerminal(), nil
	}

	acquired := true
	if err := k8s.AcquireLease(ctx, r.Client, leaseName, leaseHolderID, backup.GetNamespace(), checkStale); err != nil {
		if errors.Is(err, k8s.ErrLeaseAlreadyHeld) || k8serrors.IsAlreadyExists(err) || k8serrors.IsConflict(err) {
			acquired = false
		} else {
			return false, errors.Wrap(err, "failed to acquire lease")
		}
	}

	cond := metav1.Condition{
		Type:               apiv1.ConditionBackupLeaseAcquired,
		Status:             metav1.ConditionTrue,
		Reason:             "LeaseAcquired",
		ObservedGeneration: backup.GetGeneration(),
		Message:            fmt.Sprintf("Lease '%s' acquired", leaseName),
	}
	if !acquired {
		cond.Status = metav1.ConditionFalse
		cond.Reason = "LeaseAlreadyHeld"
		cond.Message = fmt.Sprintf("Lease '%s' already held", leaseName)
	}
	meta.SetStatusCondition(&status.Conditions, cond)

	// Log the first time we acquire the lease
	currentCond := meta.FindStatusCondition(backup.Status.Conditions, apiv1.ConditionBackupLeaseAcquired)
	if acquired && (currentCond == nil || currentCond.Status == metav1.ConditionFalse) {
		log.Info("Backup lease acquired", "leaseName", leaseName)
	}
	return acquired, nil
}

func (r *PerconaServerMySQLBackupReconciler) releaseLeaseIfAcquired(
	ctx context.Context,
	backup *apiv1.PerconaServerMySQLBackup,
	status *apiv1.PerconaServerMySQLBackupStatus,
) error {
	log := logf.FromContext(ctx)
	if !meta.IsStatusConditionPresentAndEqual(status.Conditions, apiv1.ConditionBackupLeaseAcquired, metav1.ConditionTrue) {
		return nil
	}

	leaseName := naming.BackupLeaseName(backup.Spec.ClusterName)
	if err := k8s.ReleaseLease(ctx, r.Client, leaseName, naming.LeaseHolderName(backup.GetName(), string(backup.GetUID())), backup.GetNamespace()); err != nil && !errors.Is(err, k8s.ErrLeaseAlreadyHeld) {
		return errors.Wrap(err, "failed to release lease")
	}
	meta.RemoveStatusCondition(&status.Conditions, apiv1.ConditionBackupLeaseAcquired)
	log.Info("Backup lease released", "leaseName", leaseName)
	return nil
}

func (r *PerconaServerMySQLBackupReconciler) getActiveRestore(ctx context.Context, cr *apiv1.PerconaServerMySQLBackup) (string, error) {
	lease, err := k8s.GetLease(ctx, r.Client, naming.RestoreLeaseName(cr.Spec.ClusterName), cr.Namespace)
	if client.IgnoreNotFound(err) != nil {
		return "", errors.Wrap(err, "get restore lease")
	}
	if err != nil {
		return "", nil
	}

	restoreName := ""
	if lease.Spec.HolderIdentity != nil {
		restoreName, _ = naming.ParseLeaseHolder(*lease.Spec.HolderIdentity)
	}
	isRestoreActive, err := k8sutil.IsRestoreActive(ctx, r.Client, restoreName, lease.Namespace)
	if err != nil {
		return "", errors.Wrapf(err, "get lease holder %s", restoreName)
	}

	if isRestoreActive {
		return restoreName, nil
	}
	return "", nil
}

func formatBytes(bytes int64) string {
	return strings.ReplaceAll(humanize.IBytes(uint64(bytes)), " ", "")
}
