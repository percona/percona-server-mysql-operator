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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
	"github.com/percona/percona-server-mysql-operator/pkg/version"
)

func TestReconcileReplicationReadOnlyPrimary(t *testing.T) {
	const (
		uuid        = "e87fc1a8-faf8-11f1-bd38-b2cec16ac337"
		primaryHost = "cluster1-mysql-0.cluster1-mysql.ns"
	)

	tests := map[string]struct {
		size         int32
		bootstrapped bool
		unknown      bool
		primary      func(*orchestrator.Instance)
		// inCluster changes the primary in the cluster list, read after api/master
		inCluster func(*orchestrator.Instance)
		// notInCluster leaves the primary out of the cluster list
		notInCluster bool
		// peerDiscover is orchestrator's answer to discovering a bootstrapped peer
		peerDiscover string
		writable     bool
	}{
		"primary bootstrapped":                   {size: 2, bootstrapped: true, writable: true},
		"primary waits for a crash-looping peer": {size: 2, writable: true},
		"primary is not up yet": {
			size:    2,
			primary: func(p *orchestrator.Instance) { p.IsLastCheckValid = false },
		},
		"primary marked for a takeover meanwhile": {
			size: 2, bootstrapped: true,
			inCluster: func(p *orchestrator.Instance) {
				p.IsDowntimed = true
				p.DowntimeReason = orchestrator.DowntimeReasonSwitchover
			},
		},
		"primary demoted meanwhile": {
			size: 2, bootstrapped: true,
			inCluster: func(p *orchestrator.Instance) {
				p.MasterKey = orchestrator.InstanceKey{Hostname: "cluster1-mysql-1.cluster1-mysql.ns", Port: 3306}
			},
		},
		"primary left the cluster meanwhile": {size: 2, bootstrapped: true, notInCluster: true},
		"bootstrapped peer refuses connections": {
			size:         2,
			peerDiscover: `{"Code":"ERROR","Message":"dial tcp 10.0.0.1:33062: connect: connection refused"}`,
			writable:     true,
		},
		"bootstrapped peer turns orchestrator away": {
			size:         2,
			peerDiscover: `{"Code":"ERROR","Message":"Unauthorized"}`,
		},
		"orchestrator does not know the cluster": {size: 2, unknown: true},
		"single node bootstrapped":               {size: 1, bootstrapped: true, writable: true},
		"single node still bootstrapping":        {size: 1},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &apiv1.PerconaServerMySQL{}
			cr.Name = "cluster1"
			cr.Namespace = "ns"
			cr.Spec.CRVersion = version.Version()
			cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
			cr.Spec.MySQL.Size = tt.size
			cr.Spec.Orchestrator.Enabled = true
			cr.Spec.Orchestrator.Size = 1

			sts := &appsv1.StatefulSet{}
			sts.Name = orchestrator.Name(cr)
			sts.Namespace = cr.Namespace
			sts.Status.ReadyReplicas = 1

			orcPod := readyPod("cluster1-orc-0", cr.Namespace)
			orcPod.Labels = orchestrator.MatchLabels(cr)

			objs := []client.Object{sts, &orcPod}
			primary := &orchestrator.Instance{
				Key:              orchestrator.InstanceKey{Hostname: primaryHost, Port: 3306},
				Alias:            "cluster1-mysql-0",
				ClusterName:      primaryHost + ":3306",
				ReadOnly:         true,
				IsLastCheckValid: true,
				ExecutedGtidSet:  uuid + ":1-10",
			}
			if tt.primary != nil {
				tt.primary(primary)
			}
			instances := []*orchestrator.Instance{primary}

			mysql0 := bootstrappedPod("cluster1-mysql-0")
			mysql0.Labels = mysql.MatchLabels(cr)
			mysql0.Status.ContainerStatuses[0].Started = new(tt.bootstrapped)
			objs = append(objs, &mysql0)

			if tt.size > 1 {
				mysql1 := bootstrappedPod("cluster1-mysql-1")
				mysql1.Labels = mysql.MatchLabels(cr)
				mysql1.Labels[naming.LabelMySQLPrimary] = "true"
				mysql1.Status.ContainerStatuses[0].Started = new(tt.peerDiscover != "")
				objs = append(objs, &mysql1)
				instances = append(instances, &orchestrator.Instance{
					Key:             orchestrator.InstanceKey{Hostname: "cluster1-mysql-1.cluster1-mysql.ns", Port: 3306},
					Alias:           "cluster1-mysql-1",
					ClusterName:     primary.ClusterName,
					MasterKey:       primary.Key,
					ReadOnly:        true,
					ExecutedGtidSet: uuid + ":1-5",
				})
			}

			toJSON := func(v any) string {
				b, err := json.Marshal(v)
				require.NoError(t, err)
				return string(b)
			}
			later := *primary
			if tt.inCluster != nil {
				tt.inCluster(&later)
			}
			clusterInstances := append([]*orchestrator.Instance{&later}, instances[1:]...)
			if tt.notInCluster {
				clusterInstances = instances[1:]
			}

			cliCmd := &fakeDiscoverClientCmd{stdoutByHost: map[string]string{
				"api/discover/":      tt.peerDiscover,
				"api/all-instances":  toJSON(instances),
				"api/cluster/":       toJSON(clusterInstances),
				"api/master/":        toJSON(primary),
				"api/audit-recovery": `[]`,
			}}
			if tt.unknown {
				cliCmd.stdoutByHost["api/all-instances"] = `[]`
				cliCmd.stdoutByHost["api/master/"] = `{"Code":"ERROR","Message":"Unable to determine cluster name"}`
			}

			cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()
			r := &PerconaServerMySQLReconciler{Client: cl, ClientCmd: cliCmd}

			require.NoError(t, r.reconcileReplication(t.Context(), cr))

			setWriteable := strings.Contains(strings.Join(cliCmd.commands, "\n"), "api/set-writeable/"+primaryHost+"/3306")
			assert.Equal(t, tt.writable, setWriteable)

			if !tt.writable {
				return
			}
			pods := &corev1.PodList{}
			require.NoError(t, cl.List(t.Context(), pods, client.MatchingLabels{naming.LabelMySQLPrimary: "true"}))
			require.Len(t, pods.Items, 1)
			assert.Equal(t, "cluster1-mysql-0", pods.Items[0].Name)
		})
	}
}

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

			mysqlPod := bootstrappedPod(mysql.PodName(cr, 0))
			mysqlPod.Namespace = cr.Namespace
			mysqlPod.Labels = mysql.MatchLabels(cr)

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
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(cr, orcSts, orcPod, &mysqlPod).WithStatusSubresource(orcSts).Build()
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
