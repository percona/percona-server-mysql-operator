package ps

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func binlogPurgeTestCluster(t *testing.T) *apiv1.PerconaServerMySQL {
	t.Helper()

	cr, err := readDefaultCR("cluster", "ns")
	require.NoError(t, err)
	cr.Spec.CRVersion = "1.4.0"
	cr.Spec.Backup.PiTR.BinlogServer = &apiv1.BinlogServerSpec{
		Storage: apiv1.BinlogServerStorageSpec{
			S3: &apiv1.BackupStorageS3Spec{Bucket: "bucket", CredentialsSecret: "s3-secret"},
		},
	}
	cr.SetAnnotations(map[string]string{naming.AnnotationPurgeBinlogsTo.String(): "binlog.000003"})
	return cr
}

func restoreLease(cr *apiv1.PerconaServerMySQL, restoreName string) *coordv1.Lease {
	holder := naming.LeaseHolderName(restoreName, "uid-"+restoreName)
	return &coordv1.Lease{
		Name:      naming.RestoreLeaseName(cr.Name),
		Namespace: cr.Namespace,
		Spec:      coordv1.LeaseSpec{HolderIdentity: &holder},
	}
}

func testRestore(cr *apiv1.PerconaServerMySQL, name string, state apiv1.RestoreState) *apiv1.PerconaServerMySQLRestore {
	return &apiv1.PerconaServerMySQLRestore{
		Name:      name,
		Namespace: cr.Namespace,
		Spec:      apiv1.PerconaServerMySQLRestoreSpec{ClusterName: cr.Name},
		Status:    apiv1.PerconaServerMySQLRestoreStatus{State: state},
	}
}

func binlogServerObjects(cr *apiv1.PerconaServerMySQL) []client.Object {
	return []client.Object{
		&appsv1.StatefulSet{Name: binlogserver.Name(cr), Namespace: cr.Namespace},
		&corev1.Pod{Name: binlogserver.Name(cr) + "-0", Namespace: cr.Namespace},
	}
}

func TestActiveRestore(t *testing.T) {
	tests := map[string]struct {
		objects  func(cr *apiv1.PerconaServerMySQL) []client.Object
		expected string
	}{
		"no lease": {
			objects: func(*apiv1.PerconaServerMySQL) []client.Object { return nil },
		},
		"lease without holder": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{&coordv1.Lease{Name: naming.RestoreLeaseName(cr.Name), Namespace: cr.Namespace}}
			},
		},
		"malformed holder": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				holder := "garbage"
				return []client.Object{&coordv1.Lease{
					Name:      naming.RestoreLeaseName(cr.Name),
					Namespace: cr.Namespace,
					Spec:      coordv1.LeaseSpec{HolderIdentity: &holder},
				}}
			},
		},
		"restore is deleted": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{restoreLease(cr, "restore1")}
			},
		},
		"restore is finished": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{restoreLease(cr, "restore1"), testRestore(cr, "restore1", apiv1.RestoreSucceeded)}
			},
		},
		"restore is failed": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{restoreLease(cr, "restore1"), testRestore(cr, "restore1", apiv1.RestoreError)}
			},
		},
		"restore is new": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{restoreLease(cr, "restore1"), testRestore(cr, "restore1", apiv1.RestoreNew)}
			},
			expected: "restore1",
		},
		"restore is running": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{restoreLease(cr, "restore1"), testRestore(cr, "restore1", apiv1.RestoreRunning)}
			},
			expected: "restore1",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := binlogPurgeTestCluster(t)
			cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(tt.objects(cr)...).Build()

			restore, err := activeRestore(t.Context(), cl, cr)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, restore)
		})
	}
}

func TestBinlogPurgeInProgress(t *testing.T) {
	tests := map[string]struct {
		status     metav1.ConditionStatus
		reason     string
		inProgress bool
		waiting    bool
	}{
		"waiting for restore": {status: metav1.ConditionTrue, reason: apiv1.BinlogPurgeReasonWaitingForRestore, waiting: true},
		"stopping":            {status: metav1.ConditionTrue, reason: apiv1.BinlogPurgeReasonStopping, inProgress: true},
		"running":             {status: metav1.ConditionTrue, reason: apiv1.BinlogPurgeReasonRunning, inProgress: true},
		"succeeded":           {status: metav1.ConditionFalse, reason: apiv1.BinlogPurgeReasonSucceeded},
		"failed":              {status: metav1.ConditionFalse, reason: apiv1.BinlogPurgeReasonFailed},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := new(apiv1.PerconaServerMySQL)
			meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
				Type:   apiv1.ConditionBinlogPurgeInProgress,
				Status: tt.status,
				Reason: tt.reason,
			})
			assert.Equal(t, tt.inProgress, cr.BinlogPurgeInProgress())
			assert.Equal(t, tt.waiting, cr.BinlogPurgeWaitingForRestore())
		})
	}
}

func TestReconcileBinlogPurgeRestoreLease(t *testing.T) {
	purgeCondition := func(t *testing.T, cl client.Client, cr *apiv1.PerconaServerMySQL) *metav1.Condition {
		t.Helper()
		actual := new(apiv1.PerconaServerMySQL)
		require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(cr), actual))
		return meta.FindStatusCondition(actual.Status.Conditions, apiv1.ConditionBinlogPurgeInProgress)
	}
	binlogServerExists := func(t *testing.T, cl client.Client, cr *apiv1.PerconaServerMySQL) bool {
		t.Helper()
		err := cl.Get(t.Context(), client.ObjectKey{Name: binlogserver.Name(cr), Namespace: cr.Namespace}, new(appsv1.StatefulSet))
		if k8serrors.IsNotFound(err) {
			return false
		}
		require.NoError(t, err)
		return true
	}

	t.Run("waits for an active restore without stopping binlog server", func(t *testing.T) {
		cr := binlogPurgeTestCluster(t)
		objects := append(binlogServerObjects(cr), cr, restoreLease(cr, "restore1"), testRestore(cr, "restore1", apiv1.RestoreRunning))
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objects...).WithStatusSubresource(cr).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, APIReader: cl, Scheme: cl.Scheme(), Recorder: record.NewFakeRecorder(10)}

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		cond := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonWaitingForRestore, cond.Reason)
		assert.Contains(t, cond.Message, "restore1")
		assert.False(t, cr.BinlogPurgeInProgress())
		assert.True(t, binlogServerExists(t, cl, cr))
		assert.Contains(t, cr.GetAnnotations(), naming.AnnotationPurgeBinlogsTo.String())
	})

	t.Run("ignores a lease left by a deleted restore", func(t *testing.T) {
		cr := binlogPurgeTestCluster(t)
		objects := append(binlogServerObjects(cr), cr, restoreLease(cr, "deleted-restore"))
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objects...).WithStatusSubresource(cr).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, APIReader: cl, Scheme: cl.Scheme(), Recorder: record.NewFakeRecorder(10)}

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		cond := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonStopping, cond.Reason)
		assert.True(t, cr.BinlogPurgeInProgress())
		assert.False(t, binlogServerExists(t, cl, cr))
	})

	t.Run("backs off for a restore started concurrently", func(t *testing.T) {
		// The cache doesn't see the restore yet, the API server does.
		cr := binlogPurgeTestCluster(t)
		cached := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(append(binlogServerObjects(cr), cr)...).WithStatusSubresource(cr).Build()
		api := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(restoreLease(cr, "restore1"), testRestore(cr, "restore1", apiv1.RestoreNew)).Build()
		r := &PerconaServerMySQLReconciler{Client: cached, APIReader: api, Scheme: cached.Scheme(), Recorder: record.NewFakeRecorder(10)}

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		cond := purgeCondition(t, cached, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonWaitingForRestore, cond.Reason)
		assert.False(t, cr.BinlogPurgeInProgress())
		assert.True(t, binlogServerExists(t, cached, cr))
	})

	t.Run("doesn't back off once the purge job may exist", func(t *testing.T) {
		cr := binlogPurgeTestCluster(t)
		meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
			Type:   apiv1.ConditionBinlogPurgeInProgress,
			Status: metav1.ConditionTrue,
			Reason: apiv1.BinlogPurgeReasonRunning,
		})
		cached := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(append(binlogServerObjects(cr), cr)...).WithStatusSubresource(cr).Build()
		// The API server sees the cluster and the binlog server pod as well,
		// so the purge waits for the binlog server to stop.
		apiCR := cr.DeepCopy()
		api := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(append(binlogServerObjects(cr), apiCR, restoreLease(cr, "restore1"), testRestore(cr, "restore1", apiv1.RestoreNew))...).
			WithStatusSubresource(apiCR).Build()
		r := &PerconaServerMySQLReconciler{Client: cached, APIReader: api, Scheme: cached.Scheme(), Recorder: record.NewFakeRecorder(10)}

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		cond := purgeCondition(t, cached, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
		assert.False(t, binlogServerExists(t, cached, cr))
	})

	t.Run("cancels a waiting purge when the annotation is removed", func(t *testing.T) {
		cr := binlogPurgeTestCluster(t)
		cr.SetAnnotations(nil)
		meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
			Type:   apiv1.ConditionBinlogPurgeInProgress,
			Status: metav1.ConditionTrue,
			Reason: apiv1.BinlogPurgeReasonWaitingForRestore,
		})
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, APIReader: cl, Scheme: cl.Scheme(), Recorder: record.NewFakeRecorder(10)}

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		cond := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonCanceled, cond.Reason)
	})
}
