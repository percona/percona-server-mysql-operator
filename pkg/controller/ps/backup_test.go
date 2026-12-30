package ps

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/version"
)

func TestCreateScheduledBackup(t *testing.T) {
	tests := map[string]struct {
		clusterState apiv1.StatefulAppState
		deadline     *int64
		sourceRole   apiv1.BackupSourceRole
		backupCount  int
	}{
		"skip while cluster is initializing": {
			clusterState: apiv1.StateInitializing,
			backupCount:  0,
		},
		"copy starting deadline": {
			clusterState: apiv1.StateReady,
			deadline:     new(int64(300)),
			backupCount:  1,
		},
		"copy source role": {
			clusterState: apiv1.StateReady,
			sourceRole:   apiv1.BackupSourceRoleReplica,
			backupCount:  1,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, apiv1.AddToScheme(scheme))

			cluster := &apiv1.PerconaServerMySQL{
				Name: "cluster1", Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					CRVersion: version.Version(),
					Backup: &apiv1.BackupSpec{
						Enabled:                 true,
						StartingDeadlineSeconds: tt.deadline,
						Storages: map[string]*apiv1.BackupStorageSpec{
							"s3": {Type: apiv1.BackupStorageS3},
						},
					},
				},
				Status: apiv1.PerconaServerMySQLStatus{State: tt.clusterState},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
			registry := NewCronRegistry()
			t.Cleanup(func() { registry.crons.Stop() })

			registry.createBackupJobFunc(t.Context(), cl, cluster, apiv1.BackupSchedule{
				Name: "daily", Schedule: "0 0 * * *", StorageName: "s3", SourceRole: tt.sourceRole,
			})()

			backups := &apiv1.PerconaServerMySQLBackupList{}
			require.NoError(t, cl.List(t.Context(), backups))
			require.Len(t, backups.Items, tt.backupCount)
			if tt.backupCount == 0 {
				return
			}

			assert.Equal(t, cluster.Name, backups.Items[0].Spec.ClusterName)
			assert.Equal(t, "s3", backups.Items[0].Spec.StorageName)
			assert.Equal(t, tt.deadline, backups.Items[0].Spec.StartingDeadlineSeconds)
			assert.Equal(t, tt.sourceRole, backups.Items[0].Spec.SourceRole)
		})
	}
}

func TestReconcileScheduledBackupUpdatesSourceRole(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	cr := &apiv1.PerconaServerMySQL{
		Name: "cluster1", Namespace: "test-ns",
		Spec: apiv1.PerconaServerMySQLSpec{
			CRVersion: version.Version(),
			Backup: &apiv1.BackupSpec{
				Enabled: true,
				Storages: map[string]*apiv1.BackupStorageSpec{
					"s3": {Type: apiv1.BackupStorageS3},
				},
				Schedule: []apiv1.BackupSchedule{{
					Name: "daily", Schedule: "0 0 * * *", StorageName: "s3", Type: apiv1.BackupTypeFull,
				}},
			},
		},
	}

	registry := NewCronRegistry()
	t.Cleanup(func() { registry.crons.Stop() })
	r := &PerconaServerMySQLReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).Build(),
		Scheme: scheme,
		Crons:  registry,
	}

	name := backupJobClusterPrefix(cr.Namespace+"-"+cr.Name) + "-daily"
	getJob := func() backupScheduleJob {
		v, ok := registry.backupJobs.Load(name)
		require.True(t, ok)
		return v.(backupScheduleJob)
	}

	require.NoError(t, r.reconcileScheduledBackup(t.Context(), cr))
	first := getJob()
	assert.Empty(t, first.SourceRole)

	// Reconciling an unchanged schedule must keep the existing cron job.
	require.NoError(t, r.reconcileScheduledBackup(t.Context(), cr))
	assert.Equal(t, first.jobID, getJob().jobID)

	// Changing sourceRole must re-register the job with the new value.
	cr.Spec.Backup.Schedule[0].SourceRole = apiv1.BackupSourceRolePrimary
	require.NoError(t, r.reconcileScheduledBackup(t.Context(), cr))
	updated := getJob()
	assert.Equal(t, apiv1.BackupSourceRolePrimary, updated.SourceRole)
	assert.NotEqual(t, first.jobID, updated.jobID)
}

// The CR validation accepts every descriptor cron.ParseStandard does, so each of
// them has to end up as a registered job.
func TestReconcileScheduledBackupDescriptors(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	tests := map[string]struct {
		schedule string
		maxWait  time.Duration
	}{
		"crontab": {schedule: "0 */6 * * *", maxWait: 7 * time.Hour},
		"@daily":  {schedule: "@daily", maxWait: 25 * time.Hour},
		"@every":  {schedule: "@every 6h", maxWait: 6 * time.Hour},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &apiv1.PerconaServerMySQL{
				Name: "cluster1", Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					CRVersion: version.Version(),
					Backup: &apiv1.BackupSpec{
						Enabled: true,
						Storages: map[string]*apiv1.BackupStorageSpec{
							"s3": {Type: apiv1.BackupStorageS3},
						},
						Schedule: []apiv1.BackupSchedule{{
							Name: "full", Schedule: tt.schedule, StorageName: "s3", Type: apiv1.BackupTypeFull,
						}},
					},
				},
			}

			registry := NewCronRegistry()
			t.Cleanup(func() { registry.crons.Stop() })
			r := &PerconaServerMySQLReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).Build(),
				Scheme: scheme,
				Crons:  registry,
			}

			require.NoError(t, r.reconcileScheduledBackup(t.Context(), cr))

			entries := registry.crons.Entries()
			require.Len(t, entries, 1)
			assert.WithinRange(t, entries[0].Schedule.Next(time.Now()), time.Now(), time.Now().Add(tt.maxWait))
		})
	}
}

func TestGenerateBackupName(t *testing.T) {
	crMeta := func(name, ns string) *apiv1.PerconaServerMySQL {
		return &apiv1.PerconaServerMySQL{
			Name:      name,
			Namespace: ns,
			Spec: apiv1.PerconaServerMySQLSpec{
				CRVersion: "1.0.0",
			},
		}
	}

	tn := time.Date(2022, time.February, 24, 1, 40, 0, 0, time.UTC)

	tests := []struct {
		name     string
		cr       *apiv1.PerconaServerMySQL
		schedule apiv1.BackupSchedule
		expected string
	}{
		{
			name: "short cr name and short storage name",
			cr:   crMeta("name", "ns"),
			schedule: apiv1.BackupSchedule{
				Name:        "schedule name",
				Schedule:    "*",
				Keep:        2,
				StorageName: "storage",
			},
			expected: "cron-name-storage-20220224014000-gpo1r",
		},
		{
			name: "truncated cr name and truncated storage name",
			cr:   crMeta("verylong-cr-name-truncated", "ns"),
			schedule: apiv1.BackupSchedule{
				Name:        "schedule name",
				Schedule:    "*",
				Keep:        2,
				StorageName: "verylong-storage-truncated",
			},
			expected: "cron-verylong-cr-name-verylong-storage-20220224014000-lct9h",
		},
		{
			name: "different namespace",
			cr:   crMeta("verylong-cr-name-truncated", "namespace"),
			schedule: apiv1.BackupSchedule{
				Name:        "schedule name",
				Schedule:    "*",
				Keep:        2,
				StorageName: "verylong-storage-truncated",
			},
			expected: "cron-verylong-cr-name-verylong-storage-20220224014000-qm8li",
		},
		{
			name: "different schedule name",
			cr:   crMeta("verylong-cr-name-truncated", "namespace"),
			schedule: apiv1.BackupSchedule{
				Name:        "schedule name2",
				Schedule:    "*",
				Keep:        2,
				StorageName: "verylong-storage-truncated",
			},
			expected: "cron-verylong-cr-name-verylong-storage-20220224014000-3n7s3",
		},
		{
			name: "different schedule",
			cr:   crMeta("verylong-cr-name-truncated", "namespace"),
			schedule: apiv1.BackupSchedule{
				Name:        "schedule name2",
				Schedule:    "* *",
				Keep:        2,
				StorageName: "verylong-storage-truncated",
			},
			expected: "cron-verylong-cr-name-verylong-storage-20220224014000-dkacu",
		},
		{
			name: "different keep",
			cr:   crMeta("verylong-cr-name-truncated", "namespace"),
			schedule: apiv1.BackupSchedule{
				Name:        "schedule name2",
				Schedule:    "* *",
				Keep:        3,
				StorageName: "verylong-storage-truncated",
			},
			expected: "cron-verylong-cr-name-verylong-storage-20220224014000-ko0ei",
		},
		{
			name: "different storage name",
			cr:   crMeta("verylong-cr-name-truncated", "namespace"),
			schedule: apiv1.BackupSchedule{
				Name:        "schedule name2",
				Schedule:    "* *",
				Keep:        3,
				StorageName: "verylong-storage-truncated-2",
			},
			expected: "cron-verylong-cr-name-verylong-storage-20220224014000-n6pdi",
		},
		{
			name: "schedule with a short checksum",
			cr:   crMeta("name", "ns"),
			schedule: apiv1.BackupSchedule{
				Name:        "schedule name",
				Schedule:    "@every 30m",
				Keep:        2,
				StorageName: "storage",
			},
			expected: "cron-name-storage-20220224014000-97sqb",
		},
		{
			name: "different cr name",
			cr:   crMeta("verylong-cr-name-truncated-2", "namespace"),
			schedule: apiv1.BackupSchedule{
				Name:        "schedule name2",
				Schedule:    "* *",
				Keep:        3,
				StorageName: "verylong-storage-truncated-2",
			},
			expected: "cron-verylong-cr-name-verylong-storage-20220224014000-maqof",
		},
	}

	uniqueSuffixes := make(map[string]struct{})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backupName, err := generateBackupName(tt.cr, tt.schedule, tn)
			require.NoError(t, err)

			assert.Equal(t, tt.expected, backupName)

			suffix := backupName[len(backupName)-5:]
			assert.NotContains(t, uniqueSuffixes, suffix, "suffixes should be unique")
			uniqueSuffixes[suffix] = struct{}{}
		})
	}
}

func TestReconcileInternalEncryptionKeySecret(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	cr := &apiv1.PerconaServerMySQL{
		Name:      "cluster1",
		Namespace: "test-ns",
		UID:       types.UID("cluster1-uid"),
		Spec: apiv1.PerconaServerMySQLSpec{
			CRVersion: version.Version(),
			Backup: &apiv1.BackupSpec{
				EncryptionKeySecret: &apiv1.EncryptionKeySecretSelector{
					Name: "cluster-key",
					Key:  "encryptionKey",
				},
				Storages: map[string]*apiv1.BackupStorageSpec{
					"s3": {
						EncryptionKeySecret: &apiv1.EncryptionKeySecretSelector{
							Name: "storage-key",
							Key:  "custom-key",
						},
					},
					"without-key": {},
					"nil":         nil,
				},
			},
		},
	}
	clusterKeySecret := &corev1.Secret{
		Name:      "cluster-key",
		Namespace: cr.Namespace,
		Data: map[string][]byte{
			"encryptionKey": []byte("cluster-secret-key"),
		},
	}
	storageKeySecret := &corev1.Secret{
		Name:      "storage-key",
		Namespace: cr.Namespace,
		Data: map[string][]byte{
			"custom-key": []byte("storage-secret-key"),
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cr, clusterKeySecret, storageKeySecret).
		Build()

	r := &PerconaServerMySQLReconciler{
		Client: cl,
		Scheme: scheme,
	}

	require.NoError(t, r.reconcileInternalEncryptionKeySecret(t.Context(), cr))

	internalSecret := &corev1.Secret{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKey{
		Name:      naming.EncryptionKeyInternalSecretName(cr.Name),
		Namespace: cr.Namespace,
	}, internalSecret))

	assert.Equal(t, []byte("cluster-secret-key"), internalSecret.Data[naming.InternalEncryptionKeyFileName(cr.Name, "")])
	assert.Equal(t, []byte("storage-secret-key"), internalSecret.Data[naming.InternalEncryptionKeyFileName(cr.Name, "s3")])
	assert.NotEmpty(t, internalSecret.Data[naming.InternalEncryptionKeyVersionFileName])
	assert.Len(t, internalSecret.Data, 3)
	require.Len(t, internalSecret.OwnerReferences, 1)
	assert.Equal(t, cr.Name, internalSecret.OwnerReferences[0].Name)
	assert.Equal(t, cr.UID, internalSecret.OwnerReferences[0].UID)
	require.NotNil(t, internalSecret.OwnerReferences[0].Controller)
	assert.True(t, *internalSecret.OwnerReferences[0].Controller)
}
