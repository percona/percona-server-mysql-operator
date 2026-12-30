package ps

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
)

func TestPodOrdinal(t *testing.T) {
	tests := map[string]struct {
		pod    string
		want   int
		wantOK bool
	}{
		"ordinal zero":      {pod: "c-mysql-0", want: 0, wantOK: true},
		"ordinal two":       {pod: "c-mysql-2", want: 2, wantOK: true},
		"other statefulset": {pod: "c-orc-1"},
		"not a number":      {pod: "c-mysql-x"},
		"leading zero":      {pod: "c-mysql-01"},
		"negative":          {pod: "c-mysql--1"},
		"no suffix":         {pod: "c-mysql-"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := podOrdinal(tc.pod, "c-mysql")
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAsyncSwitchoverTarget(t *testing.T) {
	notReady := func(name string) corev1.Pod {
		return corev1.Pod{Name: name, Namespace: "ns"}
	}
	withLag := func(alias string, lag int64) *orchestrator.Instance {
		i := fitReplica(alias)
		i.ReplicationLagSeconds = sql.NullInt64{Int64: lag, Valid: true}
		return i
	}
	stopped := func(alias string) *orchestrator.Instance {
		i := fitReplica(alias)
		i.ReplicationSQLThreadRunning = false
		i.ReplicationLagSeconds = sql.NullInt64{}
		return i
	}

	tests := map[string]struct {
		pods      []corev1.Pod
		instances []*orchestrator.Instance
		want      string
		wantErrIn string
	}{
		"least lagging fit replica": {
			pods:      []corev1.Pod{readyPod("c-mysql-0", "ns"), readyPod("c-mysql-1", "ns")},
			instances: []*orchestrator.Instance{withLag("c-mysql-0", 30), withLag("c-mysql-1", 2)},
			want:      "c-mysql-1",
		},
		"ties go to the lowest ordinal": {
			pods:      []corev1.Pod{readyPod("c-mysql-1", "ns"), readyPod("c-mysql-0", "ns")},
			instances: []*orchestrator.Instance{fitReplica("c-mysql-0"), fitReplica("c-mysql-1")},
			want:      "c-mysql-0",
		},
		"stopped replica is skipped": {
			pods:      []corev1.Pod{readyPod("c-mysql-0", "ns"), readyPod("c-mysql-1", "ns")},
			instances: []*orchestrator.Instance{stopped("c-mysql-0"), withLag("c-mysql-1", 10)},
			want:      "c-mysql-1",
		},
		"only a stopped replica": {
			pods:      []corev1.Pod{readyPod("c-mysql-0", "ns")},
			instances: []*orchestrator.Instance{stopped("c-mysql-0")},
			wantErrIn: "c-mysql-0: replication is not running",
		},
		"lag above catch-up": {
			pods:      []corev1.Pod{readyPod("c-mysql-0", "ns")},
			instances: []*orchestrator.Instance{withLag("c-mysql-0", 121)},
			wantErrIn: "c-mysql-0: replication lag 121s exceeds 2m0s",
		},
		"pod not ready": {
			pods:      []corev1.Pod{notReady("c-mysql-0")},
			instances: []*orchestrator.Instance{fitReplica("c-mysql-0")},
			wantErrIn: "c-mysql-0: pod is not ready",
		},
		"unknown to orchestrator": {
			pods:      []corev1.Pod{readyPod("c-mysql-0", "ns")},
			wantErrIn: "c-mysql-0: unknown to orchestrator",
		},
		"no candidates": {},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := asyncSwitchoverTarget(tc.pods, tc.instances, 2*time.Minute)
			if tc.want == "" {
				require.ErrorIs(t, err, errNoFitReplica)
				assert.ErrorContains(t, err, tc.wantErrIn)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Name)
		})
	}
}

func TestSafeMySQLReplicas(t *testing.T) {
	s := newScheme(t)

	newCR := func() *apiv1.PerconaServerMySQL {
		cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
		cr.Spec.MySQL.Size = 2
		return cr
	}

	stsWith := func(cr *apiv1.PerconaServerMySQL, replicas, running int32) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			Name:      mysql.Name(cr),
			Namespace: cr.Namespace,
			Spec:      appsv1.StatefulSetSpec{Replicas: new(replicas)},
			Status:    appsv1.StatefulSetStatus{Replicas: running},
		}
	}

	orcPod := func(cr *apiv1.PerconaServerMySQL) *corev1.Pod {
		return &corev1.Pod{
			Name:      orchestrator.PodName(cr, 0),
			Namespace: cr.Namespace,
			Labels:    orchestrator.MatchLabels(cr),
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}},
			},
		}
	}

	mysqlPod := func(cr *apiv1.PerconaServerMySQL, i int) *corev1.Pod {
		p := readyPod(mysql.PodName(cr, i), cr.Namespace)
		p.Labels = mysql.MatchLabels(cr)
		return &p
	}

	unreadyPod := func(cr *apiv1.PerconaServerMySQL, i int) *corev1.Pod {
		p := mysqlPod(cr, i)
		p.Status = corev1.PodStatus{}
		return p
	}

	terminatingPod := func(cr *apiv1.PerconaServerMySQL, i int) *corev1.Pod {
		p := mysqlPod(cr, i)
		p.DeletionTimestamp = new(metav1.Now())
		p.Finalizers = []string{"test"}
		return p
	}

	pods := func(cr *apiv1.PerconaServerMySQL, ordinals ...int) []client.Object {
		objs := []client.Object{orcPod(cr)}
		for _, i := range ordinals {
			objs = append(objs, mysqlPod(cr, i))
		}
		return objs
	}

	primaryScript := func(cr *apiv1.PerconaServerMySQL, alias string, mutate func(*orchestrator.Instance)) fakeClientScript {
		inst := orchestrator.Instance{
			Key:              orchestrator.InstanceKey{Hostname: alias, Port: mysql.DefaultPort},
			Alias:            alias,
			IsLastCheckValid: true,
		}
		if mutate != nil {
			mutate(&inst)
		}
		resp, _ := json.Marshal(inst)
		return fakeClientScript{cmd: orcURL(fmt.Sprintf("api/master/%s", cr.ClusterHint())), stdout: resp}
	}
	masterScript := func(cr *apiv1.PerconaServerMySQL, alias string) fakeClientScript {
		return primaryScript(cr, alias, nil)
	}

	noFitReplica := func(cr *apiv1.PerconaServerMySQL) []fakeClientScript {
		stopped := fitReplica(mysql.PodName(cr, 0))
		stopped.ReplicationIOThreadRunning = false
		resp, _ := json.Marshal([]*orchestrator.Instance{stopped})
		return []fakeClientScript{
			allInstancesScript,
			masterScript(cr, mysql.PodName(cr, 2)),
			raftLeaderScript,
			allInstancesScript,
			{cmd: orcURL("api/cluster/" + cr.ClusterHint()), stdout: resp},
		}
	}

	tests := map[string]struct {
		objects      func(cr *apiv1.PerconaServerMySQL) []client.Object
		scripts      func(cr *apiv1.PerconaServerMySQL) []fakeClientScript
		wantExecs    int
		wantReplicas int32
		wantEvent    string
	}{
		"statefulset missing": {
			objects:      func(*apiv1.PerconaServerMySQL) []client.Object { return nil },
			wantReplicas: 2,
		},
		"not scaling down": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{stsWith(cr, 2, 2)}
			},
			wantReplicas: 2,
		},
		"primary is kept": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 1, 2), stsWith(cr, 3, 3))
			},
			scripts: func(cr *apiv1.PerconaServerMySQL) []fakeClientScript {
				return []fakeClientScript{allInstancesScript, masterScript(cr, mysql.PodName(cr, 0))}
			},
			wantExecs:    2,
			wantReplicas: 2,
		},
		"pods to keep missing keeps the current size": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return []client.Object{stsWith(cr, 3, 3)}
			},
			wantReplicas: 3,
			wantEvent:    "Warning ScaleDownWaiting Keeping 3 MySQL pods instead of 2: 0 of the 2 pods to keep exist",
		},
		"unready pod to keep keeps the current size": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 1, 2), unreadyPod(cr, 0), stsWith(cr, 3, 3))
			},
			wantReplicas: 3,
			wantEvent:    "Warning ScaleDownWaiting Keeping 3 MySQL pods instead of 2: pod test-cluster-mysql-0 is not ready",
		},
		"unready pod the scale-down removes does not hold it": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 1), unreadyPod(cr, 2), stsWith(cr, 3, 3))
			},
			scripts: func(cr *apiv1.PerconaServerMySQL) []fakeClientScript {
				return []fakeClientScript{allInstancesScript, masterScript(cr, mysql.PodName(cr, 0))}
			},
			wantExecs:    2,
			wantReplicas: 2,
		},
		"primary unknown keeps the current size": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				objs := pods(cr, 0, 1, 2)
				return append(objs[1:], stsWith(cr, 3, 3))
			},
			wantReplicas: 3,
			wantEvent:    "Warning ScaleDownWaiting Keeping 3 MySQL pods instead of 2: get primary",
		},
		"unreachable primary on a kept pod keeps the current size": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 1, 2), stsWith(cr, 3, 3))
			},
			scripts: func(cr *apiv1.PerconaServerMySQL) []fakeClientScript {
				return []fakeClientScript{allInstancesScript, primaryScript(cr, mysql.PodName(cr, 0), func(i *orchestrator.Instance) {
					i.IsLastCheckValid = false
				})}
			},
			wantExecs:    2,
			wantReplicas: 3,
			wantEvent:    "Warning ScaleDownWaiting Keeping 3 MySQL pods instead of 2: primary test-cluster-mysql-0 cannot take writes",
		},
		"read-only primary keeps the current size": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 1, 2), stsWith(cr, 3, 3))
			},
			scripts: func(cr *apiv1.PerconaServerMySQL) []fakeClientScript {
				return []fakeClientScript{allInstancesScript, primaryScript(cr, mysql.PodName(cr, 0), func(i *orchestrator.Instance) {
					i.ReadOnly = true
				})}
			},
			wantExecs:    2,
			wantReplicas: 3,
			wantEvent:    "Warning ScaleDownWaiting Keeping 3 MySQL pods instead of 2: primary test-cluster-mysql-0 cannot take writes",
		},
		"primary in a takeover keeps the current size": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 1, 2), stsWith(cr, 3, 3))
			},
			scripts: func(cr *apiv1.PerconaServerMySQL) []fakeClientScript {
				return []fakeClientScript{allInstancesScript, primaryScript(cr, mysql.PodName(cr, 0), func(i *orchestrator.Instance) {
					i.IsDowntimed = true
					i.DowntimeReason = orchestrator.DowntimeReasonSwitchover
				})}
			},
			wantExecs:    2,
			wantReplicas: 3,
			wantEvent:    "Warning ScaleDownWaiting Keeping 3 MySQL pods instead of 2: primary test-cluster-mysql-0 cannot take writes",
		},
		"no fit replica survives": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 1, 2), stsWith(cr, 3, 3))
			},
			scripts:      noFitReplica,
			wantExecs:    5,
			wantReplicas: 3,
			wantEvent:    "Warning ScaleDownWaiting Keeping 3 MySQL pods instead of 2: switchover: switchover async: no replica is fit to take over",
		},
		"deferred scale-down is undone when the primary moved onto a removed pod": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 1, 2), stsWith(cr, 2, 3))
			},
			scripts:      noFitReplica,
			wantExecs:    5,
			wantReplicas: 3,
			wantEvent:    "Warning ScaleDownWaiting Keeping 3 MySQL pods instead of 2: switchover: switchover async: no replica is fit to take over",
		},
		"deferred scale-down goes on while the primary is kept": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 1, 2), stsWith(cr, 2, 3))
			},
			scripts: func(cr *apiv1.PerconaServerMySQL) []fakeClientScript {
				return []fakeClientScript{allInstancesScript, masterScript(cr, mysql.PodName(cr, 1))}
			},
			wantExecs:    2,
			wantReplicas: 2,
		},
		"kept pod missing while a removed pod runs keeps the current size": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 2), stsWith(cr, 2, 2))
			},
			wantReplicas: 3,
			wantEvent:    "Warning ScaleDownWaiting Keeping 3 MySQL pods instead of 2: 1 of the 2 pods to keep exist",
		},
		"terminating pod is not held": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 1), terminatingPod(cr, 2), stsWith(cr, 2, 3))
			},
			wantReplicas: 2,
		},
		"primary is removed: switch over to a kept pod": {
			objects: func(cr *apiv1.PerconaServerMySQL) []client.Object {
				return append(pods(cr, 0, 1, 2), stsWith(cr, 3, 3))
			},
			scripts: func(cr *apiv1.PerconaServerMySQL) []fakeClientScript {
				primary, target := mysql.PodName(cr, 2), mysql.PodName(cr, 0)
				return []fakeClientScript{
					allInstancesScript,
					masterScript(cr, primary),
					raftLeaderScript,
					allInstancesScript,
					fitClusterScript(cr, target),
					masterScript(cr, primary),
					{
						cmd: orcURL(fmt.Sprintf("api/begin-downtime/%s/%d/%s/%s/240s",
							primary, mysql.DefaultPort, orchestrator.DowntimeOwner, orchestrator.DowntimeReasonSwitchover)),
						stdout: downtimeResp,
					},
					{
						cmd:    orcURL(fmt.Sprintf("api/graceful-master-takeover-auto/%s/%s/%d", cr.ClusterHint(), target, mysql.DefaultPort)),
						stdout: masterScript(cr, target).stdout,
					},
					{cmd: orcURL(fmt.Sprintf("api/end-downtime/%s/%d", primary, mysql.DefaultPort)), stdout: downtimeResp},
					allInstancesScript,
					masterScript(cr, target),
				}
			},
			wantExecs:    11,
			wantReplicas: 2,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newCR()
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(tc.objects(cr)...).WithStatusSubresource(cr).Build()
			fc := &fakeClient{disableCheck: tc.scripts == nil}
			recorder := record.NewFakeRecorder(10)
			if tc.scripts != nil {
				fc.scripts = tc.scripts(cr)
			}
			r := &PerconaServerMySQLReconciler{
				Client:        cli,
				Scheme:        s,
				ClientCmd:     fc,
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				Recorder:      recorder,
			}

			replicas, err := r.safeMySQLReplicas(t.Context(), cr, mysql.Name(cr))
			require.NoError(t, err)
			assert.Equal(t, tc.wantReplicas, replicas)
			assert.Equal(t, tc.wantExecs, fc.execCount)

			var events []string
			for len(recorder.Events) > 0 {
				events = append(events, <-recorder.Events)
			}
			if tc.wantEvent == "" {
				assert.NotContains(t, strings.Join(events, "\n"), eventScaleDownWaiting)
				return
			}
			require.NotEmpty(t, events)
			assert.True(t, strings.HasPrefix(events[len(events)-1], tc.wantEvent), events)
		})
	}
}

func TestCleanupMysqlKeepsServicesOfHeldPods(t *testing.T) {
	tests := map[string]struct {
		stsReplicas *int32
		pods        []int
		want        []string
	}{
		"scale-down lowered while a kept pod is missing: the running removed pod's Service stays": {
			stsReplicas: new(int32(2)),
			pods:        []int{0, 2},
			want:        []string{"test-cluster-mysql-0", "test-cluster-mysql-1", "test-cluster-mysql-2"},
		},
		"scale-down held: the removed pod's Service stays": {
			stsReplicas: new(int32(3)),
			want:        []string{"test-cluster-mysql-0", "test-cluster-mysql-1", "test-cluster-mysql-2"},
		},
		"scale-down done: the removed pod's Service goes": {
			stsReplicas: new(int32(2)),
			want:        []string{"test-cluster-mysql-0", "test-cluster-mysql-1"},
		},
		"no statefulset: the spec decides": {
			want: []string{"test-cluster-mysql-0", "test-cluster-mysql-1"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
			cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
			cr.Spec.MySQL.Size = 2
			cr.Spec.MySQL.Expose.Enabled = true

			held := cr.DeepCopy()
			held.Spec.MySQL.Size = 3
			exposer := mysql.Exposer(*held)
			objs := []client.Object{cr}
			for i := range 3 {
				objs = append(objs, exposer.Service(exposer.Name(strconv.Itoa(i))))
			}
			if tc.stsReplicas != nil {
				objs = append(objs, &appsv1.StatefulSet{
					Name:      mysql.Name(cr),
					Namespace: cr.Namespace,
					Spec:      appsv1.StatefulSetSpec{Replicas: tc.stsReplicas},
				})
			}
			for _, i := range tc.pods {
				p := readyPod(mysql.PodName(cr, i), cr.Namespace)
				p.Labels = mysql.MatchLabels(cr)
				objs = append(objs, &p)
			}

			s := newScheme(t)
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
			r := &PerconaServerMySQLReconciler{Client: cli, Scheme: s}

			require.NoError(t, r.cleanupMysql(t.Context(), cr))

			svcs := new(corev1.ServiceList)
			require.NoError(t, cli.List(t.Context(), svcs, client.InNamespace(cr.Namespace)))
			got := make([]string, 0, len(svcs.Items))
			for _, svc := range svcs.Items {
				got = append(got, svc.Name)
			}
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}

func TestWithServedMySQLSize(t *testing.T) {
	tests := map[string]struct {
		stsReplicas *int32
		stsRunning  int32
		pods        []int
		terminating []int
		want        int32
		wantSame    bool
	}{
		"statefulset lowered while the removed pod still runs": {stsReplicas: new(int32(2)), stsRunning: 3, want: 3},
		"removed pod runs while a kept pod is missing": {
			stsReplicas: new(int32(2)), stsRunning: 2, pods: []int{0, 2}, want: 3,
		},
		"terminating removed pod is not served": {
			stsReplicas: new(int32(2)), stsRunning: 2, pods: []int{0}, terminating: []int{2}, want: 2, wantSame: true,
		},
		"no statefulset":                  {want: 2, wantSame: true},
		"statefulset at the spec":         {stsReplicas: new(int32(2)), want: 2, wantSame: true},
		"statefulset below the spec":      {stsReplicas: new(int32(1)), want: 2, wantSame: true},
		"statefulset held above the spec": {stsReplicas: new(int32(3)), want: 3},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
			cr.Spec.MySQL.Size = 2

			var objs []client.Object
			if tc.stsReplicas != nil {
				objs = append(objs, &appsv1.StatefulSet{
					Name:      mysql.Name(cr),
					Namespace: cr.Namespace,
					Spec:      appsv1.StatefulSetSpec{Replicas: tc.stsReplicas},
					Status:    appsv1.StatefulSetStatus{Replicas: tc.stsRunning},
				})
			}
			for _, i := range tc.pods {
				p := readyPod(mysql.PodName(cr, i), cr.Namespace)
				p.Labels = mysql.MatchLabels(cr)
				objs = append(objs, &p)
			}
			for _, i := range tc.terminating {
				p := readyPod(mysql.PodName(cr, i), cr.Namespace)
				p.Labels = mysql.MatchLabels(cr)
				p.DeletionTimestamp = new(metav1.Now())
				p.Finalizers = []string{"test"}
				objs = append(objs, &p)
			}
			s := newScheme(t)
			r := &PerconaServerMySQLReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(), Scheme: s}

			got, err := r.withServedMySQLSize(t.Context(), cr)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Spec.MySQL.Size)
			assert.Equal(t, tc.wantSame, got == cr)
			assert.Equal(t, int32(2), cr.Spec.MySQL.Size, "the user's spec must not change")
		})
	}
}

func TestReconcileDatabaseScaleDown(t *testing.T) {
	tests := map[string]struct {
		clusterType          apiv1.ClusterType
		orchestratorDisabled bool
		wantReplicas         int32
		wantEvent            bool
	}{
		"async without orchestrator shrinks": {
			clusterType:          apiv1.ClusterTypeAsync,
			orchestratorDisabled: true,
			wantReplicas:         2,
		},
		"async primary unknown keeps the current size": {
			clusterType:  apiv1.ClusterTypeAsync,
			wantReplicas: 3,
			wantEvent:    true,
		},
		"group replication shrinks": {
			clusterType:  apiv1.ClusterTypeGR,
			wantReplicas: 2,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := readDefaultCRForUpgrade("test-cluster", "test-ns")
			cr.Spec.MySQL.ClusterType = tc.clusterType
			cr.Spec.MySQL.Size = 2
			cr.Status.MySQL.Size = 3
			if tc.orchestratorDisabled {
				cr.Spec.Orchestrator.Enabled = false
				cr.Spec.Unsafe.Orchestrator = true
			}
			cr.Spec.InitContainer.Image = "init-image"
			withDataVolume(cr, "2Gi")

			sts := &appsv1.StatefulSet{
				Name:      mysql.Name(cr),
				Namespace: cr.Namespace,
				Spec:      appsv1.StatefulSetSpec{Replicas: new(int32(3))},
			}

			s := newScheme(t)
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(cr, sts).WithStatusSubresource(cr).Build()
			recorder := record.NewFakeRecorder(100)
			r := &PerconaServerMySQLReconciler{
				Client:        cli,
				Scheme:        s,
				ClientCmd:     &fakeClient{disableCheck: true},
				ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
				Recorder:      recorder,
			}

			require.NoError(t, r.reconcileDatabase(t.Context(), cr))

			got := new(appsv1.StatefulSet)
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(sts), got))
			assert.Equal(t, tc.wantReplicas, *got.Spec.Replicas)
			assert.Equal(t, int32(2), cr.Spec.MySQL.Size, "the reconcile must not change the user's spec")

			var events []string
			for len(recorder.Events) > 0 {
				events = append(events, <-recorder.Events)
			}
			assert.Equal(t, tc.wantEvent, strings.Contains(strings.Join(events, "\n"), eventScaleDownWaiting), events)
		})
	}
}
