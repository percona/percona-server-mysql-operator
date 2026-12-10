package ps

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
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

func runningBinlogPurgeCluster(t *testing.T) *apiv1.PerconaServerMySQL {
	t.Helper()
	cr := binlogPurgeTestCluster(t)
	meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type:    apiv1.ConditionBinlogsPurged,
		Status:  metav1.ConditionUnknown,
		Reason:  apiv1.BinlogPurgeReasonRunning,
		Message: "Purging binary logs up to binlog.000003 in job " + binlogserver.PurgeJobName(cr),
	})
	return cr
}

func purgePod(cr *apiv1.PerconaServerMySQL, name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		Name:      name,
		Namespace: cr.Namespace,
		Labels:    binlogserver.PurgeJobLabels(cr),
		Status:    corev1.PodStatus{Phase: phase},
	}
}

func deadlineExceededPurgeJob(cr *apiv1.PerconaServerMySQL) *batchv1.Job {
	job := binlogserver.PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "binlog.000003", "", 0)
	job.Status.Conditions = []batchv1.JobCondition{{
		Type:   batchv1.JobFailed,
		Status: corev1.ConditionTrue,
		Reason: batchv1.JobReasonDeadlineExceeded,
	}}
	return job
}

func getPurgeCondition(t *testing.T, cl client.Client, cr *apiv1.PerconaServerMySQL) (*metav1.Condition, map[string]string) {
	t.Helper()
	actual := new(apiv1.PerconaServerMySQL)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(cr), actual))
	return meta.FindStatusCondition(actual.Status.Conditions, apiv1.ConditionBinlogsPurged), actual.GetAnnotations()
}

func TestReconcileBinlogPurgeJobLifecycle(t *testing.T) {
	upToKey := naming.AnnotationPurgeBinlogsUpTo.String()

	t.Run("deadline exceeded waits for the purge pod to terminate", func(t *testing.T) {
		cr := runningBinlogPurgeCluster(t)
		pod := purgePod(cr, "purge-1", corev1.PodRunning)
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(cr, deadlineExceededPurgeJob(cr), pod).WithStatusSubresource(cr).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, Scheme: cl.Scheme(), Recorder: record.NewFakeRecorder(10)}

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, annotations := getPurgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
		assert.True(t, cr.BinlogPurgeInProgress(), "binlog server must stay stopped")
		assert.Contains(t, annotations, upToKey)

		pod.Status.Phase = corev1.PodFailed
		require.NoError(t, cl.Status().Update(t.Context(), pod))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, annotations = getPurgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonDeadlineExceeded, cond.Reason)
		assert.False(t, cr.BinlogPurgeInProgress())
		assert.NotContains(t, annotations, upToKey)
	})

	t.Run("deleted job cancels the purge once its pods are gone", func(t *testing.T) {
		cr := runningBinlogPurgeCluster(t)
		cr.SetAnnotations(nil)
		pod := purgePod(cr, "purge-1", corev1.PodRunning)
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(cr, pod).WithStatusSubresource(cr).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, Scheme: cl.Scheme(), Recorder: record.NewFakeRecorder(10)}

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, _ := getPurgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)

		require.NoError(t, cl.Delete(t.Context(), pod))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, _ = getPurgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonCanceled, cond.Reason)
		assert.Contains(t, cond.Message, "was deleted before it finished")
	})

	t.Run("job missing only in the cache is not treated as deleted", func(t *testing.T) {
		cr := runningBinlogPurgeCluster(t)
		cr.SetAnnotations(nil)
		cached := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build()
		api := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(binlogserver.PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "binlog.000003", "", 0)).Build()
		r := &PerconaServerMySQLReconciler{Client: cached, APIReader: api, Scheme: cached.Scheme(), Recorder: record.NewFakeRecorder(10)}

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, _ := getPurgeCondition(t, cached, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
	})

	t.Run("new job is not created while a pod of the deleted job runs", func(t *testing.T) {
		cr := runningBinlogPurgeCluster(t)
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(cr, purgePod(cr, "purge-1", corev1.PodRunning)).WithStatusSubresource(cr).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, Scheme: cl.Scheme(), Recorder: record.NewFakeRecorder(10)}

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		err := cl.Get(t.Context(), client.ObjectKey{Name: binlogserver.PurgeJobName(cr), Namespace: cr.Namespace}, new(batchv1.Job))
		assert.True(t, k8serrors.IsNotFound(err), "purge job must not be created: %v", err)
		cond, _ := getPurgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
	})
}

func TestBinlogPurgePodsRunning(t *testing.T) {
	tests := map[string]struct {
		pods     func(cr *apiv1.PerconaServerMySQL) []client.Object
		expected bool
	}{
		"no pods": {
			pods: func(*apiv1.PerconaServerMySQL) []client.Object { return nil },
		},
		"finished pods": {
			pods: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{purgePod(cr, "a", corev1.PodSucceeded), purgePod(cr, "b", corev1.PodFailed)}
			},
		},
		"pending pod": {
			pods: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{purgePod(cr, "a", corev1.PodPending)}
			},
			expected: true,
		},
		"running pod": {
			pods: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{purgePod(cr, "a", corev1.PodSucceeded), purgePod(cr, "b", corev1.PodRunning)}
			},
			expected: true,
		},
		"unrelated pod": {
			pods: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{&corev1.Pod{Name: "other", Namespace: cr.Namespace, Status: corev1.PodStatus{Phase: corev1.PodRunning}}}
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := binlogPurgeTestCluster(t)
			cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(tt.pods(cr)...).Build()
			r := &PerconaServerMySQLReconciler{Client: cl}

			running, err := r.binlogPurgePodsRunning(t.Context(), cr)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, running)
		})
	}
}
