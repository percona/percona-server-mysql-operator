package ps

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
)

const incompatibleTablesMarker = `{"reason":"IncompatibleTables","message":"tables without a primary key or equivalent: app.t2"}`

var incompatibleTablesFailure = &mysql.BootstrapFailure{
	Reason:  mysql.BootstrapFailureIncompatibleTables,
	Message: "tables without a primary key or equivalent: app.t2",
}

func crashLoopingMySQLStatus(message string) corev1.ContainerStatus {
	return corev1.ContainerStatus{
		Name:    mysql.AppName,
		Started: new(false),
		State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"},
		},
		LastTerminationState: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Message: message},
		},
	}
}

func podWithStatuses(name string, statuses ...corev1.ContainerStatus) corev1.Pod {
	return corev1.Pod{
		Name:   name,
		Status: corev1.PodStatus{ContainerStatuses: statuses},
	}
}

func TestMySQLBootstrapFailure(t *testing.T) {
	tests := map[string]struct {
		pods        []corev1.Pod
		wantPod     string
		wantFailure *mysql.BootstrapFailure
	}{
		"no pods": {},
		"crash looping container with a marker": {
			pods:        []corev1.Pod{podWithStatuses("mysql-0", crashLoopingMySQLStatus(incompatibleTablesMarker))},
			wantPod:     "mysql-0",
			wantFailure: incompatibleTablesFailure,
		},
		"container restarted and not started yet keeps reporting the marker": {
			pods: []corev1.Pod{podWithStatuses("mysql-0", corev1.ContainerStatus{
				Name:                 mysql.AppName,
				Started:              new(false),
				State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				LastTerminationState: crashLoopingMySQLStatus(incompatibleTablesMarker).LastTerminationState,
			})},
			wantPod:     "mysql-0",
			wantFailure: incompatibleTablesFailure,
		},
		"container that just terminated with a marker": {
			pods: []corev1.Pod{podWithStatuses("mysql-0", corev1.ContainerStatus{
				Name: mysql.AppName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Message: incompatibleTablesMarker},
				},
			})},
			wantPod:     "mysql-0",
			wantFailure: incompatibleTablesFailure,
		},
		"latest termination without a marker hides an older one": {
			pods: []corev1.Pod{podWithStatuses("mysql-0", corev1.ContainerStatus{
				Name: mysql.AppName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: "connection refused"},
				},
				LastTerminationState: crashLoopingMySQLStatus(incompatibleTablesMarker).LastTerminationState,
			})},
		},
		"container started after an old failure": {
			pods: []corev1.Pod{podWithStatuses("mysql-0", corev1.ContainerStatus{
				Name:                 mysql.AppName,
				Started:              new(true),
				State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				LastTerminationState: crashLoopingMySQLStatus(incompatibleTablesMarker).LastTerminationState,
			})},
		},
		"termination message that is not a marker": {
			pods: []corev1.Pod{podWithStatuses("mysql-0", crashLoopingMySQLStatus("mysqld got signal 11"))},
		},
		"crash looping container without a termination message": {
			pods: []corev1.Pod{podWithStatuses("mysql-0", crashLoopingMySQLStatus(""))},
		},
		"container that never terminated": {
			pods: []corev1.Pod{podWithStatuses("mysql-0", corev1.ContainerStatus{
				Name:    mysql.AppName,
				Started: new(false),
				State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			})},
		},
		"marker on a sidecar container is ignored": {
			pods: []corev1.Pod{podWithStatuses("mysql-0", corev1.ContainerStatus{
				Name:                 "xtrabackup",
				Started:              new(false),
				LastTerminationState: crashLoopingMySQLStatus(incompatibleTablesMarker).LastTerminationState,
			})},
		},
		"lowest pod name wins when it is listed last": {
			pods: []corev1.Pod{
				podWithStatuses("mysql-2", crashLoopingMySQLStatus(`{"reason":"Other","message":"pod 2"}`)),
				podWithStatuses("mysql-1", crashLoopingMySQLStatus(incompatibleTablesMarker)),
				podWithStatuses("mysql-0", crashLoopingMySQLStatus("not a marker")),
			},
			wantPod:     "mysql-1",
			wantFailure: incompatibleTablesFailure,
		},
		"lowest pod name wins when it is listed first": {
			pods: []corev1.Pod{
				podWithStatuses("mysql-1", crashLoopingMySQLStatus(incompatibleTablesMarker)),
				podWithStatuses("mysql-2", crashLoopingMySQLStatus(`{"reason":"Other","message":"pod 2"}`)),
			},
			wantPod:     "mysql-1",
			wantFailure: incompatibleTablesFailure,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pod, failure := mysqlBootstrapFailure(tc.pods)
			assert.Equal(t, tc.wantPod, pod)
			assert.Equal(t, tc.wantFailure, failure)
		})
	}
}

func TestReconcileStatusBootstrapFailed(t *testing.T) {
	cr, err := readDefaultCR("ps-cluster1", "status-bootstrap-failed")
	require.NoError(t, err)
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
	cr.Spec.Proxy.HAProxy.Enabled = false
	cr.Spec.Proxy.Router.Enabled = false
	cr.Spec.UpdateStrategy = appsv1.OnDeleteStatefulSetStrategyType

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	bootstrapFailedCondition := metav1.Condition{
		Type:    apiv1.ConditionBootstrapFailed,
		Status:  metav1.ConditionTrue,
		Reason:  mysql.BootstrapFailureIncompatibleTables,
		Message: "pod " + mysql.PodName(cr, 0) + " failed to bootstrap: tables without a primary key or equivalent: app.t2",
	}

	mysqlPods := func(statuses ...corev1.ContainerStatus) []client.Object {
		pods := makeFakeReadyPods(cr, len(statuses), "mysql")
		for i, s := range statuses {
			pod := pods[i].(*corev1.Pod)
			pod.Status.Conditions = nil
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{s}
		}
		return pods
	}

	tests := map[string]struct {
		setup         func(cr *apiv1.PerconaServerMySQL)
		pods          []client.Object
		wantState     apiv1.StatefulAppState
		wantCondition *metav1.Condition
		wantEvent     bool
	}{
		"crash looping pod reports a bootstrap failure": {
			pods:          mysqlPods(crashLoopingMySQLStatus(incompatibleTablesMarker)),
			wantState:     apiv1.StateError,
			wantCondition: &bootstrapFailedCondition,
			wantEvent:     true,
		},
		"failure already reported does not emit another event": {
			setup: func(cr *apiv1.PerconaServerMySQL) {
				cr.Status.State = apiv1.StateError
				meta.SetStatusCondition(&cr.Status.Conditions, bootstrapFailedCondition)
			},
			pods:          mysqlPods(crashLoopingMySQLStatus(incompatibleTablesMarker)),
			wantState:     apiv1.StateError,
			wantCondition: &bootstrapFailedCondition,
		},
		"crash looping pod without a marker": {
			pods:      mysqlPods(crashLoopingMySQLStatus("mysqld got signal 11")),
			wantState: apiv1.StateInitializing,
		},
		"condition is removed once no pod reports a failure": {
			setup: func(cr *apiv1.PerconaServerMySQL) {
				cr.Status.State = apiv1.StateError
				meta.SetStatusCondition(&cr.Status.Conditions, bootstrapFailedCondition)
			},
			pods: mysqlPods(corev1.ContainerStatus{
				Name:                 mysql.AppName,
				Started:              new(true),
				State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				LastTerminationState: crashLoopingMySQLStatus(incompatibleTablesMarker).LastTerminationState,
			}),
			wantState: apiv1.StateInitializing,
		},
		"condition is removed once the cluster is no longer group replication": {
			setup: func(cr *apiv1.PerconaServerMySQL) {
				cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
				cr.Status.ClusterType = apiv1.ClusterTypeAsync
				cr.Spec.Orchestrator.Enabled = false
				cr.Status.State = apiv1.StateError
				meta.SetStatusCondition(&cr.Status.Conditions, bootstrapFailedCondition)
			},
			pods:      mysqlPods(crashLoopingMySQLStatus(incompatibleTablesMarker)),
			wantState: apiv1.StateInitializing,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := cr.DeepCopy()
			if tc.setup != nil {
				tc.setup(cr)
			}

			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(cr).
				WithStatusSubresource(cr).
				WithObjects(tc.pods...).
				WithStatusSubresource(tc.pods...).
				Build()
			recorder := record.NewFakeRecorder(10)
			r := &PerconaServerMySQLReconciler{
				Client:        cl,
				Scheme:        scheme,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				ClientCmd:     &fakeClient{},
				Recorder:      recorder,
			}

			require.NoError(t, r.reconcileCRStatus(t.Context(), cr, nil))
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))

			assert.Equal(t, tc.wantState, cr.Status.State)

			got := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionBootstrapFailed)
			if tc.wantCondition == nil {
				assert.Nil(t, got)
			} else {
				require.NotNil(t, got)
				assert.Equal(t, tc.wantCondition.Status, got.Status)
				assert.Equal(t, tc.wantCondition.Reason, got.Reason)
				assert.Equal(t, tc.wantCondition.Message, got.Message)
				assert.Equal(t, cr.Generation, got.ObservedGeneration)
			}

			close(recorder.Events)
			var bootstrapEvents []string
			for e := range recorder.Events {
				if strings.HasPrefix(e, "Warning "+apiv1.ConditionBootstrapFailed+" ") {
					bootstrapEvents = append(bootstrapEvents, e)
				}
			}
			if tc.wantEvent {
				assert.Equal(t, []string{"Warning BootstrapFailed " + bootstrapFailedCondition.Message}, bootstrapEvents)
			} else {
				assert.Empty(t, bootstrapEvents)
			}
		})
	}
}
