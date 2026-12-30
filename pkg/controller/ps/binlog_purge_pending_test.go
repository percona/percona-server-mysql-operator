package ps

import (
	"slices"
	"strings"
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

func purgeClusterWithCondition(t *testing.T, reason string) *apiv1.PerconaServerMySQL {
	t.Helper()
	cr := binlogPurgeTestCluster(t)
	meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type:    apiv1.ConditionBinlogPurgeInProgress,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: "Purging binary logs up to binlog.000003 in job " + binlogserver.PurgeJobName(cr),
	})
	return cr
}

func purgeJob(cr *apiv1.PerconaServerMySQL, conditions ...batchv1.JobCondition) *batchv1.Job {
	job := binlogserver.PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "binlog.000003", "")
	job.Status.Conditions = conditions
	return job
}

func purgePod(cr *apiv1.PerconaServerMySQL, name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		Name:      name,
		Namespace: cr.Namespace,
		Labels:    binlogserver.PurgeJobLabels(cr),
		Status:    corev1.PodStatus{Phase: phase},
	}
}

func unschedulablePurgePod(cr *apiv1.PerconaServerMySQL, name string) *corev1.Pod {
	pod := purgePod(cr, name, corev1.PodPending)
	pod.Status.Conditions = []corev1.PodCondition{{
		Type:    corev1.PodScheduled,
		Status:  corev1.ConditionFalse,
		Reason:  corev1.PodReasonUnschedulable,
		Message: "0/3 nodes are available: 3 Insufficient memory.",
	}}
	return pod
}

func runningPurgePod(cr *apiv1.PerconaServerMySQL, name string) *corev1.Pod {
	pod := purgePod(cr, name, corev1.PodRunning)
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  binlogserver.PurgeContainerName,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	return pod
}

// terminatedPurgePod is a succeeded purge pod whose purge container
// terminated with the given termination message.
func terminatedPurgePod(cr *apiv1.PerconaServerMySQL, name, message string) *corev1.Pod {
	pod := purgePod(cr, name, corev1.PodSucceeded)
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  binlogserver.PurgeContainerName,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}},
	}}
	return pod
}

func purgeCondition(t *testing.T, cl client.Client, cr *apiv1.PerconaServerMySQL) (*metav1.Condition, map[string]string) {
	t.Helper()
	actual := new(apiv1.PerconaServerMySQL)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(cr), actual))
	return meta.FindStatusCondition(actual.Status.Conditions, apiv1.ConditionBinlogPurgeInProgress), actual.GetAnnotations()
}

// purgeEvents returns the events recorded by the reconciler since the last call.
func purgeEvents(r *PerconaServerMySQLReconciler) []string {
	recorder := r.Recorder.(*record.FakeRecorder)
	var events []string
	for {
		select {
		case e := <-recorder.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

// assertPurgeFinished asserts that the purge is finished: the condition is removed
// and the outcome is reported in an event, e.g. "Normal BinlogPurgeSucceeded".
func assertPurgeFinished(t *testing.T, r *PerconaServerMySQLReconciler, cl client.Client, cr *apiv1.PerconaServerMySQL, event, msg string) {
	t.Helper()
	cond, _ := purgeCondition(t, cl, cr)
	assert.Nil(t, cond, "the condition must be removed once the purge is finished")
	assert.False(t, cr.BinlogPurgeInProgress())
	events := purgeEvents(r)
	assert.True(t, slices.ContainsFunc(events, func(e string) bool {
		return strings.HasPrefix(e, event+" ") && strings.Contains(e, msg)
	}), "event %q with message %q not found in %v", event, msg, events)
}

// assertPurgeFailed asserts that the purge failed: the condition is False with
// the failure reason and the generation of the cluster, and the failure is
// reported in a Warning event.
func assertPurgeFailed(t *testing.T, r *PerconaServerMySQLReconciler, cl client.Client, cr *apiv1.PerconaServerMySQL, reason, event, msg string) {
	t.Helper()
	cond, _ := purgeCondition(t, cl, cr)
	require.NotNil(t, cond, "the condition must stay once the purge failed")
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, reason, cond.Reason)
	assert.Contains(t, cond.Message, msg)
	assert.Equal(t, cr.Generation, cond.ObservedGeneration)
	assert.False(t, cr.BinlogPurgeInProgress(), "a failed purge must not keep the binlog server stopped")
	events := purgeEvents(r)
	assert.True(t, slices.ContainsFunc(events, func(e string) bool {
		return strings.HasPrefix(e, "Warning "+event+" ") && strings.Contains(e, msg)
	}), "event %q with message %q not found in %v", event, msg, events)
}

func TestFinishBinlogPurgeCondition(t *testing.T) {
	cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonRunning)
	cr.Generation = 7
	r, cl := newPurgeReconciler(t, cr)

	// A failure is kept in the condition with the generation of the cluster.
	require.NoError(t, r.finishBinlogPurge(t.Context(), cr, nil, outcomeFailed, "binlog_server failed"))
	assertPurgeFailed(t, r, cl, cr, apiv1.BinlogPurgeReasonFailed, eventBinlogPurgeFailed, "binlog_server failed")
	cond, _ := purgeCondition(t, cl, cr)
	assert.Equal(t, int64(7), cond.ObservedGeneration)

	// The next successful purge removes it.
	require.NoError(t, r.finishBinlogPurge(t.Context(), cr, nil, outcomeSucceeded, "purged"))
	assertPurgeFinished(t, r, cl, cr, "Normal "+eventBinlogPurgeSucceeded, "purged")
}

func purgeJobExists(t *testing.T, cl client.Client, cr *apiv1.PerconaServerMySQL) bool {
	t.Helper()
	err := cl.Get(t.Context(), client.ObjectKey{Name: binlogserver.PurgeJobName(cr), Namespace: cr.Namespace}, new(batchv1.Job))
	if k8serrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

func newPurgeReconciler(t *testing.T, cr *apiv1.PerconaServerMySQL, objects ...client.Object) (*PerconaServerMySQLReconciler, client.Client) {
	t.Helper()
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(append(objects, cr)...).WithStatusSubresource(cr).Build()
	return &PerconaServerMySQLReconciler{Client: cl, APIReader: cl, Scheme: cl.Scheme(), Recorder: record.NewFakeRecorder(10)}, cl
}

func TestReconcileBinlogPurgePendingJob(t *testing.T) {
	toKey := naming.AnnotationPurgeBinlogsTo.String()

	t.Run("pending pod is reported with its reason", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonRunning)
		r, cl := newPurgeReconciler(t, cr, purgeJob(cr), unschedulablePurgePod(cr, "purge-1"))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		cond, _ := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonPending, cond.Reason)
		assert.Contains(t, cond.Message, "hasn't started")
		assert.Contains(t, cond.Message, "Unschedulable: 0/3 nodes are available")
		assert.Contains(t, cond.Message, "Remove the purge annotation to cancel")
		assert.True(t, cr.BinlogPurgeInProgress(), "binlog server must stay stopped")
	})

	t.Run("running pod is reported as running", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonRunning)
		r, cl := newPurgeReconciler(t, cr, purgeJob(cr), runningPurgePod(cr, "purge-1"))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		cond, _ := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
		assert.Contains(t, cond.Message, "pod purge-1 is running")
		assert.Contains(t, cond.Message, "See the job logs for progress")
	})

	t.Run("removing the annotation cancels a pending purge", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonPending)
		cr.SetAnnotations(nil)
		pod := unschedulablePurgePod(cr, "purge-1")
		r, cl := newPurgeReconciler(t, cr, purgeJob(cr), pod)

		// The Job is deleted.
		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, _ := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonCanceling, cond.Reason)
		assert.False(t, purgeJobExists(t, cl, cr))
		assert.True(t, cr.BinlogPurgeInProgress())

		// The binlog server stays stopped while the pod is still there.
		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, _ = purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonCanceling, cond.Reason)

		// Once the pod is gone, the purge is canceled.
		require.NoError(t, cl.Delete(t.Context(), pod))
		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		assertPurgeFinished(t, r, cl, cr, "Warning BinlogPurgeCanceled", "No binary logs were purged")
	})

	t.Run("removing the annotation doesn't interrupt a running purge", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonRunning)
		cr.SetAnnotations(nil)
		r, cl := newPurgeReconciler(t, cr, purgeJob(cr), runningPurgePod(cr, "purge-1"))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		assert.True(t, purgeJobExists(t, cl, cr))
		cond, _ := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
		assert.Contains(t, cond.Message, "a running purge is not interrupted")
	})

	t.Run("a purge that finished while canceling reports its result", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonCanceling)
		cr.SetAnnotations(nil)
		job := purgeJob(cr, batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue})
		r, cl := newPurgeReconciler(t, cr, job, terminatedPurgePod(cr, "purge-1",
			`{"status":"success","up_to":"binlog.000002","first":"binlog.000001","purged":2}`))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		assertPurgeFinished(t, r, cl, cr, "Normal BinlogPurgeSucceeded", "Purged 2 binary logs")
	})

	t.Run("a completed job without result is not reported as success", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonRunning)
		job := purgeJob(cr, batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue})
		r, cl := newPurgeReconciler(t, cr, job, terminatedPurgePod(cr, "purge-1", ""))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		assertPurgeFailed(t, r, cl, cr, apiv1.BinlogPurgeReasonResultUnknown, eventBinlogPurgeResultUnknown,
			"may have been purged fully or partially")
		_, annotations := purgeCondition(t, cl, cr)
		assert.NotContains(t, annotations, toKey, "the purge must not be triggered again")
	})

	t.Run("failed job waits for its pod to terminate", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonRunning)
		job := purgeJob(cr, batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonBackoffLimitExceeded})
		pod := runningPurgePod(cr, "purge-1")
		r, cl := newPurgeReconciler(t, cr, job, pod)

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, annotations := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
		assert.Contains(t, annotations, toKey)

		pod.Status.Phase = corev1.PodFailed
		require.NoError(t, cl.Status().Update(t.Context(), pod))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		assertPurgeFailed(t, r, cl, cr, apiv1.BinlogPurgeReasonFailed, eventBinlogPurgeFailed, "")
		_, annotations = purgeCondition(t, cl, cr)
		assert.NotContains(t, annotations, toKey)
	})

	t.Run("job deleted by the user cancels the purge once its pods are gone", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonRunning)
		cr.SetAnnotations(nil)
		pod := runningPurgePod(cr, "purge-1")
		r, cl := newPurgeReconciler(t, cr, pod)

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, _ := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)

		require.NoError(t, cl.Delete(t.Context(), pod))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		assertPurgeFinished(t, r, cl, cr, "Warning BinlogPurgeCanceled", "was deleted before it finished")
	})

	t.Run("job missing only in the cache is not treated as deleted", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonPending)
		cr.SetAnnotations(nil)
		r, cl := newPurgeReconciler(t, cr)
		r.APIReader = fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(purgeJob(cr)).Build()

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, _ := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonPending, cond.Reason)
	})

	t.Run("new job is not created while a pod of the deleted job runs", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonRunning)
		r, cl := newPurgeReconciler(t, cr, runningPurgePod(cr, "purge-1"))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		assert.False(t, purgeJobExists(t, cl, cr))
		cond, _ := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
	})

	t.Run("invalid replacement request waits for pods of the deleted job", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonRunning)
		cr.SetAnnotations(map[string]string{toKey: "../invalid"})
		pod := runningPurgePod(cr, "purge-1")
		r, cl := newPurgeReconciler(t, cr, pod)

		// The binlog server stays stopped while the old helper may still be purging.
		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, annotations := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
		assert.Contains(t, annotations, toKey)
		assert.True(t, cr.BinlogPurgeInProgress())
		assert.Empty(t, purgeEvents(r))

		// Once the pod is gone, the invalid request is reported.
		require.NoError(t, cl.Delete(t.Context(), pod))
		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		assertPurgeFailed(t, r, cl, cr, apiv1.BinlogPurgeReasonInvalidRequest, eventBinlogPurgeInvalidRequest, "invalid binary log name")
		_, annotations = purgeCondition(t, cl, cr)
		assert.NotContains(t, annotations, toKey)
	})
}

func TestBinlogPurgeJobState(t *testing.T) {
	waiting := func(name, reason, message string) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message},
		}}
	}
	cr := binlogPurgeTestCluster(t)

	tests := map[string]struct {
		pods    func() []corev1.Pod
		started bool
		detail  []string
	}{
		"no pods": {
			pods:   func() []corev1.Pod { return nil },
			detail: []string{"its pod is not created yet"},
		},
		"unschedulable": {
			pods:   func() []corev1.Pod { return []corev1.Pod{*unschedulablePurgePod(cr, "p")} },
			detail: []string{"pod p is Pending", "Unschedulable: 0/3 nodes are available"},
		},
		"init container image can't be pulled": {
			pods: func() []corev1.Pod {
				pod := purgePod(cr, "p", corev1.PodPending)
				pod.Status.InitContainerStatuses = []corev1.ContainerStatus{waiting("binlog-purger-init", "ImagePullBackOff", "Back-off pulling image")}
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{waiting(binlogserver.PurgeContainerName, "PodInitializing", "")}
				return []corev1.Pod{*pod}
			},
			detail: []string{"container binlog-purger-init: ImagePullBackOff: Back-off pulling image"},
		},
		"purge container image can't be pulled": {
			pods: func() []corev1.Pod {
				pod := purgePod(cr, "p", corev1.PodPending)
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{waiting(binlogserver.PurgeContainerName, "ErrImagePull", "not found")}
				return []corev1.Pod{*pod}
			},
			detail: []string{"container binlog-purger: ErrImagePull: not found"},
		},
		"purge container is being created": {
			pods: func() []corev1.Pod {
				pod := purgePod(cr, "p", corev1.PodPending)
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{waiting(binlogserver.PurgeContainerName, "ContainerCreating", "")}
				return []corev1.Pod{*pod}
			},
			started: true,
		},
		"purge container is running": {
			pods:    func() []corev1.Pod { return []corev1.Pod{*runningPurgePod(cr, "p")} },
			started: true,
			detail:  []string{"pod p is running"},
		},
		"previous pod ran the purge": {
			pods: func() []corev1.Pod {
				failed := purgePod(cr, "old", corev1.PodFailed)
				failed.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name:  binlogserver.PurgeContainerName,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
				}}
				return []corev1.Pod{*unschedulablePurgePod(cr, "new"), *failed}
			},
			started: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			state := binlogPurgeJobState(tt.pods())
			assert.Equal(t, tt.started, state.started)
			for _, s := range tt.detail {
				assert.Contains(t, state.detail, s)
			}
		})
	}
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
			r := &PerconaServerMySQLReconciler{Client: cl, APIReader: cl}

			running, err := r.binlogPurgePodsRunning(t.Context(), cr)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, running)
		})
	}
}
