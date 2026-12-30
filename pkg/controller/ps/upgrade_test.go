package ps

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	utilexec "k8s.io/client-go/util/exec"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
	"github.com/percona/percona-server-mysql-operator/pkg/controller/psrestore"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
	"github.com/percona/percona-server-mysql-operator/pkg/version"
)

func readDefaultCRForUpgrade(name, namespace string) *apiv1.PerconaServerMySQL {
	cr := &apiv1.PerconaServerMySQL{
		Name:      name,
		Namespace: namespace,
		Spec: apiv1.PerconaServerMySQLSpec{
			CRVersion: version.Version(),
			MySQL: apiv1.MySQLSpec{
				ClusterType: apiv1.ClusterTypeGR,
				PodSpec: apiv1.PodSpec{
					Size: 3,
				},
			},
		},
	}
	return cr
}

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, apiv1.AddToScheme(s))
	return s
}

func readyPod(name, namespace string) corev1.Pod {
	return corev1.Pod{
		Name:      name,
		Namespace: namespace,
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.ContainersReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
}

func notReadyPod(name, namespace string) corev1.Pod {
	return corev1.Pod{
		Name:      name,
		Namespace: namespace,
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
		},
	}
}

const (
	oldRev = "rev-1"
	newRev = "rev-2"
)

func newRevisionPod(name, namespace, revision string, selector map[string]string) *corev1.Pod {
	pod := readyPod(name, namespace)
	pod.Labels = map[string]string{controllerRevisionHash: revision}
	maps.Copy(pod.Labels, selector)
	return &pod
}

func TestIsBackupRunning(t *testing.T) {
	tests := map[string]struct {
		state  apiv1.BackupState
		active bool
	}{
		"starting backup is active": {
			state:  apiv1.BackupStarting,
			active: true,
		},
		"running backup is active": {
			state:  apiv1.BackupRunning,
			active: true,
		},
		"suspended backup is active": {
			state:  apiv1.BackupSuspended,
			active: true,
		},
		"succeeded backup is not active": {
			state: apiv1.BackupSucceeded,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := readDefaultCRForUpgrade("cluster1", "test-ns")
			backup := &apiv1.PerconaServerMySQLBackup{
				Name: "backup", Namespace: cluster.Namespace,
				Spec:   apiv1.PerconaServerMySQLBackupSpec{ClusterName: cluster.Name},
				Status: apiv1.PerconaServerMySQLBackupStatus{State: tt.state},
			}
			r := PerconaServerMySQLReconciler{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(backup).Build()}

			active, err := r.isBackupRunning(t.Context(), cluster)

			require.NoError(t, err)
			assert.Equal(t, tt.active, active)
		})
	}
}

func TestSelectPrimaryCandidate(t *testing.T) {
	now := metav1.Now()

	tests := []struct {
		name      string
		pods      []corev1.Pod
		wantName  string
		wantError bool
	}{
		{
			name:     "single ready pod",
			pods:     []corev1.Pod{readyPod("pod-0", "ns")},
			wantName: "pod-0",
		},
		{
			name: "first not ready, second ready",
			pods: []corev1.Pod{
				notReadyPod("pod-0", "ns"),
				readyPod("pod-1", "ns"),
			},
			wantName: "pod-1",
		},
		{
			name:      "no pods",
			pods:      []corev1.Pod{},
			wantError: true,
		},
		{
			name: "all not ready",
			pods: []corev1.Pod{
				notReadyPod("pod-0", "ns"),
				notReadyPod("pod-1", "ns"),
			},
			wantError: true,
		},
		{
			name: "pod being deleted",
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "pod-0",
						Namespace:         "ns",
						DeletionTimestamp: &now,
						Finalizers:        []string{"test"}, // required for DeletionTimestamp to be set
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
						},
					},
				},
			},
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectPrimaryCandidate(tt.pods)
			if tt.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantName, got.Name)
		})
	}
}

func TestStsChanged(t *testing.T) {
	makePod := func(revision string) corev1.Pod {
		labels := map[string]string{}
		if revision != "" {
			labels["controller-revision-hash"] = revision
		}
		return corev1.Pod{
			Labels: labels,
		}
	}

	tests := []struct {
		name string
		sts  *appsv1.StatefulSet
		pods []corev1.Pod
		want bool
	}{
		{
			name: "all pods match revision",
			sts:  &appsv1.StatefulSet{Status: appsv1.StatefulSetStatus{UpdateRevision: "rev-2"}},
			pods: []corev1.Pod{makePod("rev-2"), makePod("rev-2")},
			want: false,
		},
		{
			name: "one pod differs",
			sts:  &appsv1.StatefulSet{Status: appsv1.StatefulSetStatus{UpdateRevision: "rev-2"}},
			pods: []corev1.Pod{makePod("rev-1"), makePod("rev-2")},
			want: true,
		},
		{
			name: "no pods",
			sts:  &appsv1.StatefulSet{Status: appsv1.StatefulSetStatus{UpdateRevision: "rev-2"}},
			pods: []corev1.Pod{},
			want: false,
		},
		{
			name: "pod missing label",
			sts:  &appsv1.StatefulSet{Status: appsv1.StatefulSetStatus{UpdateRevision: "rev-2"}},
			pods: []corev1.Pod{makePod("")},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := stsChanged(tt.sts, tt.pods)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDeleteOutdatedStuckPods(t *testing.T) {
	s := newScheme(t)

	newPod := func(revision string, phase corev1.PodPhase, isCrashLoopBackOff bool) corev1.Pod {
		pod := corev1.Pod{
			Name:      "mysql-0",
			Namespace: "test-ns",
			Labels: map[string]string{
				controllerRevisionHash: revision,
			},
			Status: corev1.PodStatus{Phase: phase},
		}
		if isCrashLoopBackOff {
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{Reason: crashLoopBackOffReason},
				},
			}}
		}
		return pod
	}

	terminatingPod := newPod("rev-1", corev1.PodPending, false)
	terminatingPod.DeletionTimestamp = new(metav1.Now())
	terminatingPod.Finalizers = []string{"test"}

	tests := []struct {
		name           string
		pod            corev1.Pod
		updateRevision string
		wantDeleted    bool
	}{
		{
			name:           "empty update revision",
			pod:            newPod("rev-1", corev1.PodPending, false),
			updateRevision: "",
			wantDeleted:    false,
		},
		{
			name:           "outdated pending pod",
			pod:            newPod("rev-1", corev1.PodPending, false),
			updateRevision: "rev-2",
			wantDeleted:    true,
		},
		{
			name:           "updated pending pod",
			pod:            newPod("rev-2", corev1.PodPending, false),
			updateRevision: "rev-2",
			wantDeleted:    false,
		},
		{
			name:           "outdated running pod",
			pod:            newPod("rev-1", corev1.PodRunning, false),
			updateRevision: "rev-2",
			wantDeleted:    false,
		},
		{
			name:           "outdated pod in CrashLoopBackOff",
			pod:            newPod("rev-1", corev1.PodRunning, true),
			updateRevision: "rev-2",
			wantDeleted:    true,
		},
		{
			name:           "updated pod in CrashLoopBackOff",
			pod:            newPod("rev-2", corev1.PodRunning, true),
			updateRevision: "rev-2",
			wantDeleted:    false,
		},
		{
			name:           "outdated pending pod already terminating",
			pod:            terminatingPod,
			updateRevision: "rev-2",
			wantDeleted:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := tt.pod.DeepCopy()
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(pod).Build()

			err := deleteOutdatedStuckPods(t.Context(), cli, []corev1.Pod{*pod}, tt.updateRevision)
			require.NoError(t, err)

			err = cli.Get(t.Context(), types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, &corev1.Pod{})
			if tt.wantDeleted {
				assert.True(t, k8serrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestSmartUpdateDeletesOutdatedPendingPod(t *testing.T) {
	cr := readDefaultCRForUpgrade("test-cluster", "test-ns")

	sts := &appsv1.StatefulSet{
		Name:      "mysql",
		Namespace: cr.Namespace,
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "mysql"},
			},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:       1,
			ReadyReplicas:  0,
			UpdateRevision: "rev-2",
		},
	}
	pod := &corev1.Pod{
		Name:      "mysql-0",
		Namespace: cr.Namespace,
		Labels: map[string]string{
			"app":                  "mysql",
			controllerRevisionHash: "rev-1",
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}

	cli := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(sts, pod).Build()
	r := &PerconaServerMySQLReconciler{Client: cli}

	require.NoError(t, r.smartUpdate(t.Context(), sts, cr))
	err := cli.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})
	assert.True(t, k8serrors.IsNotFound(err))
}

func TestSwitchOverGR(t *testing.T) {
	cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
	s := newScheme(t)

	primary := &corev1.Pod{
		Name: mysql.PodName(cr, 0), Namespace: cr.Namespace,
	}
	target := new(readyPod(mysql.PodName(cr, 1), cr.Namespace))

	operatorPassword := "test-pass"
	secret := &corev1.Secret{
		Name:      cr.InternalSecretName(),
		Namespace: cr.Namespace,
		Data: map[string][]byte{
			string(apiv1.UserOperator): []byte(operatorPassword),
		},
	}

	primaryFQDN := mysql.PodFQDN(cr, primary)
	targetFQDN := mysql.PodFQDN(cr, target)
	expectedURI := fmt.Sprintf("%s:%s@%s", apiv1.UserOperator, operatorPassword, primaryFQDN)
	expectedCmd := fmt.Sprintf("dba.getCluster('%s').setPrimaryInstance('%s')", cr.InnoDBClusterName(), targetFQDN)

	t.Run("success", func(t *testing.T) {
		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(secret).Build()
		fc := &fakeClient{
			disableCheck: false,
			scripts: []fakeClientScript{
				{
					cmd: []string{"mysqlsh", "--js", "--no-wizard", "--uri", expectedURI, "-e", expectedCmd},
				},
			},
		}
		r := &PerconaServerMySQLReconciler{Client: cli, Scheme: s, ClientCmd: fc}

		err := r.switchOverGR(t.Context(), cr, primary, target)
		require.NoError(t, err)
		assert.Equal(t, 1, fc.execCount)
	})

	t.Run("mysqlsh exec fails", func(t *testing.T) {
		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(secret).Build()
		fc := &fakeClient{
			disableCheck: true,
			scripts: []fakeClientScript{
				{err: fmt.Errorf("exec failed")},
			},
		}
		r := &PerconaServerMySQLReconciler{Client: cli, Scheme: s, ClientCmd: fc}

		err := r.switchOverGR(t.Context(), cr, primary, target)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "set primary instance")
	})
}

func orcURL(path string) []string {
	return []string{"sh", "-c", fmt.Sprintf(`curl -s -u "%s:$(cat %s/%s)" "localhost:3000/%s"`,
		apiv1.UserOrchestrator, orchestrator.CredsMountPath, apiv1.UserOrchestrator, path)}
}

var downtimeResp, _ = json.Marshal(map[string]string{"Code": "OK", "Message": "Downtime begun"})

// allInstancesScript answers ResolveCluster with nothing discovered, which
// leaves the lookups to the cluster hint.
var allInstancesScript = allInstancesScriptWith([]byte("[]"))

var raftLeaderResp, _ = json.Marshal(orchestrator.RaftStateLeader)

// raftLeaderScript answers the raft leader lookup of the only orchestrator pod.
var raftLeaderScript = fakeClientScript{cmd: orcURL("api/raft-state"), stdout: raftLeaderResp}

func fitReplica(alias string) *orchestrator.Instance {
	return &orchestrator.Instance{
		Key:                         orchestrator.InstanceKey{Hostname: alias, Port: mysql.DefaultPort},
		Alias:                       alias,
		IsLastCheckValid:            true,
		ReplicationIOThreadRunning:  true,
		ReplicationSQLThreadRunning: true,
		ReplicationLagSeconds:       sql.NullInt64{Valid: true},
	}
}

func fitClusterResp(aliases ...string) []byte {
	instances := make([]*orchestrator.Instance, 0, len(aliases))
	for _, a := range aliases {
		instances = append(instances, fitReplica(a))
	}
	b, _ := json.Marshal(instances)
	return b
}

func fitClusterScript(cr *apiv1.PerconaServerMySQL, aliases ...string) fakeClientScript {
	return fakeClientScript{cmd: orcURL("api/cluster/" + cr.ClusterHint()), stdout: fitClusterResp(aliases...)}
}

func allInstancesScriptWith(instances []byte) fakeClientScript {
	return fakeClientScript{cmd: orcURL("api/all-instances"), stdout: instances}
}

func TestSwitchOverAsync(t *testing.T) {
	cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
	s := newScheme(t)

	target := new(readyPod(mysql.PodName(cr, 1), cr.Namespace))
	primary := &corev1.Pod{
		Name: mysql.PodName(cr, 0), Namespace: cr.Namespace,
	}

	makeOrcPod := func(ready bool) *corev1.Pod {
		pod := &corev1.Pod{
			Name:      orchestrator.PodName(cr, 0),
			Namespace: cr.Namespace,
			Labels:    orchestrator.MatchLabels(cr),
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		}
		if ready {
			pod.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			}
		}
		return pod
	}

	// EnsureNodeIsPrimary first calls ClusterPrimary which does:
	//   curl localhost:3000/api/master/<clusterHint>
	// If primary.Alias != target, it then calls:
	//   curl localhost:3000/api/graceful-master-takeover-auto/<clusterHint>/<targetName>/<port>
	clusterHint := cr.ClusterHint()

	// ClusterPrimary response: return an Instance where Alias != target (so switchover is triggered)
	clusterPrimaryResp, _ := json.Marshal(orchestrator.Instance{
		Key:   orchestrator.InstanceKey{Hostname: primary.Name, Port: mysql.DefaultPort},
		Alias: primary.Name,
	})

	// Graceful takeover response
	takeoverResp, _ := json.Marshal(orchestrator.Instance{
		Key:   orchestrator.InstanceKey{Hostname: target.Name},
		Alias: target.Name,
	})

	t.Run("success", func(t *testing.T) {
		orcPod := makeOrcPod(true)
		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(orcPod).Build()
		fc := &fakeClient{
			disableCheck: false,
			scripts: []fakeClientScript{
				raftLeaderScript,
				allInstancesScript,
				fitClusterScript(cr, target.Name),
				{
					cmd:    orcURL(fmt.Sprintf("api/master/%s", clusterHint)),
					stdout: clusterPrimaryResp,
				},
				{
					cmd: orcURL(fmt.Sprintf("api/begin-downtime/%s/%d/%s/%s/%s",
						primary.Name, mysql.DefaultPort, orchestrator.DowntimeOwner, orchestrator.DowntimeReasonSwitchover, "240s")),
					stdout: downtimeResp,
				},
				{
					cmd:    orcURL(fmt.Sprintf("api/graceful-master-takeover-auto/%s/%s/%d", clusterHint, target.GetName(), mysql.DefaultPort)),
					stdout: takeoverResp,
				},
				{
					cmd:    orcURL(fmt.Sprintf("api/end-downtime/%s/%d", primary.Name, mysql.DefaultPort)),
					stdout: downtimeResp,
				},
			},
		}
		r := &PerconaServerMySQLReconciler{
			Client:    cli,
			Scheme:    s,
			ClientCmd: fc,
			ServerVersion: &platform.ServerVersion{
				Platform: platform.Kubernetes,
			},
			Recorder: new(record.FakeRecorder),
		}

		_, err := r.switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.NoError(t, err)
		assert.Equal(t, 7, fc.execCount)
	})

	t.Run("no ready orc pods", func(t *testing.T) {
		cli := fake.NewClientBuilder().WithScheme(s).Build()
		r := &PerconaServerMySQLReconciler{
			Client: cli,
			Scheme: s,
			ServerVersion: &platform.ServerVersion{
				Platform: platform.Kubernetes,
			},
			Recorder: new(record.FakeRecorder),
		}

		_, err := r.switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.EqualError(t, err, "get orchestrator raft leader: no ready pods")
	})

	t.Run("target is already primary", func(t *testing.T) {
		// ClusterPrimary returns target as the current primary — no takeover needed
		alreadyPrimaryResp, _ := json.Marshal(orchestrator.Instance{
			Key:   orchestrator.InstanceKey{Hostname: target.Name},
			Alias: target.Name,
		})

		orcPod := makeOrcPod(true)
		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(orcPod).Build()
		fc := &fakeClient{
			disableCheck: false,
			scripts: []fakeClientScript{
				raftLeaderScript,
				allInstancesScript,
				fitClusterScript(cr, target.Name),
				{
					cmd:    []string{"sh", "-c", fmt.Sprintf(`curl -s -u "%s:$(cat %s/%s)" "localhost:3000/api/master/%s"`, apiv1.UserOrchestrator, orchestrator.CredsMountPath, apiv1.UserOrchestrator, clusterHint)},
					stdout: alreadyPrimaryResp,
				},
			},
		}
		r := &PerconaServerMySQLReconciler{
			Client:    cli,
			Scheme:    s,
			ClientCmd: fc,
			ServerVersion: &platform.ServerVersion{
				Platform: platform.Kubernetes,
			},
			Recorder: new(record.FakeRecorder),
		}

		_, err := r.switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.NoError(t, err)
		assert.Equal(t, 4, fc.execCount) // raft leader, ResolveCluster, cluster instances and ClusterPrimary
	})

	t.Run("exec fails", func(t *testing.T) {
		orcPod := makeOrcPod(true)
		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(orcPod).Build()
		fc := &fakeClient{
			disableCheck: true,
			scripts: []fakeClientScript{
				{stdout: raftLeaderScript.stdout},
				{err: fmt.Errorf("connection refused")},
			},
		}
		r := &PerconaServerMySQLReconciler{
			Client:    cli,
			Scheme:    s,
			ClientCmd: fc,
			ServerVersion: &platform.ServerVersion{
				Platform: platform.Kubernetes,
			},
			Recorder: new(record.FakeRecorder),
		}

		_, err := r.switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resolve cluster")
	})

	newReconciler := func(cli client.Client, cmd clientcmd.Client) *PerconaServerMySQLReconciler {
		return &PerconaServerMySQLReconciler{
			Client:        cli,
			Scheme:        s,
			ClientCmd:     cmd,
			ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
			Recorder:      new(record.FakeRecorder),
		}
	}
	follower, _ := json.Marshal("Follower")
	takeoverScripts := func(takeover []byte) []fakeClientScript {
		return []fakeClientScript{
			allInstancesScript,
			fitClusterScript(cr, target.Name),
			{cmd: orcURL(fmt.Sprintf("api/master/%s", clusterHint)), stdout: clusterPrimaryResp},
			{
				cmd: orcURL(fmt.Sprintf("api/begin-downtime/%s/%d/%s/%s/%s",
					primary.Name, mysql.DefaultPort, orchestrator.DowntimeOwner, orchestrator.DowntimeReasonSwitchover, "240s")),
				stdout: downtimeResp,
			},
			{
				cmd:    orcURL(fmt.Sprintf("api/graceful-master-takeover-auto/%s/%s/%d", clusterHint, target.GetName(), mysql.DefaultPort)),
				stdout: takeover,
			},
		}
	}
	endDowntime := fakeClientScript{cmd: orcURL(fmt.Sprintf("api/end-downtime/%s/%d", primary.Name, mysql.DefaultPort)), stdout: downtimeResp}

	// A follower proxies the takeover to the leader and times out while the
	// leader is still running it.
	t.Run("takes over through the raft leader", func(t *testing.T) {
		orc0, orc1 := makeOrcPod(true), makeOrcPod(true)
		orc1.Name = orchestrator.PodName(cr, 1)
		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(orc0, orc1).Build()
		scripts := append([]fakeClientScript{
			{cmd: orcURL("api/raft-state"), stdout: follower},
			raftLeaderScript,
		}, takeoverScripts(takeoverResp)...)
		fc := &podRecordingClient{fakeClient: &fakeClient{scripts: append(scripts, endDowntime)}}

		_, err := newReconciler(cli, fc).switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.NoError(t, err)
		assert.Equal(t, len(fc.scripts), fc.execCount)
		for _, pod := range fc.pods[2:] {
			assert.Equal(t, orc1.Name, pod)
		}
	})

	t.Run("raft leader is unknown", func(t *testing.T) {
		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeOrcPod(true)).Build()
		fc := &fakeClient{scripts: []fakeClientScript{{cmd: orcURL("api/raft-state"), stdout: follower}}}

		_, err := newReconciler(cli, fc).switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.EqualError(t, err, "get orchestrator raft leader: orchestrator raft leader is unknown")
	})

	// Without an answer the takeover may still be running, so the old primary
	// stays downtimed until the downtime expires.
	t.Run("empty takeover reply keeps the downtime", func(t *testing.T) {
		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeOrcPod(true)).Build()
		fc := &fakeClient{scripts: append([]fakeClientScript{raftLeaderScript}, takeoverScripts(nil)...)}

		_, err := newReconciler(cli, fc).switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.ErrorIs(t, err, orchestrator.ErrEmptyResponse)
		assert.Equal(t, len(fc.scripts), fc.execCount)
	})

	execErrors := map[string]struct {
		err          error
		endsDowntime bool
	}{
		"container not found ends the downtime": {
			err:          errors.New("unable to upgrade connection: container not found (\"orchestrator\")"),
			endsDowntime: true,
		},
		"failed exec request ends the downtime": {
			err:          errors.New("unable to upgrade connection: pod does not exist"),
			endsDowntime: true,
		},
		"refused connection ends the downtime": {
			err:          utilexec.CodeExitError{Err: errors.New("command terminated with exit code 7"), Code: 7},
			endsDowntime: true,
		},
		"reset connection keeps the downtime": {
			err: utilexec.CodeExitError{Err: errors.New("command terminated with exit code 56"), Code: 56},
		},
		"dropped stream keeps the downtime": {
			err: errors.New("websocket: close 1006 (abnormal closure): unexpected EOF"),
		},
		"deadline keeps the downtime": {err: context.DeadlineExceeded},
	}
	for name, tt := range execErrors {
		t.Run(name, func(t *testing.T) {
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeOrcPod(true)).Build()
			scripts := append([]fakeClientScript{raftLeaderScript}, takeoverScripts(nil)...)
			scripts[len(scripts)-1].err = tt.err
			if tt.endsDowntime {
				scripts = append(scripts, endDowntime)
			}
			fc := &fakeClient{scripts: scripts}

			_, err := newReconciler(cli, fc).switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
			require.ErrorContains(t, err, "ensure node is primary")
			assert.Equal(t, len(scripts), fc.execCount)
		})
	}

	// a second takeover would race the unanswered one, and its answer would end
	// the downtime they share
	t.Run("no second takeover while an unanswered one may be running", func(t *testing.T) {
		downtimed, err := json.Marshal(orchestrator.Instance{
			Key:            orchestrator.InstanceKey{Hostname: primary.Name, Port: mysql.DefaultPort},
			Alias:          primary.Name,
			IsDowntimed:    true,
			DowntimeReason: orchestrator.DowntimeReasonSwitchover,
		})
		require.NoError(t, err)

		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeOrcPod(true)).Build()
		scripts := append([]fakeClientScript{raftLeaderScript}, takeoverScripts(nil)...)
		scripts = append(scripts,
			raftLeaderScript,
			allInstancesScript,
			fitClusterScript(cr, target.Name),
			fakeClientScript{cmd: orcURL(fmt.Sprintf("api/master/%s", clusterHint)), stdout: downtimed},
		)
		fc := &fakeClient{scripts: scripts}
		r := newReconciler(cli, fc)

		_, err = r.switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.ErrorIs(t, err, orchestrator.ErrEmptyResponse)
		_, err = r.switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.ErrorIs(t, err, orchestrator.ErrSwitchoverInProgress)
		assert.Equal(t, len(fc.scripts), fc.execCount)
	})

	t.Run("another downtime does not hold the takeover", func(t *testing.T) {
		downtimed, err := json.Marshal(orchestrator.Instance{
			Key:            orchestrator.InstanceKey{Hostname: primary.Name, Port: mysql.DefaultPort},
			Alias:          primary.Name,
			IsDowntimed:    true,
			DowntimeReason: "backup",
		})
		require.NoError(t, err)

		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeOrcPod(true)).Build()
		scripts := append([]fakeClientScript{raftLeaderScript}, takeoverScripts(takeoverResp)...)
		scripts[3].stdout = downtimed
		fc := &fakeClient{scripts: append(scripts, endDowntime)}

		_, err = newReconciler(cli, fc).switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.NoError(t, err)
		assert.Equal(t, len(fc.scripts), fc.execCount)
	})

	t.Run("refused takeover ends the downtime", func(t *testing.T) {
		refused, _ := json.Marshal(map[string]string{"Code": "ERROR", "Message": "replica is lagging"})
		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeOrcPod(true)).Build()
		scripts := append([]fakeClientScript{raftLeaderScript}, takeoverScripts(refused)...)
		fc := &fakeClient{scripts: append(scripts, endDowntime)}

		_, err := newReconciler(cli, fc).switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.EqualError(t, err, "ensure node is primary: graceful takeover: replica is lagging")
		assert.Equal(t, len(fc.scripts), fc.execCount)
	})

	t.Run("stopped replica is refused before the primary goes read-only", func(t *testing.T) {
		stopped := fitReplica(target.Name)
		stopped.ReplicationSQLThreadRunning = false
		stopped.ReplicationLagSeconds = sql.NullInt64{}
		clusterResp, _ := json.Marshal([]*orchestrator.Instance{stopped})

		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeOrcPod(true)).Build()
		fc := &fakeClient{
			disableCheck: true,
			scripts: []fakeClientScript{
				raftLeaderScript,
				{stdout: []byte("[]")},
				{stdout: clusterResp},
			},
		}
		recorder := record.NewFakeRecorder(1)
		r := &PerconaServerMySQLReconciler{Client: cli, Scheme: s, ClientCmd: fc, Recorder: recorder}

		_, err := r.switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.ErrorIs(t, err, errNoFitReplica)
		assert.Equal(t, 3, fc.execCount)
		require.Len(t, recorder.Events, 1)
		assert.Contains(t, <-recorder.Events, eventSwitchoverRefused)
	})

	t.Run("failed takeover is reported", func(t *testing.T) {
		refused, _ := json.Marshal(map[string]string{"Code": "ERROR", "Message": "Desired replica is lagging"})

		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeOrcPod(true)).Build()
		fc := &fakeClient{
			disableCheck: true,
			scripts: []fakeClientScript{
				raftLeaderScript,
				{stdout: []byte("[]")},
				{stdout: fitClusterResp(target.Name)},
				{stdout: []byte("[]")}, // no unacknowledged recoveries
				{stdout: clusterPrimaryResp},
				{stdout: downtimeResp},
				{stdout: refused},
				{stdout: clusterPrimaryResp},
				{stdout: downtimeResp},
			},
		}
		recorder := record.NewFakeRecorder(1)
		r := &PerconaServerMySQLReconciler{Client: cli, Scheme: s, ClientCmd: fc, Recorder: recorder}

		_, err := r.switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.ErrorContains(t, err, "Desired replica is lagging")
		require.Len(t, recorder.Events, 1)
		assert.Contains(t, <-recorder.Events, eventSwitchoverFailed)
	})

	// an earlier takeover that failed after orchestrator moved the siblings
	// below its target left the sibling there
	t.Run("stray replica is moved below the primary before the takeover", func(t *testing.T) {
		primaryInst := writablePrimary(primary.Name)
		sibling := mysql.PodName(cr, 2)
		clusterResp, err := json.Marshal([]*orchestrator.Instance{
			primaryInst,
			replicaOf(target.Name, primaryInst),
			replicaOf(sibling, fitReplica(target.Name)),
		})
		require.NoError(t, err)

		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeOrcPod(true)).Build()
		scripts := append([]fakeClientScript{raftLeaderScript}, takeoverScripts(takeoverResp)...)
		scripts[2].stdout = clusterResp
		relocate := fakeClientScript{
			cmd:    orcURL(fmt.Sprintf("api/relocate/%s/%d/%s/%d", sibling, mysql.DefaultPort, primary.Name, mysql.DefaultPort)),
			stdout: downtimeResp,
		}
		scripts = slices.Insert(scripts, 3, relocate)
		fc := &fakeClient{scripts: append(scripts, endDowntime)}

		got, err := newReconciler(cli, fc).switchOverAsync(t.Context(), cr, primary, []corev1.Pod{*target})
		require.NoError(t, err)
		assert.Equal(t, target.Name, got.Name)
		assert.Equal(t, len(fc.scripts), fc.execCount)
	})
}

func TestSwitchOverAndWait(t *testing.T) {
	s := newScheme(t)

	makeSecret := func(cr *apiv1.PerconaServerMySQL) *corev1.Secret {
		return &corev1.Secret{
			Name:      cr.InternalSecretName(),
			Namespace: cr.Namespace,
			Data: map[string][]byte{
				string(apiv1.UserOperator): []byte("test-pass"),
			},
		}
	}

	makeReadyOrcPod := func(cr *apiv1.PerconaServerMySQL) *corev1.Pod {
		return &corev1.Pod{
			Name:      orchestrator.PodName(cr, 0),
			Namespace: cr.Namespace,
			Labels:    orchestrator.MatchLabels(cr),
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				},
			},
		}
	}

	t.Run("GR errPrimaryNotTheLowest falls back without waiting", func(t *testing.T) {
		cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR

		primary := &corev1.Pod{Name: mysql.PodName(cr, 0), Namespace: cr.Namespace}
		target := new(readyPod(mysql.PodName(cr, 1), cr.Namespace))

		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeSecret(cr)).Build()
		fc := &fakeClient{
			disableCheck: true,
			scripts: []fakeClientScript{
				{err: fmt.Errorf("ERROR: The appointed primary member is not the lowest version in the group.")},
			},
		}
		r := &PerconaServerMySQLReconciler{Client: cli, Scheme: s, ClientCmd: fc}

		err := r.switchOverAndWait(t.Context(), cr, primary, []corev1.Pod{*target})
		require.NoError(t, err)
		// Only the switchOverGR call should run; the wait loop and label
		// reconcile must be skipped on the failover fallback path.
		assert.Equal(t, 1, fc.execCount)
	})

	t.Run("Async waits for new primary", func(t *testing.T) {
		cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync

		primary := &corev1.Pod{Name: mysql.PodName(cr, 0), Namespace: cr.Namespace}
		target := new(readyPod(mysql.PodName(cr, 1), cr.Namespace))

		clusterHint := cr.ClusterHint()

		oldPrimaryResp, _ := json.Marshal(orchestrator.Instance{
			Key:   orchestrator.InstanceKey{Hostname: primary.Name, Port: mysql.DefaultPort},
			Alias: primary.Name,
		})
		takeoverResp, _ := json.Marshal(orchestrator.Instance{
			Key:   orchestrator.InstanceKey{Hostname: target.Name},
			Alias: target.Name,
		})
		newPrimaryResp, _ := json.Marshal(orchestrator.Instance{
			Key:   orchestrator.InstanceKey{Hostname: target.Name},
			Alias: target.Name,
		})

		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeReadyOrcPod(cr)).Build()
		fc := &fakeClient{
			scripts: []fakeClientScript{
				raftLeaderScript,
				allInstancesScript,
				fitClusterScript(cr, target.Name),
				{
					cmd:    []string{"sh", "-c", fmt.Sprintf(`curl -s -u "%s:$(cat %s/%s)" "localhost:3000/api/master/%s"`, apiv1.UserOrchestrator, orchestrator.CredsMountPath, apiv1.UserOrchestrator, clusterHint)},
					stdout: oldPrimaryResp,
				},
				{
					cmd: orcURL(fmt.Sprintf("api/begin-downtime/%s/%d/%s/%s/240s",
						primary.Name, mysql.DefaultPort, orchestrator.DowntimeOwner, orchestrator.DowntimeReasonSwitchover)),
					stdout: downtimeResp,
				},
				{
					cmd:    []string{"sh", "-c", fmt.Sprintf(`curl -s -u "%s:$(cat %s/%s)" "localhost:3000/api/graceful-master-takeover-auto/%s/%s/%d"`, apiv1.UserOrchestrator, orchestrator.CredsMountPath, apiv1.UserOrchestrator, clusterHint, target.GetName(), mysql.DefaultPort)},
					stdout: takeoverResp,
				},
				{
					cmd:    orcURL(fmt.Sprintf("api/end-downtime/%s/%d", primary.Name, mysql.DefaultPort)),
					stdout: downtimeResp,
				},
				allInstancesScript,
				{
					cmd:    []string{"sh", "-c", fmt.Sprintf(`curl -s -u "%s:$(cat %s/%s)" "localhost:3000/api/master/%s"`, apiv1.UserOrchestrator, orchestrator.CredsMountPath, apiv1.UserOrchestrator, clusterHint)},
					stdout: newPrimaryResp,
				},
			},
		}
		r := &PerconaServerMySQLReconciler{
			Client:    cli,
			Scheme:    s,
			ClientCmd: fc,
			ServerVersion: &platform.ServerVersion{
				Platform: platform.Kubernetes,
			},
			Recorder: new(record.FakeRecorder),
		}

		err := r.switchOverAndWait(t.Context(), cr, primary, []corev1.Pod{*target})
		require.NoError(t, err)
		// 5 calls for switchOverAsync + 2 calls for getPrimaryHost in the wait loop.
		assert.Equal(t, 9, fc.execCount)
	})

	t.Run("pending switch to GR still uses the async path", func(t *testing.T) {
		// The spec already asks for GR but the switch has not run yet, so the
		// instances are still an async topology. Picking the GR path here makes
		// mysqlsh fail with "unmanaged asynchronous replication topology".
		cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
		cr.Status.ClusterType = apiv1.ClusterTypeAsync

		primary := &corev1.Pod{Name: mysql.PodName(cr, 0), Namespace: cr.Namespace}
		target := new(readyPod(mysql.PodName(cr, 1), cr.Namespace))

		clusterHint := cr.ClusterHint()

		oldPrimaryResp, _ := json.Marshal(orchestrator.Instance{
			Key:   orchestrator.InstanceKey{Hostname: primary.Name, Port: mysql.DefaultPort},
			Alias: primary.Name,
		})
		takeoverResp, _ := json.Marshal(orchestrator.Instance{
			Key:   orchestrator.InstanceKey{Hostname: target.Name},
			Alias: target.Name,
		})
		newPrimaryResp, _ := json.Marshal(orchestrator.Instance{
			Key:   orchestrator.InstanceKey{Hostname: target.Name},
			Alias: target.Name,
		})

		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeReadyOrcPod(cr)).Build()
		fc := &fakeClient{
			scripts: []fakeClientScript{
				raftLeaderScript,
				allInstancesScript,
				fitClusterScript(cr, target.Name),
				{
					cmd:    []string{"sh", "-c", fmt.Sprintf(`curl -s -u "%s:$(cat %s/%s)" "localhost:3000/api/master/%s"`, apiv1.UserOrchestrator, orchestrator.CredsMountPath, apiv1.UserOrchestrator, clusterHint)},
					stdout: oldPrimaryResp,
				},
				{
					cmd: orcURL(fmt.Sprintf("api/begin-downtime/%s/%d/%s/%s/240s",
						primary.Name, mysql.DefaultPort, orchestrator.DowntimeOwner, orchestrator.DowntimeReasonSwitchover)),
					stdout: downtimeResp,
				},
				{
					cmd:    []string{"sh", "-c", fmt.Sprintf(`curl -s -u "%s:$(cat %s/%s)" "localhost:3000/api/graceful-master-takeover-auto/%s/%s/%d"`, apiv1.UserOrchestrator, orchestrator.CredsMountPath, apiv1.UserOrchestrator, clusterHint, target.GetName(), mysql.DefaultPort)},
					stdout: takeoverResp,
				},
				{
					cmd:    orcURL(fmt.Sprintf("api/end-downtime/%s/%d", primary.Name, mysql.DefaultPort)),
					stdout: downtimeResp,
				},
				allInstancesScript,
				{
					cmd:    []string{"sh", "-c", fmt.Sprintf(`curl -s -u "%s:$(cat %s/%s)" "localhost:3000/api/master/%s"`, apiv1.UserOrchestrator, orchestrator.CredsMountPath, apiv1.UserOrchestrator, clusterHint)},
					stdout: newPrimaryResp,
				},
			},
		}
		r := &PerconaServerMySQLReconciler{
			Client:    cli,
			Scheme:    s,
			ClientCmd: fc,
			ServerVersion: &platform.ServerVersion{
				Platform: platform.Kubernetes,
			},
			Recorder: new(record.FakeRecorder),
		}

		err := r.switchOverAndWait(t.Context(), cr, primary, []corev1.Pod{*target})
		require.NoError(t, err)
		// 5 calls for switchOverAsync + 2 calls for getPrimaryHost in the wait loop.
		assert.Equal(t, 9, fc.execCount)
	})

	t.Run("GR assigns primary label to target", func(t *testing.T) {
		cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR

		mysqlLabels := mysql.MatchLabels(cr)
		makeMysqlPod := func(name string) *corev1.Pod {
			return &corev1.Pod{
				Name:      name,
				Namespace: cr.Namespace,
				Labels:    mysqlLabels,
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
					},
				},
			}
		}
		primary := makeMysqlPod(mysql.PodName(cr, 0))
		target := makeMysqlPod(mysql.PodName(cr, 1))

		// CSV result for the GetGroupReplicationPrimary query — a single
		// "host" column whose value is the target pod's FQDN. The wait loop
		// splits this on "." and compares the first segment to target.Name.
		targetFQDN := mysql.PodFQDN(cr, target)
		primaryCSV := []byte("host\n" + targetFQDN + "\n")

		cli := fake.NewClientBuilder().WithScheme(s).
			WithObjects(makeSecret(cr), primary, target).Build()
		fc := &fakeClient{
			disableCheck: true,
			scripts: []fakeClientScript{
				// 1) switchOverGR -> mysqlsh setPrimaryInstance
				{},
				// 2) wait-loop getPrimaryHost -> ReplicationManager.GetGroupReplicationPrimary
				{stdout: primaryCSV},
				// 3) reconcileGRMySQLPrimaryLabel -> topology.GroupReplication ->
				//    GetGroupReplicationReplicas. Empty stdout is reported as
				//    sql.ErrNoRows by query() and tolerated by the caller.
				{},
				// 4) topology.GroupReplication -> GetGroupReplicationPrimary
				{stdout: primaryCSV},
			},
		}
		r := &PerconaServerMySQLReconciler{Client: cli, Scheme: s, ClientCmd: fc}

		err := r.switchOverAndWait(t.Context(), cr, primary, []corev1.Pod{*target})
		require.NoError(t, err)
		// 1 mysqlsh switchover + 1 wait-loop primary query
		// + 2 topology queries (replicas, primary) for label reconcile.
		assert.Equal(t, 4, fc.execCount)

		// reconcileGRMySQLPrimaryLabel should have stamped the target pod with the primary label.
		updated := &corev1.Pod{}
		require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Name: target.Name, Namespace: target.Namespace}, updated))
		assert.Equal(t, "true", updated.Labels[naming.LabelMySQLPrimary])

		// reconcileGRMySQLPrimaryLabel should have removed the primary label from the old primary.
		oldPrimary := &corev1.Pod{}
		require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Name: primary.Name, Namespace: primary.Namespace}, oldPrimary))
		assert.NotContains(t, oldPrimary.Labels, naming.LabelMySQLPrimary)
	})

	t.Run("Async wait loop fails when getPrimaryHost errors non-retriably", func(t *testing.T) {
		cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync

		primary := &corev1.Pod{Name: mysql.PodName(cr, 0), Namespace: cr.Namespace}
		target := new(readyPod(mysql.PodName(cr, 1), cr.Namespace))

		oldPrimaryResp, _ := json.Marshal(orchestrator.Instance{
			Key:   orchestrator.InstanceKey{Hostname: primary.Name, Port: mysql.DefaultPort},
			Alias: primary.Name,
		})
		takeoverResp, _ := json.Marshal(orchestrator.Instance{
			Key:   orchestrator.InstanceKey{Hostname: target.Name},
			Alias: target.Name,
		})

		cli := fake.NewClientBuilder().WithScheme(s).WithObjects(makeReadyOrcPod(cr)).Build()
		waitErr := fmt.Errorf("connection refused")
		fc := &fakeClient{
			disableCheck: true,
			scripts: []fakeClientScript{
				raftLeaderScript,
				allInstancesScript,
				{stdout: fitClusterResp(target.Name)},
				{stdout: []byte("[]")}, // no unacknowledged recoveries
				{stdout: oldPrimaryResp},
				{stdout: downtimeResp},
				{stdout: takeoverResp},
				{stdout: downtimeResp},
				// The wait loop's first call to orchestrator fails with a
				// non-retriable error so the loop exits immediately instead
				// of polling.
				{err: waitErr},
			},
		}
		r := &PerconaServerMySQLReconciler{
			Client:    cli,
			Scheme:    s,
			ClientCmd: fc,
			ServerVersion: &platform.ServerVersion{
				Platform: platform.Kubernetes,
			},
			Recorder: new(record.FakeRecorder),
		}

		err := r.switchOverAndWait(t.Context(), cr, primary, []corev1.Pod{*target})
		require.ErrorIs(t, err, waitErr)
		assert.Contains(t, err.Error(), "wait for new primary")
		assert.Equal(t, len(fc.scripts), fc.execCount)
	})
}

func TestOrchestratorRaftLeader(t *testing.T) {
	cr := readDefaultCRForUpgrade("test-cluster", "test-ns")

	raftStateCmd := []string{"sh", "-c", fmt.Sprintf(`curl -s -u "%s:$(cat %s/%s)" "localhost:3000/api/raft-state"`, apiv1.UserOrchestrator, orchestrator.CredsMountPath, apiv1.UserOrchestrator)}
	leaderResp, _ := json.Marshal(orchestrator.RaftStateLeader)
	followerResp, _ := json.Marshal("Follower")

	pods := []corev1.Pod{
		{Name: orchestrator.PodName(cr, 0), Namespace: cr.Namespace},
		{Name: orchestrator.PodName(cr, 1), Namespace: cr.Namespace},
		{Name: orchestrator.PodName(cr, 2), Namespace: cr.Namespace},
	}

	tests := []struct {
		name        string
		scripts     []fakeClientScript
		expected    string
		expectedErr string
	}{
		{
			name: "single leader",
			scripts: []fakeClientScript{
				{cmd: raftStateCmd, stdout: followerResp},
				{cmd: raftStateCmd, stdout: leaderResp},
				{cmd: raftStateCmd, stdout: followerResp},
			},
			expected: orchestrator.PodName(cr, 1),
		},
		{
			name: "no leader",
			scripts: []fakeClientScript{
				{cmd: raftStateCmd, stdout: followerResp},
				{cmd: raftStateCmd, stdout: followerResp},
				{cmd: raftStateCmd, stdout: followerResp},
			},
		},
		{
			name: "unreachable pods are skipped",
			scripts: []fakeClientScript{
				{cmd: raftStateCmd, err: fmt.Errorf("connection refused")},
				{cmd: raftStateCmd, err: fmt.Errorf("connection refused")},
				{cmd: raftStateCmd, stdout: leaderResp},
			},
			expected: orchestrator.PodName(cr, 2),
		},
		{
			name: "multiple leaders",
			scripts: []fakeClientScript{
				{cmd: raftStateCmd, stdout: leaderResp},
				{cmd: raftStateCmd, stdout: leaderResp},
				{cmd: raftStateCmd, stdout: followerResp},
			},
			expectedErr: "multiple pods report being the Raft leader",
		},
		{
			name: "credentials are refused",
			scripts: []fakeClientScript{
				{cmd: raftStateCmd, stdout: []byte("Not Authorized\n")},
				{cmd: raftStateCmd, stdout: followerResp},
				{cmd: raftStateCmd, stdout: followerResp},
			},
			expectedErr: "unauthorized",
		},
		{
			name: "leader is found although a pod refuses the credentials",
			scripts: []fakeClientScript{
				{cmd: raftStateCmd, stdout: []byte("Not Authorized\n")},
				{cmd: raftStateCmd, stdout: leaderResp},
				{cmd: raftStateCmd, stdout: followerResp},
			},
			expected: orchestrator.PodName(cr, 1),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := &fakeClient{scripts: tt.scripts}

			leader, err := orchestratorRaftLeader(t.Context(), fc, pods)
			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				return
			}
			require.NoError(t, err)
			if tt.expected == "" {
				assert.Nil(t, leader)
				return
			}
			require.NotNil(t, leader)
			assert.Equal(t, tt.expected, leader.Name)
		})
	}
}

func TestDeleteMySQLPodsWithoutOrcLeader(t *testing.T) {
	cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync

	raftStateCmd := []string{"sh", "-c", fmt.Sprintf(`curl -s -u "%s:$(cat %s/%s)" "localhost:3000/api/raft-state"`, apiv1.UserOrchestrator, orchestrator.CredsMountPath, apiv1.UserOrchestrator)}
	followerResp, _ := json.Marshal("Follower")

	objects := func(orcReady bool) []client.Object {
		var objs []client.Object
		for i := range 2 {
			p := readyPod(mysql.PodName(cr, i), cr.Namespace)
			p.Labels = mysql.MatchLabels(cr)
			objs = append(objs, &p)
		}
		for i := range 2 {
			p := notReadyPod(orchestrator.PodName(cr, i), cr.Namespace)
			if orcReady {
				p = readyPod(orchestrator.PodName(cr, i), cr.Namespace)
			}
			p.Labels = orchestrator.MatchLabels(cr)
			objs = append(objs, &p)
		}
		return objs
	}

	t.Run("waits while ready orchestrators have no raft leader", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objects(true)...).Build()
		fc := &fakeClient{scripts: []fakeClientScript{
			{cmd: raftStateCmd, stdout: followerResp},
			{cmd: raftStateCmd, stdout: followerResp},
		}}
		r := &PerconaServerMySQLReconciler{Client: cl, ClientCmd: fc}

		err := r.deleteMySQLPods(t.Context(), cr)
		require.ErrorIs(t, err, psrestore.ErrWaitingTermination)
		assert.Equal(t, 2, fc.execCount)
	})

	t.Run("downscales when orchestrator refuses the credentials", func(t *testing.T) {
		sts := &appsv1.StatefulSet{Name: mysql.Name(cr), Namespace: cr.Namespace}
		sts.Spec.Replicas = new(int32(2))
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(append(objects(true), sts)...).Build()
		refused := fakeClientScript{cmd: raftStateCmd, stdout: []byte("Not Authorized\n")}
		fc := &fakeClient{scripts: []fakeClientScript{refused, refused}}
		r := &PerconaServerMySQLReconciler{Client: cl, ClientCmd: fc}

		err := r.deleteMySQLPods(t.Context(), cr)
		require.ErrorIs(t, err, psrestore.ErrWaitingTermination)
		assert.Equal(t, 2, fc.execCount)

		require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
		assert.Equal(t, int32(1), *sts.Spec.Replicas)
	})

	t.Run("skips the switchover without a ready orchestrator", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objects(false)...).Build()
		fc := &fakeClient{}
		r := &PerconaServerMySQLReconciler{Client: cl, ClientCmd: fc}

		require.NoError(t, r.deleteMySQLPods(t.Context(), cr))
		assert.Equal(t, 0, fc.execCount)
	})
}

func TestPodToUpdate(t *testing.T) {
	pod := func(name, revision string) corev1.Pod {
		return corev1.Pod{
			Name:   name,
			Labels: map[string]string{controllerRevisionHash: revision},
		}
	}

	tests := []struct {
		name     string
		pods     []corev1.Pod
		lastName string
		expected string
	}{
		{
			name:     "all pods updated",
			pods:     []corev1.Pod{pod("p-0", "rev-2"), pod("p-1", "rev-2")},
			lastName: "p-0",
		},
		{
			name:     "first outdated pod is picked",
			pods:     []corev1.Pod{pod("p-0", "rev-1"), pod("p-1", "rev-1")},
			lastName: "p-1",
			expected: "p-0",
		},
		{
			name:     "last pod is skipped while others are outdated",
			pods:     []corev1.Pod{pod("p-0", "rev-1"), pod("p-1", "rev-1")},
			lastName: "p-0",
			expected: "p-1",
		},
		{
			name:     "last pod is picked when it's the only outdated one",
			pods:     []corev1.Pod{pod("p-0", "rev-1"), pod("p-1", "rev-2")},
			lastName: "p-0",
			expected: "p-0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := podToUpdate(tt.pods, tt.lastName, "rev-2")
			if tt.expected == "" {
				assert.Nil(t, p)
				return
			}
			require.NotNil(t, p)
			assert.Equal(t, tt.expected, p.Name)
		})
	}
}

// recreatingClient records deleted pods and recreates them at revision
type recreatingClient struct {
	client.WithWatch

	revision string
	deleted  []string
}

func (c *recreatingClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if err := c.WithWatch.Delete(ctx, obj, opts...); err != nil {
		return err
	}

	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}

	recreated := pod.DeepCopy()
	recreated.ResourceVersion = ""
	recreated.UID = ""
	recreated.Labels[controllerRevisionHash] = c.revision
	recreated.Status.Phase = corev1.PodRunning
	recreated.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
	}
	if err := c.Create(ctx, recreated); err != nil {
		return fmt.Errorf("recreate pod %s: %w", pod.Name, err)
	}

	c.deleted = append(c.deleted, pod.Name)

	return nil
}

func TestSmartUpdateOrchestrator(t *testing.T) {
	cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
	s := newScheme(t)

	raftState := func(state string) []byte {
		b, _ := json.Marshal(state)
		return b
	}

	newSts := func(component string) *appsv1.StatefulSet {
		stsName := component
		selector := map[string]string{"app": component}
		if component == "" {
			component = naming.ComponentOrchestrator
			stsName = orchestrator.Name(cr)
			selector = orchestrator.MatchLabels(cr)
		}

		return &appsv1.StatefulSet{
			Name:      stsName,
			Namespace: cr.Namespace,
			Labels:    map[string]string{naming.LabelComponent: component},
			Spec: appsv1.StatefulSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: selector},
			},
			Status: appsv1.StatefulSetStatus{
				UpdateRevision: newRev,
			},
		}
	}

	newPod := func(sts *appsv1.StatefulSet, idx int, revision string) *corev1.Pod {
		return newRevisionPod(orchestrator.PodName(cr, idx), sts.Namespace, revision, sts.Spec.Selector.MatchLabels)
	}

	tests := []struct {
		name        string
		pause       bool
		sts         *appsv1.StatefulSet
		revisions   []string
		raftStates  []string
		wantErr     string
		wantDeleted []string
	}{
		{
			name:      "paused cluster is not updated",
			pause:     true,
			sts:       newSts(""),
			revisions: []string{oldRev},
		},
		{
			name:      "missing statefulset is ignored",
			revisions: []string{oldRev},
		},
		{
			name:      "up to date statefulset is not updated",
			sts:       newSts(""),
			revisions: []string{newRev},
		},
		{
			name:      "unsupported component",
			sts:       newSts("haproxy"),
			revisions: []string{oldRev},
			wantErr:   `smart update is not supported for component "haproxy"`,
		},
		{
			name:       "nothing is updated when the Raft leader is unknown",
			sts:        newSts(""),
			revisions:  []string{oldRev, oldRev, oldRev},
			raftStates: []string{"Follower", "Follower", "Follower"},
		},
		{
			name:        "the first outdated follower is updated before the Raft leader",
			sts:         newSts(""),
			revisions:   []string{oldRev, oldRev, oldRev},
			raftStates:  []string{orchestrator.RaftStateLeader, "Follower", "Follower"},
			wantDeleted: []string{orchestrator.PodName(cr, 1)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := cr.DeepCopy()
			cr.Spec.Pause = tt.pause

			var objs []client.Object

			sts := newSts("")
			if tt.sts != nil {
				sts = tt.sts.DeepCopy()
				sts.Status.Replicas = int32(len(tt.revisions))
				sts.Status.ReadyReplicas = int32(len(tt.revisions))

				objs = append(objs, sts)
				for i, revision := range tt.revisions {
					objs = append(objs, newPod(sts, i, revision))
				}
			}

			fc := &fakeClient{disableCheck: true}
			for _, state := range tt.raftStates {
				fc.scripts = append(fc.scripts, fakeClientScript{stdout: raftState(state)})
			}

			cli := &recreatingClient{
				WithWatch: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(),
				revision:  newRev,
			}

			r := &PerconaServerMySQLReconciler{Client: cli, Scheme: s, ClientCmd: fc}

			err := r.smartUpdate(t.Context(), sts, cr)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantDeleted, cli.deleted)
		})
	}

	t.Run("the Raft leader is updated last", func(t *testing.T) {
		sts := newSts("")
		sts.Status.Replicas = 3
		sts.Status.ReadyReplicas = 3

		objs := []client.Object{
			sts,
			newPod(sts, 0, oldRev),
			newPod(sts, 1, oldRev),
			newPod(sts, 2, oldRev),
		}
		cli := &recreatingClient{
			WithWatch: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(),
			revision:  newRev,
		}

		fc := &fakeClient{
			disableCheck: true,
			scripts: []fakeClientScript{
				{stdout: raftState(orchestrator.RaftStateLeader)},
				{stdout: raftState("Follower")},
				{stdout: raftState("Follower")},
			},
		}
		r := &PerconaServerMySQLReconciler{Client: cli, Scheme: s, ClientCmd: fc}

		require.NoError(t, r.smartUpdate(t.Context(), sts, cr))

		pod := &corev1.Pod{}
		key := types.NamespacedName{Name: orchestrator.PodName(cr, 2), Namespace: cr.Namespace}
		require.NoError(t, cli.Get(t.Context(), key, pod))
		pod.Labels[controllerRevisionHash] = newRev
		require.NoError(t, cli.Update(t.Context(), pod))
		fc.execCount = 0

		require.NoError(t, r.smartUpdate(t.Context(), sts, cr))

		assert.Equal(t,
			[]string{orchestrator.PodName(cr, 1), orchestrator.PodName(cr, 0)},
			cli.deleted)
	})
}

func TestSmartUpdateMySQL(t *testing.T) {
	cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
	s := newScheme(t)

	selector := mysql.MatchLabels(cr)

	newPod := func(idx int, revision string) *corev1.Pod {
		return newRevisionPod(mysql.PodName(cr, idx), cr.Namespace, revision, selector)
	}

	readyOrcPod := newRevisionPod(orchestrator.PodName(cr, 0), cr.Namespace, newRev, orchestrator.MatchLabels(cr))

	newSts := func(replicas int32) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			Name:      mysql.Name(cr),
			Namespace: cr.Namespace,
			Labels:    map[string]string{naming.LabelComponent: naming.ComponentDatabase},
			Spec: appsv1.StatefulSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: selector},
			},
			Status: appsv1.StatefulSetStatus{
				Replicas:       replicas,
				ReadyReplicas:  replicas,
				UpdateRevision: newRev,
			},
		}
	}

	operatorSecret := &corev1.Secret{
		Name:      cr.InternalSecretName(),
		Namespace: cr.Namespace,
		Data: map[string][]byte{
			string(apiv1.UserOperator): []byte("test-pass"),
		},
	}

	runningBackup := &apiv1.PerconaServerMySQLBackup{
		Name: "backup1", Namespace: cr.Namespace,
		Spec:   apiv1.PerconaServerMySQLBackupSpec{ClusterName: cr.Name},
		Status: apiv1.PerconaServerMySQLBackupStatus{State: apiv1.BackupRunning},
	}

	primaryFromOrchestrator := func(idx int) []byte {
		b, _ := json.Marshal(orchestrator.Instance{
			Key:   orchestrator.InstanceKey{Hostname: mysql.PodName(cr, idx), Port: mysql.DefaultPort},
			Alias: mysql.PodName(cr, idx),
		})
		return b
	}

	primaryFromGR := func(idx int) []byte {
		pod := &corev1.Pod{Name: mysql.PodName(cr, idx)}
		return []byte("host\n" + mysql.PodFQDN(cr, pod) + "\n")
	}

	tests := []struct {
		name          string
		clusterType   apiv1.ClusterType
		backupRunning bool
		revisions     []string
		scripts       []fakeClientScript
		wantDeleted   []string
	}{
		{
			name:        "async: a secondary is updated without switchover",
			clusterType: apiv1.ClusterTypeAsync,
			revisions:   []string{oldRev, oldRev, oldRev},
			scripts: []fakeClientScript{
				allInstancesScript,
				{stdout: primaryFromOrchestrator(0)},
			},
			wantDeleted: []string{mysql.PodName(cr, 1)},
		},
		{
			name:        "async: primary is switched over before it's updated",
			clusterType: apiv1.ClusterTypeAsync,
			revisions:   []string{oldRev, newRev, newRev},
			scripts: []fakeClientScript{
				allInstancesScript,
				{stdout: primaryFromOrchestrator(0)},
				raftLeaderScript,
				allInstancesScript,
				{stdout: fitClusterResp(mysql.PodName(cr, 1), mysql.PodName(cr, 2))},
				{stdout: []byte("[]")}, // no unacknowledged recoveries
				{stdout: primaryFromOrchestrator(0)},
				{stdout: downtimeResp},
				{stdout: primaryFromOrchestrator(1)},
				{stdout: downtimeResp},
				allInstancesScript,
				{stdout: primaryFromOrchestrator(1)},
			},
			wantDeleted: []string{mysql.PodName(cr, 0)},
		},
		{
			name:          "async: running backup blocks the update",
			clusterType:   apiv1.ClusterTypeAsync,
			backupRunning: true,
			revisions:     []string{oldRev, oldRev, oldRev},
		},
		{
			name:        "group replication: a secondary is updated without switchover",
			clusterType: apiv1.ClusterTypeGR,
			revisions:   []string{oldRev, oldRev, oldRev},
			scripts: []fakeClientScript{
				{stdout: primaryFromGR(0)},
			},
			wantDeleted: []string{mysql.PodName(cr, 1)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := cr.DeepCopy()
			cr.Spec.MySQL.ClusterType = tt.clusterType

			sts := newSts(int32(len(tt.revisions)))

			objs := []client.Object{sts, readyOrcPod, operatorSecret}
			if tt.backupRunning {
				objs = append(objs, runningBackup)
			}
			for i, revision := range tt.revisions {
				objs = append(objs, newPod(i, revision))
			}

			cli := &recreatingClient{
				WithWatch: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(),
				revision:  newRev,
			}
			fc := &fakeClient{disableCheck: true, scripts: tt.scripts}
			r := &PerconaServerMySQLReconciler{
				Client:        cli,
				Scheme:        s,
				ClientCmd:     fc,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				Recorder:      new(record.FakeRecorder),
			}

			require.NoError(t, r.smartUpdate(t.Context(), sts, cr))

			assert.Equal(t, tt.wantDeleted, cli.deleted)
			assert.Equal(t, len(tt.scripts), fc.execCount)
		})
	}
}
