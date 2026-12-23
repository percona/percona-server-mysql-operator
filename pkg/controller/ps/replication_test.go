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
