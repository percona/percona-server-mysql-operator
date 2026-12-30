package psbackup

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	restclient "k8s.io/client-go/rest"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
	"github.com/percona/percona-server-mysql-operator/pkg/secret"
	"github.com/percona/percona-server-mysql-operator/pkg/xtrabackup"
	"github.com/percona/percona-server-mysql-operator/pkg/xtrabackup/storage"
	fakestorage "github.com/percona/percona-server-mysql-operator/pkg/xtrabackup/storage/fake"
)

func TestBackupStatusErrStateDesc(t *testing.T) {
	namespace := "some-namespace"

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	cr, err := readDefaultCRBackup("some-name", namespace)
	require.NoError(t, err)
	cluster, err := readDefaultCR("ps-cluster1", namespace)
	require.NoError(t, err)
	cluster.Status.State = apiv1.StateReady

	fakeValidateStorageClient := func(ctx context.Context, opts storage.Options) (storage.Storage, error) {
		return nil, errors.New("fake error")
	}

	tests := []struct {
		name      string
		cluster   *apiv1.PerconaServerMySQL
		cr        *apiv1.PerconaServerMySQLBackup
		obj       []client.Object
		state     apiv1.BackupState
		stateDesc string
	}{
		{
			name:      "without cluster",
			cr:        cr,
			state:     apiv1.BackupError,
			stateDesc: fmt.Sprintf("PerconaServerMySQL %s in namespace %s is not found", cr.Spec.ClusterName, namespace),
		},
		{
			name: "without enabled backup section",
			cr:   cr,
			cluster: updateResource(
				cluster.DeepCopy(),
				func(cr *apiv1.PerconaServerMySQL) {
					cr.Namespace = namespace

					cr.Spec.Backup = &apiv1.BackupSpec{
						Image:    "some-image",
						Enabled:  false,
						Storages: make(map[string]*apiv1.BackupStorageSpec),
					}
				},
			),
			state:     apiv1.BackupError,
			stateDesc: "spec.backup not found in PerconaServerMySQL CustomResource or backups are disabled",
		},
		{
			name: "backup waits while cluster is not ready",
			cr:   cr,
			cluster: updateResource(
				cluster.DeepCopy(),
				func(cr *apiv1.PerconaServerMySQL) {
					cr.Namespace = namespace
					cr.Status.State = apiv1.StateError
					cr.Status.MySQL.State = apiv1.StateReady
				},
			),
			state: apiv1.BackupNew,
		},
		{
			name: "backup starting deadline expires while cluster is initializing",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
				cr.Spec.StartingDeadlineSeconds = new(int64(30))
			}),
			cluster: updateResource(
				cluster.DeepCopy(),
				func(cr *apiv1.PerconaServerMySQL) {
					cr.Namespace = namespace
					cr.Status.State = apiv1.StateInitializing
					cr.Status.MySQL.State = apiv1.StateReady
				},
			),
			state:     apiv1.BackupError,
			stateDesc: "backup did not start before startingDeadlineSeconds expired",
		},
		{
			name: "without storage",
			cr:   cr,
			cluster: updateResource(
				cluster.DeepCopy(),
				func(cr *apiv1.PerconaServerMySQL) {
					cr.Namespace = namespace
					cr.Status.State = apiv1.StateReady
					cr.Spec.Backup = &apiv1.BackupSpec{
						Image:    "some-image",
						Enabled:  true,
						Storages: make(map[string]*apiv1.BackupStorageSpec),
					}
				},
			),
			state:     apiv1.BackupError,
			stateDesc: fmt.Sprintf("%s not found in spec.backup.storages in PerconaServerMySQL CustomResource", cr.Spec.StorageName),
		},
		{
			name: "without secret",
			cr:   cr,
			cluster: updateResource(
				cluster.DeepCopy(),
				func(cluster *apiv1.PerconaServerMySQL) {
					cluster.Namespace = namespace
					cluster.Spec.Backup = &apiv1.BackupSpec{
						Image:   "some-image",
						Enabled: true,
						Storages: map[string]*apiv1.BackupStorageSpec{
							cr.Spec.StorageName: {},
						},
					}
					cluster.Status = apiv1.PerconaServerMySQLStatus{
						State: apiv1.StateReady,
						MySQL: apiv1.StatefulAppStatus{
							State: apiv1.StateReady,
						},
					}
				},
			),
			state:     apiv1.BackupError,
			stateDesc: fmt.Sprintf("failed to get the source host for backup: get operator password: get secret/internal-%s: secrets \"internal-%s\" not found", cluster.Name, cluster.Name),
		},
		{
			name: "incremental backup with non-succeeded base",
			cr: updateResource(cr.DeepCopy(),
				func(cr *apiv1.PerconaServerMySQLBackup) {
					baseName := "base-backup"
					cr.Spec.Type = apiv1.BackupTypeIncremental
					cr.Spec.IncrementalBaseBackupName = &baseName
				}),
			cluster: updateResource(
				cluster.DeepCopy(),
				func(cluster *apiv1.PerconaServerMySQL) {
					cluster.Namespace = namespace
					cluster.Spec.Backup = &apiv1.BackupSpec{
						Image:   "some-image",
						Enabled: true,
						Storages: map[string]*apiv1.BackupStorageSpec{
							cr.Spec.StorageName: {},
						},
					}
				},
			),
			obj: []client.Object{
				&apiv1.PerconaServerMySQLBackup{
					Name:      "base-backup",
					Namespace: namespace,
					Status: apiv1.PerconaServerMySQLBackupStatus{
						State: apiv1.BackupFailed,
					},
				},
			},
			state:     apiv1.BackupError,
			stateDesc: "failed to set incremental base annotations: base backup is not succeeded",
		},
		{
			name: "incremental backup with incremental base",
			cr: updateResource(cr.DeepCopy(),
				func(cr *apiv1.PerconaServerMySQLBackup) {
					baseName := "base-backup"
					cr.Spec.Type = apiv1.BackupTypeIncremental
					cr.Spec.IncrementalBaseBackupName = &baseName
				}),
			cluster: updateResource(
				cluster.DeepCopy(),
				func(cluster *apiv1.PerconaServerMySQL) {
					cluster.Namespace = namespace
					cluster.Spec.Backup = &apiv1.BackupSpec{
						Image:   "some-image",
						Enabled: true,
						Storages: map[string]*apiv1.BackupStorageSpec{
							cr.Spec.StorageName: {},
						},
					}
				},
			),
			obj: []client.Object{
				&apiv1.PerconaServerMySQLBackup{
					Name:      "base-backup",
					Namespace: namespace,
					Status: apiv1.PerconaServerMySQLBackupStatus{
						Type:  apiv1.BackupTypeIncremental,
						State: apiv1.BackupSucceeded,
					},
				},
			},
			state:     apiv1.BackupError,
			stateDesc: "failed to set incremental base annotations: get incremental base backup: specified base backup is not a full backup",
		},
		{
			name: "failed validation",
			cr: updateResource(cr.DeepCopy(),
				func(cr *apiv1.PerconaServerMySQLBackup) {
					cr.Status.Storage = &apiv1.BackupStorageSpec{
						GCS: &apiv1.BackupStorageGCSSpec{
							Bucket:            "some-bucket",
							CredentialsSecret: "some-secret",
						},
					}
				}),
			cluster: updateResource(
				cluster.DeepCopy(),
				func(cluster *apiv1.PerconaServerMySQL) {
					cluster.Namespace = namespace
					cluster.Spec.Backup = &apiv1.BackupSpec{
						Image:     "some-image",
						Enabled:   true,
						SourcePod: "ps-cluster1-mysql-0",
						Storages: map[string]*apiv1.BackupStorageSpec{
							cr.Spec.StorageName: {
								Type: apiv1.BackupStorageGCS,
								GCS: &apiv1.BackupStorageGCSSpec{
									CredentialsSecret: "gcs-secret",
									Bucket:            "bucket",
								},
							},
						},
					}
					cluster.Status.MySQL.State = apiv1.StateReady
				},
			),
			obj: []client.Object{
				&corev1.Pod{
					Name:      "ps-cluster1-mysql-0",
					Namespace: cluster.Namespace,
				},
				&corev1.Secret{
					Name:      cluster.InternalSecretName(),
					Namespace: cluster.Namespace,
					Data: map[string][]byte{
						string(apiv1.UserOperator): []byte("operator-pass"),
					},
				},
				&corev1.Secret{
					Name:      "gcs-secret",
					Namespace: cluster.Namespace,
					Data: map[string][]byte{
						"ACCESS_KEY_ID":     []byte("somekey"),
						"SECRET_ACCESS_KEY": []byte("somekey"),
					},
				},
			},
			state:     apiv1.BackupError,
			stateDesc: "failed to validate storage: new client: fake error",
		},
		{
			name: "active restore lease blocks backup",
			cr:   cr,
			cluster: updateResource(
				cluster.DeepCopy(),
				func(cluster *apiv1.PerconaServerMySQL) {
					cluster.Namespace = namespace
					cluster.Status.State = apiv1.StateReady
					cluster.Status.MySQL.State = apiv1.StateReady
					cluster.Spec.Backup = &apiv1.BackupSpec{
						Image:   "some-image",
						Enabled: true,
						Storages: map[string]*apiv1.BackupStorageSpec{
							cr.Spec.StorageName: {},
						},
					}
				},
			),
			obj: []client.Object{
				&apiv1.PerconaServerMySQLRestore{
					Name:      "restore1",
					Namespace: namespace,
					UID:       types.UID("restore1-uid"),
					Status: apiv1.PerconaServerMySQLRestoreStatus{
						State: apiv1.RestoreRunning,
					},
				},
				&coordv1.Lease{
					Name:      naming.RestoreLeaseName(cr.Spec.ClusterName),
					Namespace: namespace,
					Spec: coordv1.LeaseSpec{
						HolderIdentity:       new("restore1|restore1-uid"),
						LeaseDurationSeconds: new(int32(30)),
						RenewTime:            &metav1.MicroTime{Time: time.Now()},
					},
				},
			},
			state:     apiv1.BackupError,
			stateDesc: "backup cannot run while restore restore1 is in progress",
		},
		{
			name: "finished restore lease does not block backup",
			cr:   cr,
			cluster: updateResource(
				cluster.DeepCopy(),
				func(cluster *apiv1.PerconaServerMySQL) {
					cluster.Namespace = namespace
					cluster.Status.State = apiv1.StateReady
					cluster.Status.MySQL.State = apiv1.StateReady
					cluster.Spec.Backup = &apiv1.BackupSpec{
						Image:   "some-image",
						Enabled: true,
						Storages: map[string]*apiv1.BackupStorageSpec{
							cr.Spec.StorageName: {},
						},
					}
				},
			),
			obj: []client.Object{
				&apiv1.PerconaServerMySQLRestore{
					Name:      "restore1",
					Namespace: namespace,
					UID:       types.UID("restore1-uid"),
					Status: apiv1.PerconaServerMySQLRestoreStatus{
						State: apiv1.RestoreSucceeded,
					},
				},
				&coordv1.Lease{
					Name:      naming.RestoreLeaseName(cr.Spec.ClusterName),
					Namespace: namespace,
					Spec: coordv1.LeaseSpec{
						HolderIdentity: new("restore1|restore1-uid"),
					},
				},
			},
			state:     apiv1.BackupError,
			stateDesc: fmt.Sprintf("failed to get the source host for backup: get operator password: get secret/internal-%s: secrets \"internal-%s\" not found", cluster.Name, cluster.Name),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cb := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.cr).WithStatusSubresource(tt.cr).WithObjects(tt.obj...)
			if tt.cluster != nil {
				cb.WithObjects(tt.cluster).WithStatusSubresource(tt.cluster)
			}

			r := PerconaServerMySQLBackupReconciler{
				Client:           cb.Build(),
				Scheme:           scheme,
				ServerVersion:    &platform.ServerVersion{Platform: platform.Kubernetes},
				NewStorageClient: fakeValidateStorageClient,
			}
			_, err := r.Reconcile(t.Context(), controllerruntime.Request{
				NamespacedName: client.ObjectKeyFromObject(tt.cr),
			})
			if err != nil {
				t.Fatal(err, "failed to reconcile")
			}
			cr := &apiv1.PerconaServerMySQLBackup{}
			err = r.Get(t.Context(), client.ObjectKeyFromObject(tt.cr), cr)
			assert.NoError(t, err)
			assert.Equal(t, tt.stateDesc, cr.Status.StateDesc)
			assert.Equal(t, tt.state, cr.Status.State)

			// Reconcile once more since the Lease condition status needs to be updated
			_, err = r.Reconcile(t.Context(), controllerruntime.Request{
				NamespacedName: client.ObjectKeyFromObject(tt.cr),
			})
			require.NoError(t, err)

			if tt.state == apiv1.BackupError {
				// Backup with an error state should not be reconciled.
				// We can verify this by using clientWithGetCount.
				//
				// If the reconcile loop calls Get more than once,
				// it means the loop continued running instead of stopping
				// after the state check.
				r.Client = &clientWithGetCount{
					Count:  1,
					Client: r.Client,
				}
				_, err = r.Reconcile(t.Context(), controllerruntime.Request{
					NamespacedName: client.ObjectKeyFromObject(tt.cr),
				})
				require.NoError(t, err)
			}
		})
	}
}

type clientWithGetCount struct {
	Count int

	client.Client
}

func (c *clientWithGetCount) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.Count <= 0 {
		return errors.New("unexpected Get call from client")
	}

	c.Count--
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestStateDescCleanup(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()

	err := clientgoscheme.AddToScheme(scheme)
	require.NoError(t, err)

	err = apiv1.AddToScheme(scheme)
	require.NoError(t, err)

	const namespace = "state-desc-cleanup"
	const storageName = "s3-us-west"

	cluster, err := readDefaultCR("ps-cluster1", namespace)
	require.NoError(t, err)

	cluster.Status.State = apiv1.StateReady
	cluster.Status.MySQL.State = apiv1.StateReady
	cluster.Spec.InitContainer.Image = "init-image"

	cr, err := readDefaultCRBackup("some-name", namespace)
	require.NoError(t, err)

	cr.Spec.ClusterName = cluster.Name
	cr.Spec.StorageName = storageName

	storage := cluster.Spec.Backup.Storages[storageName]

	newSecret := func(name string, data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{
			Name: name, Namespace: namespace,
			Data: data,
		}
	}

	s3Secret := newSecret(storage.S3.CredentialsSecret, map[string][]byte{
		secret.CredentialsAWSAccessKey: []byte("access-key"),
		secret.CredentialsAWSSecretKey: []byte("secret-key"),
	})
	userSecret := newSecret(cluster.InternalSecretName(), map[string][]byte{
		string(apiv1.UserOperator): []byte("access-key"),
	})

	tests := []struct {
		name          string
		cr            *apiv1.PerconaServerMySQLBackup
		expectedState apiv1.BackupState
		failedJob     bool
	}{
		{
			name: "clean description on success",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Status.State = apiv1.BackupRunning
				cr.Status.StateDesc = "to-delete"
			}),
			expectedState: apiv1.BackupSucceeded,
		},
		{
			name: "clean description on fail",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Status.State = apiv1.BackupRunning
				cr.Status.StateDesc = "to-delete"
			}),
			failedJob:     true,
			expectedState: apiv1.BackupFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cond := batchv1.JobCondition{
				Type:   batchv1.JobComplete,
				Status: corev1.ConditionTrue,
			}
			if tt.failedJob {
				cond.Type = batchv1.JobFailed
			}

			job, err := xtrabackup.Job(cluster.DeepCopy(), tt.cr, "dest", "init-image", storage)
			require.NoError(t, err)

			job.Status.Conditions = append(job.Status.Conditions, cond)

			cb := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.cr, cluster.DeepCopy(), s3Secret, userSecret, job).WithStatusSubresource(tt.cr, cluster.DeepCopy(), s3Secret, job)
			r := PerconaServerMySQLBackupReconciler{
				Client:        cb.Build(),
				Scheme:        scheme,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
			}

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cr)})
			require.NoError(t, err)

			cr := new(apiv1.PerconaServerMySQLBackup)
			err = r.Get(ctx, types.NamespacedName{Name: tt.cr.Name, Namespace: tt.cr.Namespace}, cr)
			require.NoError(t, err)

			if cr.Status.State != apiv1.BackupFailed && cr.Status.State != apiv1.BackupSucceeded {
				t.Fatalf("wrong test setup. backup should succeeded or failed. Got: %s", cr.Status.State)
			}

			assert.Equal(t, cr.Status.State, tt.expectedState)
			assert.Empty(t, cr.Status.StateDesc)
		})
	}
}

func TestPrepareStatusCompressed(t *testing.T) {
	const namespace = "prepare-status-compressed"
	const storageName = "s3-us-west"

	cluster, err := readDefaultCR("ps-cluster1", namespace)
	require.NoError(t, err)

	cr, err := readDefaultCRBackup("some-name", namespace)
	require.NoError(t, err)
	cr.Spec.ClusterName = cluster.Name
	cr.Spec.StorageName = storageName

	storage := cluster.Spec.Backup.Storages[storageName]

	r := PerconaServerMySQLBackupReconciler{}

	tests := []struct {
		name               string
		cr                 *apiv1.PerconaServerMySQLBackup
		storage            *apiv1.BackupStorageSpec
		expectedCompressed bool
	}{
		{
			name: "compressed via backup spec args",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Spec.ContainerOptions = &apiv1.BackupContainerOptions{
					Args: apiv1.BackupContainerArgs{
						Xtrabackup: []string{"--compress"},
					},
				}
			}),
			storage:            storage.DeepCopy(),
			expectedCompressed: true,
		},
		{
			name: "compressed via storage args",
			cr:   cr.DeepCopy(),
			storage: updateResource(storage.DeepCopy(), func(s *apiv1.BackupStorageSpec) {
				s.ContainerOptions = &apiv1.BackupContainerOptions{
					Args: apiv1.BackupContainerArgs{
						Xtrabackup: []string{"--compress=zstd"},
					},
				}
			}),
			expectedCompressed: true,
		},
		{
			name:               "not compressed",
			cr:                 cr.DeepCopy(),
			storage:            storage.DeepCopy(),
			expectedCompressed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var status apiv1.PerconaServerMySQLBackupStatus
			err := r.prepareStatus(tt.cr, cluster, tt.storage, &status, "some-source")
			require.NoError(t, err)
			assert.Equal(t, tt.expectedCompressed, status.Compressed)
		})
	}
}

func TestPrepareStatusDestination(t *testing.T) {
	const namespace = "test"
	const storageName = "s3-us-west"

	cluster, err := readDefaultCR("ps-cluster1", namespace)
	require.NoError(t, err)

	backup, err := readDefaultCRBackup("backup1", namespace)
	require.NoError(t, err)
	backup.Spec.ClusterName = cluster.Name
	backup.Spec.StorageName = storageName

	storage := cluster.Spec.Backup.Storages[storageName]
	require.NotNil(t, storage)

	reconciler := PerconaServerMySQLBackupReconciler{}

	t.Run("generate when empty", func(t *testing.T) {
		status := apiv1.PerconaServerMySQLBackupStatus{}

		require.NoError(t, reconciler.prepareStatus(backup, cluster, storage, &status, "mysql-0"))
		assert.NotEmpty(t, status.Destination)
	})

	t.Run("preserve existing", func(t *testing.T) {
		const destination = apiv1.BackupDestination("s3://bucket/existing-backup")
		status := apiv1.PerconaServerMySQLBackupStatus{Destination: destination}

		require.NoError(t, reconciler.prepareStatus(backup, cluster, storage, &status, "mysql-0"))
		assert.Equal(t, destination, status.Destination)
	})
}

func TestCheckFinalizers(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))
	namespace := "some-namespace"

	cr, err := readDefaultCRBackup("some-name", namespace)
	require.NoError(t, err)

	tests := []struct {
		name                string
		cr                  *apiv1.PerconaServerMySQLBackup
		expectedFinalizers  []string
		finalizerJobFail    bool
		finalizerJobMissing bool
		additionalObjs      []client.Object
	}{
		{
			name: "without finalizers",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{}
				cr.Status.State = apiv1.BackupError
			}),
			expectedFinalizers: nil,
		},
		{
			name: "with finalizer and starting state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupStarting
			}),
			expectedFinalizers: nil,
		},
		{
			name: "with finalizer and running state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupRunning
			}),
			expectedFinalizers: []string{naming.FinalizerDeleteBackup},
		},
		{
			name: "with finalizer and suspended state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupSuspended
			}),
			expectedFinalizers: []string{naming.FinalizerDeleteBackup},
		},
		{
			name: "with finalizer and error state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupError
			}),
			expectedFinalizers: nil,
		},
		{
			name: "with finalizer and new state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupNew
			}),
			expectedFinalizers: nil,
		},
		{
			name: "with failing finalizer and succeeded state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupSucceeded
			}),
			finalizerJobFail:   true,
			expectedFinalizers: []string{naming.FinalizerDeleteBackup},
		},
		{
			name: "with successful finalizer and succeeded state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupSucceeded
			}),
			expectedFinalizers: nil,
		},
		{
			name: "with missing cluster and delete job",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupSucceeded
			}),
			finalizerJobMissing: true,
			expectedFinalizers:  []string{naming.FinalizerDeleteBackup},
		},
		{
			name: "with successful finalizer, unknown finalizer and succeeded state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup, "unknown-finalizer"}
				cr.Status.State = apiv1.BackupSucceeded
			}),
			expectedFinalizers: []string{"unknown-finalizer"},
		},
		{
			name: "with failing finalizer and failed state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupFailed
			}),
			finalizerJobFail:   true,
			expectedFinalizers: nil,
		},
		{
			name: "with successful finalizer and failed state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupFailed
			}),
			expectedFinalizers: nil,
		},
		{
			name: "with successful finalizer, unknown finalizer and failed state",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup, "unknown-finalizer"}
				cr.Status.State = apiv1.BackupFailed
			}),
			expectedFinalizers: []string{"unknown-finalizer"},
		},
		{
			name: "base backup with incremental chain",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Status.State = apiv1.BackupSucceeded
				cr.Status.Destination = "s3://bucket/prefix/some-full-backup"
			}),
			additionalObjs: []client.Object{
				updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
					cr.Name = "incr-1"
					cr.Spec.Type = apiv1.BackupTypeIncremental
					cr.Annotations = map[string]string{
						string(naming.AnnotationBaseBackupName): "some-full-backup",
					}
					cr.Status.Destination = "s3://bucket/prefix/some-full-backup.incr/incr-1"
					cr.Status.Type = apiv1.BackupTypeIncremental
				}),
			},
			expectedFinalizers: []string{naming.FinalizerDeleteBackup},
		},
		{
			name: "incremental backup in middle of chain",
			cr: updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
				cr.Name = "incr-2"
				cr.Finalizers = []string{naming.FinalizerDeleteBackup}
				cr.Spec.Type = apiv1.BackupTypeIncremental
				cr.Annotations = map[string]string{
					string(naming.AnnotationBaseBackupName): "some-full-backup",
				}
				cr.Status.State = apiv1.BackupSucceeded
				cr.Status.Destination = "s3://bucket/prefix/some-full-backup.incr/incr-2"
				cr.Status.Type = apiv1.BackupTypeIncremental
				cr.Status.CompletedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
			}),
			additionalObjs: []client.Object{
				updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
					cr.Finalizers = []string{naming.FinalizerDeleteBackup}
					cr.Status.State = apiv1.BackupSucceeded
					cr.Status.Destination = "s3://bucket/prefix/some-full-backup"
				}),
				updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
					cr.Name = "incr-1"
					cr.Spec.Type = apiv1.BackupTypeIncremental
					cr.Annotations = map[string]string{
						string(naming.AnnotationBaseBackupName): "some-full-backup",
					}
					cr.Status.State = apiv1.BackupSucceeded
					cr.Status.Destination = "s3://bucket/prefix/some-full-backup.incr/incr-1"
					cr.Status.Type = apiv1.BackupTypeIncremental
					cr.Status.CompletedAt = &metav1.Time{Time: time.Now().Add(-time.Hour * 2)}
				}),
				updateResource(cr.DeepCopy(), func(cr *apiv1.PerconaServerMySQLBackup) {
					cr.Name = "incr-3"
					cr.Spec.Type = apiv1.BackupTypeIncremental
					cr.Annotations = map[string]string{
						string(naming.AnnotationBaseBackupName): "some-full-backup",
					}
					cr.Status.State = apiv1.BackupSucceeded
					cr.Status.Destination = "s3://bucket/prefix/some-full-backup.incr/incr-3"
					cr.Status.Type = apiv1.BackupTypeIncremental
					cr.Status.CompletedAt = &metav1.Time{Time: time.Now()}
				}),
			},
			expectedFinalizers: []string{naming.FinalizerDeleteBackup},
		},
	}

	sec := &corev1.Secret{
		Name:      "some-secret",
		Namespace: namespace,
		Data: map[string][]byte{
			secret.CredentialsAWSAccessKey: []byte("access-key"),
			secret.CredentialsAWSSecretKey: []byte("secret-key"),
		},
	}
	storage := &apiv1.BackupStorageSpec{
		Type: apiv1.BackupStorageS3,
		S3: &apiv1.BackupStorageS3Spec{
			Bucket:            "some-bucket",
			CredentialsSecret: "some-secret",
		},
		Labels: make(map[string]string),
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := tt.cr.DeepCopy()
			cr.Status.Storage = storage

			job := xtrabackup.GetDeleteJob(new(apiv1.PerconaServerMySQL), cr, new(xtrabackup.BackupConfig), "")
			cond := batchv1.JobCondition{
				Type:   batchv1.JobComplete,
				Status: corev1.ConditionTrue,
			}
			if tt.finalizerJobFail {
				cond.Type = batchv1.JobFailed
			}
			job.Status.Conditions = append(job.Status.Conditions, cond)

			objs := []client.Object{cr, sec}
			if !tt.finalizerJobMissing {
				objs = append(objs, job)
			}
			objs = append(objs, tt.additionalObjs...)
			cb := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
				WithIndex(&apiv1.PerconaServerMySQLBackup{}, "spec.clusterName", func(o client.Object) []string {
					b, ok := o.(*apiv1.PerconaServerMySQLBackup)
					if !ok {
						return nil
					}
					return []string{b.Spec.ClusterName}
				})
			r := PerconaServerMySQLBackupReconciler{
				Client:        cb.Build(),
				Scheme:        scheme,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
			}

			require.NoError(t, r.Delete(t.Context(), cr))

			// Getting backup with deletion timestamp
			if err := r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr); err != nil {
				if k8serrors.IsNotFound(err) && len(tt.expectedFinalizers) == 0 {
					return
				}
				t.Fatal(err)
			}

			assert.NoError(t, r.checkFinalizers(t.Context(), cr))

			// Getting backup with updated finalizers
			if err := r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr); err != nil {
				if k8serrors.IsNotFound(err) && len(tt.expectedFinalizers) == 0 {
					return
				}
				t.Fatal(err)
			}

			assert.Equal(t, tt.expectedFinalizers, cr.Finalizers)
		})
	}
}

func TestRunningState(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err, "failed to add client-go scheme")
	}
	if err := apiv1.AddToScheme(scheme); err != nil {
		t.Fatal(err, "failed to add apis scheme")
	}
	namespace := "some-namespace"

	cr, err := readDefaultCRBackup("some-name", namespace)
	if err != nil {
		t.Fatal(err, "failed to read default backup")
	}
	cr.Status.State = apiv1.BackupStarting
	cr.Spec.StorageName = "s3-us-west"
	cr.Spec.SourcePod = "ps-cluster1-mysql-0"
	cluster, err := readDefaultCR("ps-cluster1", namespace)
	if err != nil {
		t.Fatal(err, "failed to read default cr")
	}
	cluster.Status.State = apiv1.StateReady
	cluster.Status.MySQL.State = apiv1.StateReady
	tests := []struct {
		name          string
		cr            *apiv1.PerconaServerMySQLBackup
		cluster       *apiv1.PerconaServerMySQL
		sidecarClient *fakeSidecarClient
		state         apiv1.BackupState
	}{
		{
			name:          "not running",
			cr:            cr.DeepCopy(),
			cluster:       cluster.DeepCopy(),
			state:         apiv1.BackupStarting,
			sidecarClient: &fakeSidecarClient{},
		},
		{
			name:    "other backup is running",
			cr:      cr.DeepCopy(),
			cluster: cluster.DeepCopy(),
			state:   apiv1.BackupStarting,
			sidecarClient: &fakeSidecarClient{
				destination: "other-container",
			},
		},
		{
			name:    "running",
			cr:      cr.DeepCopy(),
			cluster: cluster.DeepCopy(),
			state:   apiv1.BackupRunning,
			sidecarClient: &fakeSidecarClient{
				destination: "container",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storage, ok := tt.cluster.Spec.Backup.Storages["s3-us-west"]
			if !ok {
				t.Fatal("storage not found")
			}
			job, err := xtrabackup.Job(tt.cluster, tt.cr, "s3://bucket/container", "init-image", storage)
			if err != nil {
				t.Fatal(err)
			}
			job.Status.Active = 1
			pod := &corev1.Pod{
				Name:      "ps-cluster1-mysql-0",
				Namespace: tt.cr.Namespace,
			}
			internalSecret := &corev1.Secret{
				Name: tt.cluster.InternalSecretName(), Namespace: tt.cr.Namespace,
				Data: map[string][]byte{string(apiv1.UserXtraBackup): []byte("xtrabackup-pass")},
			}
			cb := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.cr, tt.cluster, job, pod, internalSecret).WithStatusSubresource(tt.cr, tt.cluster, job)

			r := PerconaServerMySQLBackupReconciler{
				Client:        cb.Build(),
				Scheme:        scheme,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				NewSidecarClient: func(srcNode, password string) xtrabackup.SidecarClient {
					assert.Equal(t, "xtrabackup-pass", password)
					return tt.sidecarClient
				},
			}
			_, err = r.Reconcile(ctx, controllerruntime.Request{
				Name:      tt.cr.Name,
				Namespace: tt.cr.Namespace,
			})
			if err != nil {
				t.Fatal(err, "failed to reconcile")
			}
			cr := &apiv1.PerconaServerMySQLBackup{}
			err = r.Get(ctx, types.NamespacedName{
				Name:      tt.cr.Name,
				Namespace: tt.cr.Namespace,
			}, cr)
			if err != nil {
				t.Fatal(err, "failed to get backup")
			}
			if cr.Status.State != tt.state {
				t.Fatalf("expected state %s, got %s (StateDesc: %s)", tt.state, cr.Status.State, cr.Status.StateDesc)
			}
		})
	}
}

func TestReconcileDeadlineReleasesLease(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	tests := map[string]struct {
		initialState  apiv1.BackupState
		expectedState apiv1.BackupState
		expectedDesc  string
	}{
		"starting deadline": {
			expectedState: apiv1.BackupError,
			expectedDesc:  "backup did not start before startingDeadlineSeconds expired",
		},
		"suspended deadline": {
			initialState:  apiv1.BackupSuspended,
			expectedState: apiv1.BackupFailed,
			expectedDesc:  "backup did not resume before suspendedDeadlineSeconds expired",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			const namespace = "test-ns"
			backup, err := readDefaultCRBackup("backup1", namespace)
			require.NoError(t, err)
			backup.UID = "backup1-uid"
			backup.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
			backup.Spec.StartingDeadlineSeconds = new(int64(30))
			backup.Spec.SuspendedDeadlineSeconds = new(int64(30))
			backup.Status.State = tt.initialState
			backup.Status.Conditions = []metav1.Condition{{
				Type:   apiv1.ConditionBackupLeaseAcquired,
				Status: metav1.ConditionTrue,
			}}

			cluster, err := readDefaultCR(backup.Spec.ClusterName, namespace)
			require.NoError(t, err)

			lease := &coordv1.Lease{
				Name: naming.BackupLeaseName(cluster.Name), Namespace: namespace,
				Spec: coordv1.LeaseSpec{
					HolderIdentity: new(naming.LeaseHolderName(backup.Name, string(backup.UID))),
				},
			}
			objects := []client.Object{backup, cluster, lease}
			var job *batchv1.Job
			if tt.initialState == apiv1.BackupSuspended {
				jobName := xtrabackup.JobNamespacedName(cluster, backup)
				job = &batchv1.Job{
					Name: jobName.Name, Namespace: jobName.Namespace,
					Spec: batchv1.JobSpec{Suspend: new(true)},
					Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
						Type:               batchv1.JobSuspended,
						Status:             corev1.ConditionTrue,
						LastTransitionTime: backup.CreationTimestamp,
					}}},
				}
				objects = append(objects, job)
			}

			cl := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(objects...).
				WithStatusSubresource(backup).
				Build()
			r := PerconaServerMySQLBackupReconciler{
				Client:        cl,
				Scheme:        scheme,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
			}

			_, err = r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(backup)})
			require.NoError(t, err)

			actual := new(apiv1.PerconaServerMySQLBackup)
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(backup), actual))
			assert.Equal(t, tt.expectedState, actual.Status.State)
			assert.Equal(t, tt.expectedDesc, actual.Status.StateDesc)
			assert.False(t, meta.IsStatusConditionPresentAndEqual(actual.Status.Conditions, apiv1.ConditionBackupLeaseAcquired, metav1.ConditionTrue))

			if job != nil {
				err = cl.Get(t.Context(), client.ObjectKeyFromObject(job), new(batchv1.Job))
				assert.True(t, k8serrors.IsNotFound(err))
			}
			err = cl.Get(t.Context(), client.ObjectKeyFromObject(lease), new(coordv1.Lease))
			assert.True(t, k8serrors.IsNotFound(err))
		})
	}
}

func TestBackupStateFollowsJobSuspension(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	const namespace = "test-ns"
	backup, err := readDefaultCRBackup("backup1", namespace)
	require.NoError(t, err)
	backup.Status.State = apiv1.BackupRunning

	cluster, err := readDefaultCR(backup.Spec.ClusterName, namespace)
	require.NoError(t, err)
	cluster.Status.State = apiv1.StateInitializing
	cluster.Status.MySQL.State = apiv1.StateInitializing
	cluster.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
	cluster.Spec.Backup.Enabled = true

	jobName := xtrabackup.JobNamespacedName(cluster, backup)
	job := &batchv1.Job{
		Name: jobName.Name, Namespace: jobName.Namespace,
		Status: batchv1.JobStatus{Active: 1},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(backup, cluster, job).
		WithStatusSubresource(backup, cluster, job).
		Build()
	r := PerconaServerMySQLBackupReconciler{
		Client:        cl,
		Scheme:        scheme,
		ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
	}

	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(backup)}
	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)

	actualBackup := new(apiv1.PerconaServerMySQLBackup)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(backup), actualBackup))
	assert.Equal(t, apiv1.BackupSuspended, actualBackup.Status.State)
	actualJob := new(batchv1.Job)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(job), actualJob))
	require.NotNil(t, actualJob.Spec.Suspend)
	assert.True(t, *actualJob.Spec.Suspend)

	actualCluster := new(apiv1.PerconaServerMySQL)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(cluster), actualCluster))
	actualCluster.Status.State = apiv1.StateReady
	actualCluster.Status.MySQL.State = apiv1.StateReady
	require.NoError(t, cl.Status().Update(t.Context(), actualCluster))

	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(backup), actualBackup))
	assert.Equal(t, apiv1.BackupStarting, actualBackup.Status.State)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(job), actualJob))
	require.NotNil(t, actualJob.Spec.Suspend)
	assert.False(t, *actualJob.Spec.Suspend)
}

func TestLongBackupNamesDoNotShareJob(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	const namespace = "test-ns"
	prefix := strings.Repeat("a", 60)
	finished, err := readDefaultCRBackup(prefix+"-1", namespace)
	require.NoError(t, err)
	finished.Status.State = apiv1.BackupSucceeded
	backup, err := readDefaultCRBackup(prefix+"-2", namespace)
	require.NoError(t, err)
	backup.Status.State = apiv1.BackupStarting

	cluster, err := readDefaultCR(backup.Spec.ClusterName, namespace)
	require.NoError(t, err)
	cluster.Spec.Backup.Enabled = true

	jobName := xtrabackup.JobNamespacedName(cluster, finished)
	job := &batchv1.Job{
		Name: jobName.Name, Namespace: jobName.Namespace,
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type:   batchv1.JobComplete,
			Status: corev1.ConditionTrue,
		}}},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finished, backup, cluster, job).
		WithStatusSubresource(finished, backup, cluster, job).
		Build()
	r := PerconaServerMySQLBackupReconciler{
		Client:        cl,
		Scheme:        scheme,
		ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
	}

	_, err = r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(backup)})
	require.NoError(t, err)

	actual := new(apiv1.PerconaServerMySQLBackup)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(backup), actual))
	assert.Equal(t, apiv1.BackupStarting, actual.Status.State)
}

func TestRunningBackupDoesNotAcquireLease(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	const namespace = "test-ns"
	backup, err := readDefaultCRBackup("backup1", namespace)
	require.NoError(t, err)
	backup.Status.State = apiv1.BackupRunning

	cluster, err := readDefaultCR(backup.Spec.ClusterName, namespace)
	require.NoError(t, err)
	cluster.Status.State = apiv1.StateReady
	cluster.Status.MySQL.State = apiv1.StateReady
	cluster.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
	cluster.Spec.Backup.Enabled = true

	jobName := xtrabackup.JobNamespacedName(cluster, backup)
	job := &batchv1.Job{
		Name: jobName.Name, Namespace: jobName.Namespace,
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type:   batchv1.JobComplete,
			Status: corev1.ConditionTrue,
		}}},
	}
	lease := &coordv1.Lease{
		Name: naming.BackupLeaseName(cluster.Name), Namespace: namespace,
		Spec: coordv1.LeaseSpec{
			HolderIdentity: new(naming.LeaseHolderName("another-backup", "another-uid")),
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(backup, cluster, job, lease).
		WithStatusSubresource(backup, cluster, job).
		Build()
	r := PerconaServerMySQLBackupReconciler{
		Client:        cl,
		Scheme:        scheme,
		ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
	}

	_, err = r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(backup)})
	require.NoError(t, err)

	actual := new(apiv1.PerconaServerMySQLBackup)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(backup), actual))
	assert.Equal(t, apiv1.BackupSucceeded, actual.Status.State)
	assert.Nil(t, meta.FindStatusCondition(actual.Status.Conditions, apiv1.ConditionBackupLeaseAcquired))

	actualLease := new(coordv1.Lease)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(lease), actualLease))
	require.NotNil(t, actualLease.Spec.HolderIdentity)
	assert.Equal(t, *lease.Spec.HolderIdentity, *actualLease.Spec.HolderIdentity)
}

func TestGetBackupSource(t *testing.T) {
	scheme := runtime.NewScheme()

	err := clientgoscheme.AddToScheme(scheme)
	require.NoError(t, err)

	err = apiv1.AddToScheme(scheme)
	require.NoError(t, err)

	ctx := context.Background()

	tests := []struct {
		name        string
		cr          *apiv1.PerconaServerMySQLBackup
		cluster     *apiv1.PerconaServerMySQL
		want        string
		expectedErr string
	}{
		{
			name: "sourceHost from backup",
			cr: &apiv1.PerconaServerMySQLBackup{
				Name:      "test-backup",
				Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLBackupSpec{
					SourcePod: "ps-cluster1-mysql-0",
				},
			},
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "ps-cluster1",
				Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					Backup: &apiv1.BackupSpec{SourcePod: "ps-cluster1-mysql-1"},
				},
			},
			want: "ps-cluster1-mysql-0.ps-cluster1-mysql.test-ns",
		},
		{
			name: "host from cluster",
			cr: &apiv1.PerconaServerMySQLBackup{
				Name:      "test-backup",
				Namespace: "test-ns",
				Spec:      apiv1.PerconaServerMySQLBackupSpec{},
			},
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "ps-cluster1",
				Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					Backup: &apiv1.BackupSpec{SourcePod: "ps-cluster1-mysql-1"},
				},
			},
			want: "ps-cluster1-mysql-1.ps-cluster1-mysql.test-ns",
		},
		{
			name: "sourceRole in backup overrides sourcePod from cluster",
			cr: &apiv1.PerconaServerMySQLBackup{
				Name:      "test-backup",
				Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLBackupSpec{
					SourceRole: apiv1.BackupSourceRolePrimary,
				},
			},
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "ps-cluster1",
				Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{
						PodSpec: apiv1.PodSpec{Size: 1},
					},
					Backup: &apiv1.BackupSpec{SourcePod: "ps-cluster1-mysql-1"},
				},
			},
			want: "ps-cluster1-mysql-0.ps-cluster1-mysql.test-ns",
		},
		{
			name: "single node cluster",
			cr: &apiv1.PerconaServerMySQLBackup{
				Name:      "test-backup",
				Namespace: "test-ns",
			},
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "ps-cluster1",
				Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{
						PodSpec: apiv1.PodSpec{Size: 1},
					},
					Backup: &apiv1.BackupSpec{},
				},
			},
			want: "ps-cluster1-mysql-0.ps-cluster1-mysql.test-ns",
		},
		{
			name: "async cluster, orchestrator off, no host",
			cr: &apiv1.PerconaServerMySQLBackup{
				Name:      "test-backup",
				Namespace: "test-ns",
			},
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "ps-cluster1",
				Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{
						ClusterType: apiv1.ClusterTypeAsync,
					},
					Backup: &apiv1.BackupSpec{},
					Unsafe: apiv1.UnsafeFlags{
						Orchestrator: true,
					},
					Orchestrator: apiv1.OrchestratorSpec{
						Enabled: false,
					},
				},
			},
			want:        "",
			expectedErr: "Orchestrator is disabled. Please specify the backup source explicitly using either spec.backup.sourcePod in the cluster CR or spec.sourcePod in the PerconaServerMySQLBackup resource.",
		},
	}

	for _, tt := range tests {
		objs := []client.Object{
			tt.cluster,
			tt.cr,
			&corev1.Pod{
				Name:      "ps-cluster1-mysql-0",
				Namespace: "test-ns",
			},
			&corev1.Pod{
				Name:      "ps-cluster1-mysql-1",
				Namespace: "test-ns",
			},
			&corev1.Pod{
				Name:      "ps-cluster1-mysql-2",
				Namespace: "test-ns",
			},
		}

		cb := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(tt.cr)

		t.Run(tt.name, func(t *testing.T) {
			r := PerconaServerMySQLBackupReconciler{
				Client:        cb.Build(),
				Scheme:        scheme,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
			}

			got, err := r.getBackupSource(ctx, tt.cr, tt.cluster)
			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestGetBackupSourceIncrementalChain(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	const ns = "test-ns"
	source := func(i int) string {
		return fmt.Sprintf("ps-cluster1-mysql-%d.ps-cluster1-mysql.%s", i, ns)
	}

	storage := &apiv1.BackupStorageSpec{
		Type: apiv1.BackupStorageS3,
		S3:   &apiv1.BackupStorageS3Spec{Bucket: "bucket", CredentialsSecret: "secret"},
	}

	newCluster := func(size int32) *apiv1.PerconaServerMySQL {
		return &apiv1.PerconaServerMySQL{
			Name:      "ps-cluster1",
			Namespace: ns,
			Spec: apiv1.PerconaServerMySQLSpec{
				CRVersion: "1.4.0",
				MySQL: apiv1.MySQLSpec{
					ClusterType: apiv1.ClusterTypeAsync,
					PodSpec:     apiv1.PodSpec{Size: size},
				},
				Backup: &apiv1.BackupSpec{
					Enabled:  true,
					Storages: map[string]*apiv1.BackupStorageSpec{"s3": storage},
				},
			},
		}
	}

	grCluster := func(size int32) *apiv1.PerconaServerMySQL {
		c := newCluster(size)
		c.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
		return c
	}

	advertisedAddresses := &corev1.ConfigMap{
		Name:      "ps-cluster1-mysql-advertised-addresses",
		Namespace: ns,
		Data: map[string]string{
			"ps-cluster1-mysql-0": "34.14.1.1",
			"ps-cluster1-mysql-1": "34.14.1.2",
		},
	}

	fullBackup := func(src string) *apiv1.PerconaServerMySQLBackup {
		return &apiv1.PerconaServerMySQLBackup{
			Name:      "base-full",
			Namespace: ns,
			Spec: apiv1.PerconaServerMySQLBackupSpec{
				ClusterName: "ps-cluster1",
				StorageName: "s3",
				Type:        apiv1.BackupTypeFull,
			},
			Status: apiv1.PerconaServerMySQLBackupStatus{
				Type:         apiv1.BackupTypeFull,
				State:        apiv1.BackupSucceeded,
				Storage:      storage.DeepCopy(),
				Destination:  "s3://bucket/base-full",
				BackupSource: src,
				CompletedAt:  &metav1.Time{Time: time.Now().Add(-2 * time.Hour)},
			},
		}
	}

	incrementalBackup := func(name, src string, completed time.Time) *apiv1.PerconaServerMySQLBackup {
		return &apiv1.PerconaServerMySQLBackup{
			Name:      name,
			Namespace: ns,
			Annotations: map[string]string{
				string(naming.AnnotationBaseBackupName): "base-full",
			},
			Spec: apiv1.PerconaServerMySQLBackupSpec{
				ClusterName: "ps-cluster1",
				StorageName: "s3",
				Type:        apiv1.BackupTypeIncremental,
			},
			Status: apiv1.PerconaServerMySQLBackupStatus{
				Type:         apiv1.BackupTypeIncremental,
				State:        apiv1.BackupSucceeded,
				Storage:      storage.DeepCopy(),
				Destination:  apiv1.BackupDestination("s3://bucket/base-full.incr/" + name),
				BackupSource: src,
				CompletedAt:  &metav1.Time{Time: completed},
			},
		}
	}

	newIncremental := func(mutate func(*apiv1.PerconaServerMySQLBackup)) *apiv1.PerconaServerMySQLBackup {
		b := &apiv1.PerconaServerMySQLBackup{
			Name:      "new-incr",
			Namespace: ns,
			Spec: apiv1.PerconaServerMySQLBackupSpec{
				ClusterName: "ps-cluster1",
				StorageName: "s3",
				Type:        apiv1.BackupTypeIncremental,
				SourceRole:  apiv1.BackupSourceRolePrimary,
			},
		}
		if mutate != nil {
			mutate(b)
		}
		return b
	}

	pods := []client.Object{
		&corev1.Pod{Name: "ps-cluster1-mysql-0", Namespace: ns},
		&corev1.Pod{Name: "ps-cluster1-mysql-1", Namespace: ns},
		&corev1.Pod{Name: "ps-cluster1-mysql-2", Namespace: ns},
	}

	tests := []struct {
		name        string
		cluster     *apiv1.PerconaServerMySQL
		cr          *apiv1.PerconaServerMySQLBackup
		chain       []client.Object
		objects     []client.Object
		noPods      bool
		want        string
		expectedErr string
	}{
		{
			name:    "uses the source of the base full backup instead of sourceRole",
			cluster: newCluster(3),
			cr:      newIncremental(nil),
			chain:   []client.Object{fullBackup(source(1))},
			want:    source(1),
		},
		{
			name:    "uses the source of the latest incremental backup in the chain",
			cluster: newCluster(3),
			cr:      newIncremental(nil),
			chain: []client.Object{
				fullBackup(source(1)),
				incrementalBackup("incr-1", source(1), time.Now().Add(-time.Hour)),
				incrementalBackup("incr-2", source(2), time.Now()),
			},
			want: source(2),
		},
		{
			name:    "explicit sourcePod matching the chain is accepted",
			cluster: newCluster(3),
			cr: newIncremental(func(b *apiv1.PerconaServerMySQLBackup) {
				b.Spec.SourcePod = "ps-cluster1-mysql-1"
			}),
			chain: []client.Object{fullBackup(source(1))},
			want:  source(1),
		},
		{
			name:    "explicit sourcePod different from the chain is rejected",
			cluster: newCluster(3),
			cr: newIncremental(func(b *apiv1.PerconaServerMySQLBackup) {
				b.Spec.SourcePod = "ps-cluster1-mysql-0"
			}),
			chain:       []client.Object{fullBackup(source(1))},
			expectedErr: "take a new full backup to change the backup source",
		},
		{
			name:        "missing chain source pod is an error",
			cluster:     newCluster(3),
			cr:          newIncremental(nil),
			chain:       []client.Object{fullBackup(source(1))},
			noPods:      true,
			expectedErr: "get source pod ps-cluster1-mysql-1 of the incremental backup chain",
		},
		{
			name:    "unknown chain source falls back to regular selection",
			cluster: newCluster(1),
			cr:      newIncremental(nil),
			chain:   []client.Object{fullBackup("")},
			want:    source(0),
		},
		{
			name:    "group replication: advertised address is resolved to the pod",
			cluster: grCluster(3),
			cr:      newIncremental(nil),
			chain:   []client.Object{fullBackup("34.14.1.2")},
			objects: []client.Object{advertisedAddresses},
			want:    source(1),
		},
		{
			name:    "group replication: advertised address matches explicit sourcePod",
			cluster: grCluster(3),
			cr: newIncremental(func(b *apiv1.PerconaServerMySQLBackup) {
				b.Spec.SourcePod = "ps-cluster1-mysql-1"
			}),
			chain:   []client.Object{fullBackup("34.14.1.2")},
			objects: []client.Object{advertisedAddresses},
			want:    source(1),
		},
		{
			name:    "group replication: advertised address different from explicit sourcePod is rejected",
			cluster: grCluster(3),
			cr: newIncremental(func(b *apiv1.PerconaServerMySQLBackup) {
				b.Spec.SourcePod = "ps-cluster1-mysql-0"
			}),
			chain:       []client.Object{fullBackup("34.14.1.2")},
			objects:     []client.Object{advertisedAddresses},
			expectedErr: "take a new full backup to change the backup source",
		},
		{
			name:    "group replication: internal address without advertised addresses",
			cluster: grCluster(3),
			cr:      newIncremental(nil),
			chain:   []client.Object{fullBackup(source(2))},
			want:    source(2),
		},
		{
			name:        "group replication: unknown address is an error",
			cluster:     grCluster(3),
			cr:          newIncremental(nil),
			chain:       []client.Object{fullBackup("34.14.1.9")},
			objects:     []client.Object{advertisedAddresses},
			expectedErr: "34.14.1.9 is neither a pod address nor an address advertised by a pod",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := append([]client.Object{tt.cluster, tt.cr}, tt.chain...)
			objs = append(objs, tt.objects...)
			if !tt.noPods {
				objs = append(objs, pods...)
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
				WithIndex(&apiv1.PerconaServerMySQLBackup{}, "spec.clusterName", func(o client.Object) []string {
					b, ok := o.(*apiv1.PerconaServerMySQLBackup)
					if !ok {
						return nil
					}
					return []string{b.Spec.ClusterName}
				}).Build()

			r := PerconaServerMySQLBackupReconciler{
				Client:        cl,
				Scheme:        scheme,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
			}

			got, err := r.getBackupSource(t.Context(), tt.cr, tt.cluster)
			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

type fakeSidecarClient struct {
	destination            string
	backupSize             int64
	uncompressedBackupSize int64
}

func (f *fakeSidecarClient) GetRunningBackupConfig(ctx context.Context) (*xtrabackup.BackupConfig, error) {
	if f.destination == "" {
		return nil, nil
	}
	return &xtrabackup.BackupConfig{
		Destination: f.destination,
	}, nil
}

func (f *fakeSidecarClient) DeleteBackup(ctx context.Context, name string, cfg xtrabackup.BackupConfig) error {
	return nil
}

func (f *fakeSidecarClient) GetCheckpointInfo(ctx context.Context, cfg xtrabackup.BackupConfig) (*xtrabackup.BackupInfo, error) {
	return f.GetBackupInfo(ctx, cfg)
}

func (f *fakeSidecarClient) GetBackupInfo(ctx context.Context, cfg xtrabackup.BackupConfig) (*xtrabackup.BackupInfo, error) {
	return &xtrabackup.BackupInfo{
		BackupType:             "full",
		FromLSN:                "1000",
		ToLSN:                  "2000",
		LastLSN:                "3000",
		FlushedLSN:             "4000",
		RedoMemory:             "5000",
		RedoFrames:             "6000",
		BackupSize:             f.backupSize,
		UncompressedBackupSize: f.uncompressedBackupSize,
	}, nil
}

func readDefaultCR(name, namespace string) (*apiv1.PerconaServerMySQL, error) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "cr.yaml"))
	if err != nil {
		return nil, err
	}

	cr := &apiv1.PerconaServerMySQL{}

	if err := yaml.Unmarshal(data, cr); err != nil {
		return nil, err
	}

	cr.Name = name
	cr.Namespace = namespace
	return cr, nil
}

func readDefaultCRBackup(name, namespace string) (*apiv1.PerconaServerMySQLBackup, error) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "backup", "backup.yaml"))
	if err != nil {
		return nil, err
	}

	cr := &apiv1.PerconaServerMySQLBackup{}

	if err := yaml.Unmarshal(data, cr); err != nil {
		return nil, err
	}

	cr.Name = name
	cr.Namespace = namespace
	return cr, nil
}

func updateResource[T any](cr *T, updateFuncs ...func(cr *T)) *T {
	for _, f := range updateFuncs {
		f(cr)
	}
	return cr
}

// fakeClientCmd implements clientcmd.Client interface for testing.
//
// The orchestrator client builds commands of the form
// `sh -c 'curl ... localhost:<port>/<endpoint>'`, so Exec inspects the
// embedded endpoint to return endpoint-specific responses and to record which
// orchestrator APIs were called.
type fakeClientCmd struct {
	// beginDowntimeError, when set, is returned for every Exec call to simulate
	// an orchestrator API failure.
	beginDowntimeError error
	// instanceResp, when set, is the JSON body returned for GetInstance
	// (api/instance/) calls. Defaults to a generic OK response.
	instanceResp string

	// beginDowntimeCalled records whether a begin-downtime API call was made.
	beginDowntimeCalled bool
}

// Compile-time check to ensure fakeClientCmd implements clientcmd.Client
var _ clientcmd.Client = (*fakeClientCmd)(nil)

func (f *fakeClientCmd) Exec(ctx context.Context, pod *corev1.Pod, containerName string, command []string, stdin io.Reader, stdout, stderr io.Writer, tty bool) error {
	if f.beginDowntimeError != nil {
		return f.beginDowntimeError
	}

	endpoint := ""
	if len(command) > 0 {
		endpoint = command[len(command)-1]
	}

	resp := `{"Code":"OK","Message":"success"}`
	switch {
	case strings.Contains(endpoint, "api/instance/"):
		if f.instanceResp != "" {
			resp = f.instanceResp
		}
	case strings.Contains(endpoint, "api/begin-downtime/"):
		f.beginDowntimeCalled = true
	}

	if stdout != nil {
		stdout.Write([]byte(resp)) //nolint:errcheck
	}
	return nil
}

func (f *fakeClientCmd) REST() restclient.Interface {
	return nil
}

func (f *fakeClientCmd) Config() *restclient.Config {
	return nil
}

func TestRenewDowntime(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()

	err := clientgoscheme.AddToScheme(scheme)
	require.NoError(t, err)

	err = apiv1.AddToScheme(scheme)
	require.NoError(t, err)

	namespace := "test-namespace"
	backupSource := "test-mysql-0.test-mysql.test-namespace"

	cr := &apiv1.PerconaServerMySQLBackup{
		Name:      "test-backup",
		Namespace: namespace,
		Spec: apiv1.PerconaServerMySQLBackupSpec{
			ClusterName: "test-cluster",
		},
	}

	backupPod := &corev1.Pod{
		Name:      "test-mysql-0",
		Namespace: namespace,
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}

	orchestratorPod := &corev1.Pod{
		Name:      "test-cluster-orc-0",
		Namespace: namespace,
		Labels: map[string]string{
			naming.LabelInstance:  "test-cluster",
			naming.LabelComponent: naming.ComponentOrchestrator,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.ContainersReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	asyncWithOrc := func() *apiv1.PerconaServerMySQL {
		return &apiv1.PerconaServerMySQL{
			Name:      "test-cluster",
			Namespace: namespace,
			Spec: apiv1.PerconaServerMySQLSpec{
				MySQL: apiv1.MySQLSpec{
					ClusterType: apiv1.ClusterTypeAsync,
				},
				Orchestrator: apiv1.OrchestratorSpec{
					Enabled: true,
				},
			},
		}
	}

	// instanceJSON renders an orchestrator api/instance/ response for a replica
	// with the given downtime state.
	instanceJSON := func(isDowntimed bool, endTimestamp string) string {
		return fmt.Sprintf(`{"MasterKey":{"Hostname":"test-mysql-1","Port":3306},"IsDowntimed":%t,"DowntimeEndTimestamp":%q}`, isDowntimed, endTimestamp)
	}

	orcTimestamp := func(in time.Duration) string {
		return time.Now().UTC().Add(in).Format(mysql.DatetimeFormat)
	}

	tests := []struct {
		name string
		// instanceResp is the JSON body the fake orchestrator returns for
		// GetInstance. Empty means the cluster never reaches an orchestrator call.
		instanceResp string
		cluster      *apiv1.PerconaServerMySQL
		pods         []client.Object
		// clientCmdError, when set, makes every orchestrator API call fail.
		clientCmdError error
		// wantBeginDowntime asserts whether BeginDowntime was issued.
		wantBeginDowntime bool
		wantErr           bool
		errorMsg          string
	}{
		{
			name:              "no existing downtime starts a new one",
			instanceResp:      instanceJSON(false, ""),
			cluster:           asyncWithOrc(),
			pods:              []client.Object{backupPod, orchestratorPod},
			wantBeginDowntime: true,
		},
		{
			name:              "downtime near completion is renewed",
			instanceResp:      instanceJSON(true, orcTimestamp(30*time.Second)),
			cluster:           asyncWithOrc(),
			pods:              []client.Object{backupPod, orchestratorPod},
			wantBeginDowntime: true,
		},
		{
			name:              "primary is never downtimed",
			instanceResp:      `{"MasterKey":{"Hostname":"","Port":0},"IsDowntimed":false}`,
			cluster:           asyncWithOrc(),
			pods:              []client.Object{backupPod, orchestratorPod},
			wantBeginDowntime: false,
		},
		{
			name:              "downtime far from completion is left untouched",
			instanceResp:      instanceJSON(true, orcTimestamp(10*time.Minute)),
			cluster:           asyncWithOrc(),
			pods:              []client.Object{backupPod, orchestratorPod},
			wantBeginDowntime: false,
		},
		{
			name:              "rfc3339 timestamp is not accepted",
			instanceResp:      instanceJSON(true, time.Now().UTC().Add(10*time.Minute).Format(time.RFC3339)),
			cluster:           asyncWithOrc(),
			pods:              []client.Object{backupPod, orchestratorPod},
			wantBeginDowntime: false,
			wantErr:           true,
			errorMsg:          "parse downtime end timestamp",
		},
		{
			name:              "unparsable timestamp is reported",
			instanceResp:      instanceJSON(true, "not-a-timestamp"),
			cluster:           asyncWithOrc(),
			pods:              []client.Object{backupPod, orchestratorPod},
			wantBeginDowntime: false,
			wantErr:           true,
			errorMsg:          "parse downtime end timestamp",
		},
		{
			name: "skip with group replication cluster (no orchestrator needed)",
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "test-cluster",
				Namespace: namespace,
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{
						ClusterType: apiv1.ClusterTypeGR,
					},
					Orchestrator: apiv1.OrchestratorSpec{
						Enabled: false,
					},
				},
			},
			pods:              []client.Object{backupPod},
			wantBeginDowntime: false,
		},
		{
			name: "skip with async cluster but orchestrator disabled",
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "test-cluster",
				Namespace: namespace,
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{
						ClusterType: apiv1.ClusterTypeAsync,
					},
					// An async cluster only accepts orchestrator.enabled=false
					// together with the unsafe flag.
					Unsafe: apiv1.UnsafeFlags{
						Orchestrator: true,
					},
					Orchestrator: apiv1.OrchestratorSpec{
						Enabled: false,
					},
				},
			},
			pods:              []client.Object{backupPod},
			wantBeginDowntime: false,
		},
		{
			name:     "error when orchestrator pod not ready",
			cluster:  asyncWithOrc(),
			pods:     []client.Object{backupPod},
			wantErr:  true,
			errorMsg: "get ready orchestrator pod",
		},
		{
			name:           "error when getting instance fails",
			cluster:        asyncWithOrc(),
			pods:           []client.Object{backupPod, orchestratorPod},
			clientCmdError: fmt.Errorf("orchestrator api error"),
			wantErr:        true,
			errorMsg:       "get instance for backup source",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cb := fake.NewClientBuilder().WithScheme(scheme)
			if len(tt.pods) > 0 {
				cb.WithObjects(tt.pods...)
			}

			clientCmd := &fakeClientCmd{
				instanceResp:       tt.instanceResp,
				beginDowntimeError: tt.clientCmdError,
			}

			r := PerconaServerMySQLBackupReconciler{
				Client:        cb.Build(),
				Scheme:        scheme,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				ClientCmd:     clientCmd,
			}

			err := r.renewDowntime(ctx, cr, tt.cluster, backupSource)

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorMsg)
			} else {
				assert.NoError(t, err)
			}

			assert.Equal(t, tt.wantBeginDowntime, clientCmd.beginDowntimeCalled,
				"unexpected begin-downtime call state")
		})
	}
}

func TestGetBackupSourcePod(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()

	err := clientgoscheme.AddToScheme(scheme)
	require.NoError(t, err)

	namespace := "test-namespace"
	podName := "test-mysql-0"

	pod := &corev1.Pod{
		Name:      podName,
		Namespace: namespace,
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}

	tests := []struct {
		name         string
		backupSource string
		pods         []client.Object
		wantErr      bool
		errorMsg     string
		wantPodName  string
	}{
		{
			name:         "success with full FQDN",
			backupSource: "test-mysql-0.test-mysql.test-namespace",
			pods:         []client.Object{pod},
			wantErr:      false,
			wantPodName:  "test-mysql-0",
		},
		{
			name:         "success with pod name only",
			backupSource: "test-mysql-0",
			pods:         []client.Object{pod},
			wantErr:      false,
			wantPodName:  "test-mysql-0",
		},
		{
			name:         "error when pod not found",
			backupSource: "nonexistent-pod.test-mysql.test-namespace",
			pods:         []client.Object{},
			wantErr:      true,
			errorMsg:     "get pod",
		},
		{
			name:         "error with empty backup source",
			backupSource: "",
			pods:         []client.Object{},
			wantErr:      true,
			errorMsg:     "pods \"\" not found",
		},
		{
			name:         "error with malformed backup source",
			backupSource: ".",
			pods:         []client.Object{},
			wantErr:      true,
			errorMsg:     "pods \"\" not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cb := fake.NewClientBuilder().WithScheme(scheme)
			if len(tt.pods) > 0 {
				cb.WithObjects(tt.pods...)
			}

			cl := cb.Build()

			resultPod, err := getBackupSourcePod(ctx, cl, namespace, tt.backupSource)

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorMsg)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, resultPod)
				assert.Equal(t, tt.wantPodName, resultPod.Name)
				assert.Equal(t, namespace, resultPod.Namespace)
			}
		})
	}
}

func TestRunPostFinishTasks(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()

	err := clientgoscheme.AddToScheme(scheme)
	require.NoError(t, err)

	err = apiv1.AddToScheme(scheme)
	require.NoError(t, err)

	namespace := "test-namespace"
	backupSource := "test-mysql-0.test-mysql.test-namespace"

	cr := &apiv1.PerconaServerMySQLBackup{
		Name:      "test-backup",
		Namespace: namespace,
		Spec: apiv1.PerconaServerMySQLBackupSpec{
			ClusterName: "test-cluster",
		},
		Status: apiv1.PerconaServerMySQLBackupStatus{
			BackupSource: backupSource,
		},
	}

	orchestratorPod := &corev1.Pod{
		Name:      "test-cluster-orc-0",
		Namespace: namespace,
		Labels: map[string]string{
			naming.LabelInstance:  "test-cluster",
			naming.LabelComponent: naming.ComponentOrchestrator,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.ContainersReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	tests := []struct {
		name      string
		cluster   *apiv1.PerconaServerMySQL
		pods      []client.Object
		clientCmd clientcmd.Client
		wantErr   bool
		errorMsg  string
	}{
		{
			name: "success with async cluster and orchestrator enabled",
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "test-cluster",
				Namespace: namespace,
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{
						ClusterType: apiv1.ClusterTypeAsync,
					},
					Orchestrator: apiv1.OrchestratorSpec{
						Enabled: true,
					},
				},
			},
			pods:      []client.Object{orchestratorPod},
			clientCmd: &fakeClientCmd{},
			wantErr:   false,
		},
		{
			name: "skip with group replication cluster",
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "test-cluster",
				Namespace: namespace,
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{
						ClusterType: apiv1.ClusterTypeGR,
					},
					Orchestrator: apiv1.OrchestratorSpec{
						Enabled: false,
					},
				},
			},
			pods:      []client.Object{},
			clientCmd: &fakeClientCmd{},
			wantErr:   false,
		},
		{
			name: "skip with async cluster but orchestrator disabled",
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "test-cluster",
				Namespace: namespace,
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{
						ClusterType: apiv1.ClusterTypeAsync,
					},
					// An async cluster only accepts orchestrator.enabled=false
					// together with the unsafe flag.
					Unsafe: apiv1.UnsafeFlags{
						Orchestrator: true,
					},
					Orchestrator: apiv1.OrchestratorSpec{
						Enabled: false,
					},
				},
			},
			pods:      []client.Object{},
			clientCmd: &fakeClientCmd{},
			wantErr:   false,
		},
		{
			name: "error when orchestrator pod not ready",
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "test-cluster",
				Namespace: namespace,
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{
						ClusterType: apiv1.ClusterTypeAsync,
					},
					Orchestrator: apiv1.OrchestratorSpec{
						Enabled: true,
					},
				},
			},
			pods:      []client.Object{},
			clientCmd: &fakeClientCmd{},
			wantErr:   true,
			errorMsg:  "get ready orchestrator pod",
		},
		{
			name: "error when end downtime fails",
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "test-cluster",
				Namespace: namespace,
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{
						ClusterType: apiv1.ClusterTypeAsync,
					},
					Orchestrator: apiv1.OrchestratorSpec{
						Enabled: true,
					},
				},
			},
			pods:      []client.Object{orchestratorPod},
			clientCmd: &fakeClientCmd{beginDowntimeError: fmt.Errorf("orchestrator api error")},
			wantErr:   true,
			errorMsg:  "end downtime for",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cb := fake.NewClientBuilder().WithScheme(scheme)
			if len(tt.pods) > 0 {
				cb.WithObjects(tt.pods...)
			}

			r := PerconaServerMySQLBackupReconciler{
				Client:        cb.Build(),
				Scheme:        scheme,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				ClientCmd:     tt.clientCmd,
			}

			testCR := cr.DeepCopy()
			status := testCR.Status.DeepCopy()

			err := r.runPostFinishTasks(ctx, testCR, tt.cluster, status)

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorMsg)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateStorage(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	fakeValidateStorageClient := func(ctx context.Context, opts storage.Options) (storage.Storage, error) {
		if opts.Type() != apiv1.BackupStorageS3 {
			return nil, errors.New("fake error")
		}
		return fakestorage.NewFakeClient(ctx, opts)
	}

	cluster := &apiv1.PerconaServerMySQL{
		Name:      "cluster",
		Namespace: "ns",
	}

	objects := []client.Object{
		&corev1.Secret{
			Name:      "some-secret",
			Namespace: cluster.Namespace,
			Data: map[string][]byte{
				"AWS_ACCESS_KEY_ID":     []byte("somekey"),
				"AWS_SECRET_ACCESS_KEY": []byte("somekey"),
				"ACCESS_KEY_ID":         []byte("somekey"),
				"SECRET_ACCESS_KEY":     []byte("somekey"),
			},
		},
	}

	tests := []struct {
		name   string
		status apiv1.PerconaServerMySQLBackupStatus
		err    error
	}{
		{
			name: "s3 - successful validation",
			status: apiv1.PerconaServerMySQLBackupStatus{
				Storage: &apiv1.BackupStorageSpec{
					S3: &apiv1.BackupStorageS3Spec{
						Bucket:            "some-bucket",
						CredentialsSecret: "some-secret",
					},
				},
			},
		},
		{
			name: "gcs - failed validation",
			status: apiv1.PerconaServerMySQLBackupStatus{
				Storage: &apiv1.BackupStorageSpec{
					GCS: &apiv1.BackupStorageGCSSpec{
						Bucket:            "some-bucket",
						CredentialsSecret: "some-secret",
					},
				},
			},
			err: errors.New("new client: fake error"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := PerconaServerMySQLBackupReconciler{
				Client:           fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(),
				Scheme:           scheme,
				NewStorageClient: fakeValidateStorageClient,
			}
			err := r.validateStorage(t.Context(), "", cluster, tt.status)
			if tt.err == nil {
				assert.NoError(t, err)
				return
			}
			assert.Equal(t, tt.err.Error(), err.Error())
		})
	}
}

func TestFormatBytes(t *testing.T) {
	tests := []struct {
		name     string
		bytes    int64
		expected string
	}{
		{
			name:     "zero bytes",
			bytes:    0,
			expected: "0B",
		},
		{
			name:     "bytes less than KB",
			bytes:    512,
			expected: "512B",
		},
		{
			name:     "exactly 1 KB",
			bytes:    1024,
			expected: "1.0KiB",
		},
		{
			name:     "kilobytes",
			bytes:    78771, // ~76.92KB
			expected: "77KiB",
		},
		{
			name:     "exactly 1 MB",
			bytes:    1024 * 1024,
			expected: "1.0MiB",
		},
		{
			name:     "megabytes",
			bytes:    5 * 1024 * 1024,
			expected: "5.0MiB",
		},
		{
			name:     "exactly 1 GB",
			bytes:    1024 * 1024 * 1024,
			expected: "1.0GiB",
		},
		{
			name:     "gigabytes",
			bytes:    3 * 1024 * 1024 * 1024,
			expected: "3.0GiB",
		},
		{
			name:     "exactly 1 TB",
			bytes:    1024 * 1024 * 1024 * 1024,
			expected: "1.0TiB",
		},
		{
			name:     "terabytes",
			bytes:    2 * 1024 * 1024 * 1024 * 1024,
			expected: "2.0TiB",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := formatBytes(tt.bytes)
			assert.Equal(t, tt.expected, result)
		})
	}
}
