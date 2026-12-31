package ps

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
)

type routeExec struct {
	answers map[string]string
	calls   []string
}

func (o *routeExec) Exec(_ context.Context, _ *corev1.Pod, _ string, cmd []string, _ io.Reader, stdout, _ io.Writer, _ bool) error {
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

			mysqlPod := &corev1.Pod{
				Name:      mysql.PodName(cr, 0),
				Namespace: cr.Namespace,
				Labels:    mysql.MatchLabels(cr),
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{{Name: mysql.AppName, Started: new(true)}},
				},
			}

			s := newScheme(t)
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(cr, orcSts, orcPod, mysqlPod).WithStatusSubresource(orcSts).Build()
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

func TestReconcileReplicationDiscovery(t *testing.T) {
	const (
		ok         = `{"Code":"OK","Message":"ok"}`
		noSuchHost = `{"Code":"ERROR","Message":"dial tcp: lookup test-cluster-mysql-2.test-cluster-mysql.test-ns: no such host"}`
		badConn    = `{"Code":"ERROR","Message":"driver: bad connection"}`
		discover0  = "discover/test-cluster-mysql-0.test-cluster-mysql.test-ns/3306"
		discover1  = "discover/test-cluster-mysql-1.test-cluster-mysql.test-ns/3306"
		forget2    = "forget/test-cluster-mysql-2/3306"
	)

	instance := func(alias string) *orchestrator.Instance {
		return &orchestrator.Instance{
			Key:              orchestrator.InstanceKey{Hostname: alias, Port: mysql.DefaultPort},
			Alias:            alias,
			ClusterName:      "test-cluster.test-ns",
			IsLastCheckValid: true,
		}
	}
	marshal := func(t *testing.T, v any) string {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return string(b)
	}
	topology := func(t *testing.T, aliases ...string) map[string]string {
		instances := make([]*orchestrator.Instance, 0, len(aliases))
		for _, alias := range aliases {
			instances = append(instances, instance(alias))
		}
		return map[string]string{
			"all-instances": marshal(t, instances),
			"master/":       marshal(t, instances[0]),
			"cluster/":      marshal(t, instances),
		}
	}

	tests := map[string]struct {
		size      int32
		pods      []string
		starting  []string
		answers   func(t *testing.T) map[string]string
		wantCalls []string
		wantErr   string
	}{
		"healthy cluster is discovered through the first pod only": {
			size: 2,
			pods: []string{"test-cluster-mysql-1", "test-cluster-mysql-0"},
			answers: func(t *testing.T) map[string]string {
				a := topology(t, "test-cluster-mysql-0", "test-cluster-mysql-1")
				a[discover0] = ok
				a[discover1] = ok
				return a
			},
			wantCalls: []string{discover0, "all-instances", "master/", "cluster/"},
		},
		"unreachable first pod falls through to the next": {
			size: 2,
			pods: []string{"test-cluster-mysql-0", "test-cluster-mysql-1"},
			answers: func(t *testing.T) map[string]string {
				a := topology(t, "test-cluster-mysql-0", "test-cluster-mysql-1")
				a[discover0] = badConn
				a[discover1] = ok
				return a
			},
			wantCalls: []string{discover0, discover1, "all-instances", "master/", "cluster/"},
		},
		"replica removed by a scale-down is forgotten": {
			size: 1,
			pods: []string{"test-cluster-mysql-0"},
			answers: func(t *testing.T) map[string]string {
				a := topology(t, "test-cluster-mysql-0", "test-cluster-mysql-2")
				a["discover/test-cluster-mysql/"] = noSuchHost
				a[discover0] = ok
				a[forget2] = ok
				return a
			},
			wantCalls: []string{discover0, "all-instances", "master/", "cluster/", forget2},
		},
		"pods that are not bootstrapped are not discovered": {
			size:     2,
			pods:     []string{"test-cluster-mysql-0"},
			starting: []string{"test-cluster-mysql-1"},
			answers: func(t *testing.T) map[string]string {
				a := topology(t, "test-cluster-mysql-0")
				a[discover0] = ok
				a[discover1] = ok
				return a
			},
			wantCalls: []string{discover0, "all-instances", "master/", "cluster/"},
		},
		"no bootstrapped pod skips the reconcile": {
			size:      1,
			starting:  []string{"test-cluster-mysql-0"},
			answers:   func(*testing.T) map[string]string { return map[string]string{} },
			wantCalls: nil,
		},
		"no pod answering skips the reconcile": {
			size: 2,
			pods: []string{"test-cluster-mysql-0", "test-cluster-mysql-1"},
			answers: func(*testing.T) map[string]string {
				return map[string]string{discover0: noSuchHost, discover1: noSuchHost}
			},
			wantCalls: []string{discover0, discover1},
		},
		"unknown discover error is returned": {
			size: 1,
			pods: []string{"test-cluster-mysql-0"},
			answers: func(*testing.T) map[string]string {
				return map[string]string{discover0: `{"Code":"ERROR","Message":"Cannot discover instance"}`}
			},
			wantCalls: []string{discover0},
			wantErr:   "failed to discover cluster: Cannot discover instance",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
			cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
			cr.Spec.MySQL.Size = tc.size
			cr.Spec.Orchestrator.Enabled = true
			cr.Spec.Orchestrator.Size = 1

			ready := []corev1.PodCondition{
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			}
			orcSts := orchestrator.StatefulSet(cr, "", "", "")
			orcSts.Status.ReadyReplicas = 1
			objs := []client.Object{cr, orcSts, &corev1.Pod{
				Name:      orchestrator.PodName(cr, 0),
				Namespace: cr.Namespace,
				Labels:    orchestrator.MatchLabels(cr),
				Status:    corev1.PodStatus{Phase: corev1.PodRunning, Conditions: ready},
			}}
			mysqlPod := func(name string, started bool) *corev1.Pod {
				return &corev1.Pod{
					Name:      name,
					Namespace: cr.Namespace,
					Labels:    mysql.MatchLabels(cr),
					Status: corev1.PodStatus{
						ContainerStatuses: []corev1.ContainerStatus{{Name: mysql.AppName, Started: new(started)}},
					},
				}
			}
			for _, name := range tc.pods {
				objs = append(objs, mysqlPod(name, true))
			}
			for _, name := range tc.starting {
				objs = append(objs, mysqlPod(name, false))
			}

			cmd := &routeExec{answers: tc.answers(t)}
			s := newScheme(t)
			r := &PerconaServerMySQLReconciler{
				Client:        fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(orcSts).Build(),
				Scheme:        s,
				ClientCmd:     cmd,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				Recorder:      record.NewFakeRecorder(10),
			}

			err := r.reconcileReplication(t.Context(), cr)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantCalls, cmd.calls)
		})
	}
}
