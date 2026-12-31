package ps

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
)

type routeExec struct {
	answers map[string]string
	calls   []string
	urls    []string
}

func (o *routeExec) Exec(_ context.Context, _ *corev1.Pod, _ string, cmd []string, _ io.Reader, stdout, _ io.Writer, _ bool) error {
	o.urls = append(o.urls, cmd[2])
	for route, body := range o.answers {
		if strings.Contains(cmd[2], "localhost:3000/api/"+route) {
			o.calls = append(o.calls, route)
			_, err := io.WriteString(stdout, body)
			return err
		}
	}
	o.calls = append(o.calls, "unexpected: "+cmd[2])
	return nil
}

func (*routeExec) REST() restclient.Interface { return nil }
func (*routeExec) Config() *restclient.Config { return nil }

func TestReconcileReplicationSingletonWritable(t *testing.T) {
	tests := map[string]struct {
		downtimeReason string
		wantWritable   bool
	}{
		"read-only primary is made writable": {
			wantWritable: true,
		},
		"primary in an unresolved switchover stays read-only": {
			downtimeReason: orchestrator.DowntimeReasonSwitchover,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
			cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
			cr.Spec.MySQL.Size = 1
			cr.Spec.Orchestrator.Enabled = true
			cr.Spec.Orchestrator.Size = 1

			orcSts := orchestrator.StatefulSet(cr, "", "", "")
			orcSts.Status.ReadyReplicas = 1
			orcPod := &corev1.Pod{
				Name:      orchestrator.PodName(cr, 0),
				Namespace: cr.Namespace,
				Labels:    orchestrator.MatchLabels(cr),
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}, {Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}

			primary, err := json.Marshal(orchestrator.Instance{
				Key:              orchestrator.InstanceKey{Hostname: mysql.PodName(cr, 0), Port: mysql.DefaultPort},
				Alias:            mysql.PodName(cr, 0),
				ReadOnly:         true,
				IsLastCheckValid: true,
				IsDowntimed:      tc.downtimeReason != "",
				DowntimeOwner:    orchestrator.DowntimeOwner,
				DowntimeReason:   tc.downtimeReason,
			})
			require.NoError(t, err)
			cmd := &routeExec{answers: map[string]string{
				"discover/":      `{"Code":"OK","Message":"ok"}`,
				"all-instances":  `[]`,
				"master/":        string(primary),
				"set-writeable/": `{"Code":"OK","Message":"ok"}`,
				"cluster/":       `[]`,
			}}

			s := newScheme(t)
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(cr, orcSts, orcPod).WithStatusSubresource(orcSts).Build()
			r := &PerconaServerMySQLReconciler{
				Client:        cli,
				Scheme:        s,
				ClientCmd:     cmd,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				Recorder:      record.NewFakeRecorder(10),
			}

			_ = r.reconcileReplication(t.Context(), cr)

			assert.Equal(t, tc.wantWritable, slices.Contains(cmd.calls, "set-writeable/"), cmd.calls)
		})
	}
}

func TestReconcileReplicationFrozenPrimary(t *testing.T) {
	tests := map[string]struct {
		candidateSQLRunning bool
		downtimeReason      string
		undiscoveredPod     bool
		wantWritable        bool
	}{
		"primary left read-only by a failed takeover is made writable": {
			wantWritable: true,
		},
		"primary with a replicating replica is left to orchestrator": {
			candidateSQLRunning: true,
		},
		"primary in an unresolved switchover stays read-only": {
			downtimeReason: orchestrator.DowntimeReasonSwitchover,
		},
		"started pod orchestrator has not discovered keeps the primary read-only": {
			undiscoveredPod: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
			cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
			cr.Spec.MySQL.Size = 2
			cr.Spec.Orchestrator.Enabled = true
			cr.Spec.Orchestrator.Size = 1

			orcSts := orchestrator.StatefulSet(cr, "", "", "")
			orcSts.Status.ReadyReplicas = 1
			orcPod := &corev1.Pod{
				Name:      orchestrator.PodName(cr, 0),
				Namespace: cr.Namespace,
				Labels:    orchestrator.MatchLabels(cr),
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}, {Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}

			key := func(i int) orchestrator.InstanceKey {
				return orchestrator.InstanceKey{Hostname: mysql.PodName(cr, i), Port: mysql.DefaultPort}
			}
			const uuid = "ed4f18b1-0502-11f2-af59-4aeead8ab43d"
			primary := &orchestrator.Instance{
				Key: key(2), Alias: mysql.PodName(cr, 2), ReadOnly: true, IsLastCheckValid: true,
				IsDowntimed: tc.downtimeReason != "", DowntimeOwner: orchestrator.DowntimeOwner, DowntimeReason: tc.downtimeReason,
				ExecutedGtidSet: uuid + ":1-372",
			}
			candidate := &orchestrator.Instance{
				Key: key(0), Alias: mysql.PodName(cr, 0), ReadOnly: true, IsLastCheckValid: true, MasterKey: key(2),
				ReplicationIOThreadRunning: true, ReplicationSQLThreadRunning: tc.candidateSQLRunning,
				ExecutedGtidSet: uuid + ":1-368",
			}
			sibling := &orchestrator.Instance{
				Key: key(1), Alias: mysql.PodName(cr, 1), ReadOnly: true, IsLastCheckValid: true, MasterKey: key(0),
				ReplicationIOThreadRunning: true, ReplicationSQLThreadRunning: true,
				ExecutedGtidSet: uuid + ":1-368",
			}
			instances := []*orchestrator.Instance{primary, candidate, sibling}

			marshal := func(v any) string {
				b, err := json.Marshal(v)
				require.NoError(t, err)
				return string(b)
			}
			cmd := &routeExec{answers: map[string]string{
				"discover/":      `{"Code":"OK","Message":"ok"}`,
				"all-instances":  marshal(instances),
				"master/":        marshal(primary),
				"set-writeable/": `{"Code":"OK","Message":"ok"}`,
				"cluster/":       marshal(instances),
			}}

			objs := []client.Object{cr, orcSts, orcPod}
			podCount := 3
			if tc.undiscoveredPod {
				podCount = 4
			}
			for i := range podCount {
				objs = append(objs, &corev1.Pod{
					Name:      mysql.PodName(cr, i),
					Namespace: cr.Namespace,
					Labels:    mysql.MatchLabels(cr),
					Status: corev1.PodStatus{
						ContainerStatuses: []corev1.ContainerStatus{{Name: mysql.AppName, Started: new(true)}},
					},
				})
			}

			s := newScheme(t)
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(orcSts).Build()
			r := &PerconaServerMySQLReconciler{
				Client:        cli,
				Scheme:        s,
				ClientCmd:     cmd,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				Recorder:      record.NewFakeRecorder(10),
			}

			require.NoError(t, r.reconcileReplication(t.Context(), cr))

			assert.Equal(t, tc.wantWritable, slices.Contains(cmd.calls, "set-writeable/"), cmd.calls)
		})
	}
}

func TestReconcileReplicationForgetsRemovedInstances(t *testing.T) {
	tests := map[string]struct {
		size       int32
		podIndexes []int
		wantForget []string
	}{
		"scale-down forgets the instance whose pod is gone": {
			size:       2,
			podIndexes: []int{0, 1},
			wantForget: []string{"test-cluster-mysql-2"},
		},
		"a pod missing while it restarts is kept": {
			size:       3,
			podIndexes: []int{0, 1},
		},
		"a scale-down still terminating its pod forgets nothing yet": {
			size:       2,
			podIndexes: []int{0, 1, 2},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
			cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
			cr.Spec.MySQL.Size = tc.size
			cr.Spec.Orchestrator.Enabled = true
			cr.Spec.Orchestrator.Size = 1

			key := func(i int) orchestrator.InstanceKey {
				return orchestrator.InstanceKey{Hostname: mysql.PodName(cr, i), Port: mysql.DefaultPort}
			}
			primary := &orchestrator.Instance{Key: key(0), Alias: mysql.PodName(cr, 0), IsLastCheckValid: true}
			instances := []*orchestrator.Instance{primary}
			for i := 1; i < 3; i++ {
				instances = append(instances, &orchestrator.Instance{
					Key: key(i), Alias: mysql.PodName(cr, i), ReadOnly: true, IsLastCheckValid: true, MasterKey: key(0),
					ReplicationIOThreadRunning: true, ReplicationSQLThreadRunning: true,
				})
			}

			marshal := func(v any) string {
				b, err := json.Marshal(v)
				require.NoError(t, err)
				return string(b)
			}
			cmd := &routeExec{answers: map[string]string{
				"discover/":     `{"Code":"OK","Message":"ok"}`,
				"all-instances": marshal(instances),
				"master/":       marshal(primary),
				"cluster/":      marshal(instances),
				"forget/":       `{"Code":"OK","Message":"ok"}`,
			}}

			objs := []client.Object{cr, readyOrcPod(cr, 0)}
			for _, i := range tc.podIndexes {
				objs = append(objs, &corev1.Pod{
					Name:      mysql.PodName(cr, i),
					Namespace: cr.Namespace,
					Labels:    mysql.MatchLabels(cr),
					Status: corev1.PodStatus{
						ContainerStatuses: []corev1.ContainerStatus{{Name: mysql.AppName, Started: new(true)}},
					},
				})
			}

			s := newScheme(t)
			r := &PerconaServerMySQLReconciler{
				Client:        fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(),
				Scheme:        s,
				ClientCmd:     cmd,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				Recorder:      record.NewFakeRecorder(10),
			}

			require.NoError(t, r.reconcileReplication(t.Context(), cr))

			var forgot []string
			for _, u := range cmd.urls {
				if _, rest, ok := strings.Cut(u, "localhost:3000/api/forget/"); ok {
					host, _, _ := strings.Cut(rest, "/")
					forgot = append(forgot, host)
				}
			}
			assert.Equal(t, tc.wantForget, forgot, cmd.urls)
		})
	}
}

func TestReconcileReplicationOrchestratorPod(t *testing.T) {
	errList := errors.New("list failed")

	tests := map[string]struct {
		objs    func(cr *apiv1.PerconaServerMySQL) []client.Object
		listErr error
		wantErr error
	}{
		"no ready orchestrator pod waits for the next reconcile": {
			objs: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				pod := readyOrcPod(cr, 0)
				pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
				return []client.Object{cr, pod}
			},
		},
		"no orchestrator pod at all waits for the next reconcile": {
			objs: func(cr *apiv1.PerconaServerMySQL) []client.Object { return []client.Object{cr} },
		},
		"listing pods fails": {
			objs:    func(cr *apiv1.PerconaServerMySQL) []client.Object { return []client.Object{cr} },
			listErr: errList,
			wantErr: errList,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
			cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
			cr.Spec.Orchestrator.Enabled = true
			cr.Spec.Orchestrator.Size = 1

			s := newScheme(t)
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(tc.objs(cr)...).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.PodList); ok && tc.listErr != nil {
						return tc.listErr
					}
					return c.List(ctx, list, opts...)
				},
			}).Build()
			cmd := &routeExec{}
			r := &PerconaServerMySQLReconciler{
				Client:        cli,
				Scheme:        s,
				ClientCmd:     cmd,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				Recorder:      record.NewFakeRecorder(10),
			}

			err := r.reconcileAsyncReplication(t.Context(), cr)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Empty(t, cmd.calls)
		})
	}
}
