package k8s

import (
	"context"
	"os"
	"sort"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func GetLastFullBackup(
	ctx context.Context,
	cl client.Client,
	clusterName,
	namespace string,
	storage *apiv1.BackupStorageSpec,
) (*apiv1.PerconaServerMySQLBackup, error) {
	backupList := &apiv1.PerconaServerMySQLBackupList{}
	if err := cl.List(ctx, backupList, client.MatchingFields{
		"spec.clusterName": clusterName,
	}, client.InNamespace(namespace)); err != nil {
		return nil, errors.Wrap(err, "list backups")
	}

	var lastFullBackup *apiv1.PerconaServerMySQLBackup
	for i, backup := range backupList.Items {
		backupType := backup.Spec.Type
		if backupType == "" {
			backupType = apiv1.BackupTypeFull
		}
		if backupType != apiv1.BackupTypeFull {
			continue
		}

		if backup.Status.State != apiv1.BackupSucceeded {
			continue
		}

		if storage != nil && !storage.Equals(backup.Status.Storage) {
			continue
		}

		if backup.Status.CompletedAt == nil {
			return nil, errors.Errorf("backup '%s' is succeeded but completedAt is not set", backup.GetName())
		}

		if lastFullBackup == nil {
			lastFullBackup = &backupList.Items[i]
			continue
		}

		if backup.Status.CompletedAt.After(lastFullBackup.Status.CompletedAt.Time) {
			lastFullBackup = &backupList.Items[i]
		}
	}

	if lastFullBackup == nil {
		return nil, errors.New("no full backup found in storage")
	}
	return lastFullBackup, nil
}

func GetRunningBackup(
	ctx context.Context,
	cl client.Client,
	clusterName,
	namespace string,
) (*apiv1.PerconaServerMySQLBackup, error) {
	backupList := &apiv1.PerconaServerMySQLBackupList{}
	if err := cl.List(ctx, backupList, client.MatchingFields{
		"spec.clusterName": clusterName,
	}, client.InNamespace(namespace)); err != nil {
		return nil, errors.Wrap(err, "list backups")
	}

	for _, backup := range backupList.Items {
		switch backup.Status.State {
		case apiv1.BackupStarting, apiv1.BackupRunning, apiv1.BackupSuspended:
			return &backup, nil
		}
	}

	return nil, nil
}

func IsRestoreActive(ctx context.Context, cl client.Reader, restoreName, namespace string) (bool, error) {
	if restoreName == "" {
		return false, nil
	}

	restore := new(apiv1.PerconaServerMySQLRestore)
	if err := cl.Get(ctx, types.NamespacedName{Name: restoreName, Namespace: namespace}, restore); err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	switch restore.Status.State {
	case apiv1.RestoreSucceeded, apiv1.RestoreFailed, apiv1.RestoreError:
		return false, nil
	}

	return true, nil
}

var ErrNoIncrBackupFound = errors.New("no incremental backup found in chain")

// GetLatestIncrementalBackupInChain returns the most recently completed incremental backup
// that shares the same base (full) backup as the given backup. The "chain" is identified by
// the AnnotationBaseBackupName annotation: all incremental backups pointing to the same base
// belong to the same chain. If the input is a full backup, its destination name is used as
// the chain identifier; if incremental, the base annotation value is used instead.
func GetLatestIncrementalBackupInChain(
	ctx context.Context,
	cl client.Client,
	backup *apiv1.PerconaServerMySQLBackup,
) (*apiv1.PerconaServerMySQLBackup, error) {
	backupList := &apiv1.PerconaServerMySQLBackupList{}
	if err := cl.List(ctx, backupList, client.MatchingFields{
		"spec.clusterName": backup.Spec.ClusterName,
	}, client.InNamespace(backup.GetNamespace())); err != nil {
		return nil, errors.Wrap(err, "list backups")
	}

	var latest *apiv1.PerconaServerMySQLBackup
	targetDest := backup.Status.Destination.BackupName()
	if backup.Spec.Type == apiv1.BackupTypeIncremental {
		val, ok := backup.GetAnnotations()[string(naming.AnnotationBaseBackupName)]
		if !ok {
			return nil, errors.New("base backup name not known in annotations")
		}
		targetDest = val
	}

	for i, b := range backupList.Items {
		if b.Spec.Type != apiv1.BackupTypeIncremental {
			continue
		}
		if b.Status.State != apiv1.BackupSucceeded {
			continue
		}
		if dest, ok := b.GetAnnotations()[string(naming.AnnotationBaseBackupName)]; !ok {
			return nil, errors.New("base backup name not known in annotations")
		} else if dest != targetDest {
			continue
		}
		if b.Status.CompletedAt.IsZero() {
			return nil, errors.Errorf("backup '%s' is succeeded but completedAt is not set", backup.GetName())
		}
		if latest == nil {
			latest = &backupList.Items[i]
			continue
		}
		if b.Status.CompletedAt.After(latest.Status.CompletedAt.Time) {
			latest = &backupList.Items[i]
		}
	}
	if latest == nil {
		return nil, ErrNoIncrBackupFound
	}
	return latest, nil
}

// ListDependentIncrementalBackups returns all incremental backups that belong to the same chain
// as the given backup, i.e. all incrementals whose AnnotationBaseBackupName matches this backup's
// base. For a full backup this lists all incrementals that depend on it; for an incremental
// backup this lists all siblings in the same chain.
// Backups are sorted by CompletedAt (oldest to newest).
func ListDependentIncrementalBackups(
	ctx context.Context,
	cl client.Client,
	backup *apiv1.PerconaServerMySQLBackup,
) ([]*apiv1.PerconaServerMySQLBackup, error) {
	backupList := &apiv1.PerconaServerMySQLBackupList{}
	if err := cl.List(ctx, backupList, client.MatchingFields{
		"spec.clusterName": backup.Spec.ClusterName,
	}, client.InNamespace(backup.GetNamespace())); err != nil {
		return nil, errors.Wrap(err, "list backups")
	}
	target := backup.Status.Destination.BackupName()
	if backup.Spec.Type == apiv1.BackupTypeIncremental {
		val, ok := backup.GetAnnotations()[string(naming.AnnotationBaseBackupName)]
		if !ok {
			return nil, errors.New("base backup name not known in annotations")
		}
		target = val
	}

	var result []*apiv1.PerconaServerMySQLBackup
	for i, b := range backupList.Items {
		if b.Spec.Type != apiv1.BackupTypeIncremental {
			continue
		}
		dest, ok := b.GetAnnotations()[string(naming.AnnotationBaseBackupName)]
		if !ok {
			continue
		}
		if dest != target {
			continue
		}
		result = append(result, &backupList.Items[i])
	}

	// Sort by CompletedAt (oldest to newest), falling back to CreationTimestamp if CompletedAt is not set
	sort.SliceStable(result, func(i, j int) bool {
		ti := result[i].Status.CompletedAt
		if ti == nil {
			ti = &result[i].CreationTimestamp
		}
		tj := result[j].Status.CompletedAt
		if tj == nil {
			tj = &result[j].CreationTimestamp
		}
		return ti.Before(tj)
	})
	return result, nil
}

func GetOperatorPod(ctx context.Context, cl client.Reader) (*corev1.Pod, error) {
	namespace := os.Getenv("POD_NAMESPACE")
	podName := os.Getenv("POD_NAME")
	if namespace == "" || podName == "" {
		return nil, errors.New("POD_NAMESPACE or POD_NAME is not set")
	}

	pod := &corev1.Pod{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: namespace, Name: podName}, pod); err != nil {
		return nil, errors.Wrap(err, "get operator pod")
	}
	return pod, nil
}

func ListBackups(
	ctx context.Context,
	cl client.Reader,
	cluster *apiv1.PerconaServerMySQL,
	filters ...func(backup *apiv1.PerconaServerMySQLBackup) bool,
) ([]*apiv1.PerconaServerMySQLBackup, error) {
	backupList := &apiv1.PerconaServerMySQLBackupList{}
	if err := cl.List(ctx, backupList, client.MatchingFields{
		"spec.clusterName": cluster.Name,
	}, client.InNamespace(cluster.Namespace)); err != nil {
		return nil, errors.Wrap(err, "failed to List backups")
	}
	var result []*apiv1.PerconaServerMySQLBackup
outer:
	for i := range backupList.Items {
		bkp := &backupList.Items[i]
		for _, f := range filters {
			if !f(bkp) {
				continue outer
			}
		}
		result = append(result, bkp)
	}
	return result, nil
}
