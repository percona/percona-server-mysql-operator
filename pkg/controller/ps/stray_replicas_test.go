package ps

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
)

func writablePrimary(alias string) *orchestrator.Instance {
	return &orchestrator.Instance{
		Key:              orchestrator.InstanceKey{Hostname: alias, Port: mysql.DefaultPort},
		Alias:            alias,
		IsLastCheckValid: true,
	}
}

func replicaOf(alias string, source *orchestrator.Instance) *orchestrator.Instance {
	i := fitReplica(alias)
	i.MasterKey = source.Key
	return i
}

func aliases(instances []*orchestrator.Instance) []string {
	var out []string
	for _, i := range instances {
		out = append(out, i.Alias)
	}
	return out
}

func TestStrayReplicas(t *testing.T) {
	primary := writablePrimary("c-mysql-2")
	mysql1 := replicaOf("c-mysql-1", primary)

	tests := map[string]struct {
		instances []*orchestrator.Instance
		want      []string
	}{
		"flat topology": {
			instances: []*orchestrator.Instance{primary, replicaOf("c-mysql-0", primary), mysql1},
		},
		"replica below another replica": {
			instances: []*orchestrator.Instance{primary, replicaOf("c-mysql-0", mysql1), mysql1},
			want:      []string{"c-mysql-0"},
		},
		"replica below a replica with stopped replication": {
			instances: func() []*orchestrator.Instance {
				broken := replicaOf("c-mysql-1", primary)
				broken.ReplicationSQLThreadRunning = false
				return []*orchestrator.Instance{primary, replicaOf("c-mysql-0", broken), broken}
			}(),
			want: []string{"c-mysql-0"},
		},
		"every replica below another replica": {
			instances: []*orchestrator.Instance{primary, mysql1, replicaOf("c-mysql-0", mysql1), replicaOf("c-mysql-3", mysql1)},
			want:      []string{"c-mysql-0", "c-mysql-3"},
		},
		"unreachable replica is left alone": {
			instances: func() []*orchestrator.Instance {
				unreachable := replicaOf("c-mysql-0", mysql1)
				unreachable.IsLastCheckValid = false
				return []*orchestrator.Instance{primary, unreachable, mysql1}
			}(),
		},
		"downtimed replica is left alone": {
			instances: func() []*orchestrator.Instance {
				downtimed := replicaOf("c-mysql-0", mysql1)
				downtimed.IsDowntimed = true
				return []*orchestrator.Instance{primary, downtimed, mysql1}
			}(),
		},
		"another instance without a source is left alone": {
			instances: []*orchestrator.Instance{primary, writablePrimary("c-mysql-0"), mysql1},
		},
		"no instances": {},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, aliases(strayReplicas(primary, tc.instances)))
		})
	}
}

func relocateRoute(replica, below string) string {
	return fmt.Sprintf("relocate/%s/%d/%s/%d", replica, mysql.DefaultPort, below, mysql.DefaultPort)
}

func TestRepointStrayReplicas(t *testing.T) {
	const ok = `{"Code":"OK","Message":"ok"}`

	primary := writablePrimary("c-mysql-2")
	mysql1 := replicaOf("c-mysql-1", primary)
	mysql0 := replicaOf("c-mysql-0", mysql1)
	mysql3 := replicaOf("c-mysql-3", mysql1)

	inSwitchover := writablePrimary("c-mysql-2")
	inSwitchover.ReadOnly, inSwitchover.IsDowntimed, inSwitchover.DowntimeReason = true, true, orchestrator.DowntimeReasonSwitchover
	readOnly := writablePrimary("c-mysql-2")
	readOnly.ReadOnly = true

	tests := map[string]struct {
		primary   *orchestrator.Instance
		instances []*orchestrator.Instance
		answers   map[string]string
		wantCalls []string
	}{
		"stray replica is moved below the primary": {
			primary:   primary,
			instances: []*orchestrator.Instance{primary, mysql0, mysql1},
			answers:   map[string]string{relocateRoute("c-mysql-0", "c-mysql-2"): ok},
			wantCalls: []string{relocateRoute("c-mysql-0", "c-mysql-2")},
		},
		"a failed move does not stop the next one": {
			primary:   primary,
			instances: []*orchestrator.Instance{primary, mysql0, mysql1, mysql3},
			answers: map[string]string{
				relocateRoute("c-mysql-0", "c-mysql-2"): `{"Code":"ERROR","Message":"c-mysql-0 cannot replicate from c-mysql-2"}`,
				relocateRoute("c-mysql-3", "c-mysql-2"): ok,
			},
			wantCalls: []string{relocateRoute("c-mysql-0", "c-mysql-2"), relocateRoute("c-mysql-3", "c-mysql-2")},
		},
		"flat topology makes no call": {
			primary:   primary,
			instances: []*orchestrator.Instance{primary, replicaOf("c-mysql-0", primary), mysql1},
		},
		"primary in a switchover keeps the replicas where orchestrator put them": {
			primary:   inSwitchover,
			instances: []*orchestrator.Instance{inSwitchover, mysql0, mysql1},
		},
		"read-only primary is not repaired around": {
			primary:   readOnly,
			instances: []*orchestrator.Instance{readOnly, mysql0, mysql1},
		},
		"primary missing from the instances": {
			primary:   primary,
			instances: []*orchestrator.Instance{mysql0, mysql1},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cmd := &routeExec{answers: tc.answers}
			r := &PerconaServerMySQLReconciler{ClientCmd: cmd}

			r.repointStrayReplicas(t.Context(), &corev1.Pod{Name: "c-orc-0"}, tc.primary, tc.instances)

			assert.ElementsMatch(t, tc.wantCalls, cmd.calls)
		})
	}
}

func TestReconcileReplicationRepointsStrayReplicas(t *testing.T) {
	cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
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

	primary := writablePrimary(mysql.PodName(cr, 2))
	mysql1 := replicaOf(mysql.PodName(cr, 1), primary)
	mysql1.ReplicationSQLThreadRunning = false
	mysql0 := replicaOf(mysql.PodName(cr, 0), mysql1)

	primaryResp, err := json.Marshal(primary)
	require.NoError(t, err)
	clusterResp, err := json.Marshal([]*orchestrator.Instance{primary, mysql0, mysql1})
	require.NoError(t, err)
	relocate := relocateRoute(mysql0.Alias, primary.Alias)
	cmd := &routeExec{answers: map[string]string{
		"discover/":     `{"Code":"OK","Message":"ok"}`,
		"all-instances": `[]`,
		"master/":       string(primaryResp),
		"cluster/":      string(clusterResp),
		relocate:        `{"Code":"OK","Message":"ok"}`,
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

	require.NoError(t, r.reconcileReplication(t.Context(), cr))
	assert.Contains(t, cmd.calls, relocate)
}
