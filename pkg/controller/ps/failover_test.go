package ps

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

func TestHasWritablePrimary(t *testing.T) {
	tests := map[string]struct {
		primary  orchestrator.Instance
		writable bool
	}{
		"live and writable": {
			primary:  orchestrator.Instance{Alias: "cluster1-mysql-0", IsLastCheckValid: true},
			writable: true,
		},
		"read only": {
			primary: orchestrator.Instance{Alias: "cluster1-mysql-0", IsLastCheckValid: true, ReadOnly: true},
		},
		"dead but remembered as writable": {
			primary: orchestrator.Instance{Alias: "cluster1-mysql-0"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.writable, hasWritablePrimary(&tt.primary))
		})
	}
}

// Orchestrator clears a read-only primary with replicas, whatever the recovery
// filters say, so the operator only has to for a single pod.
func TestPrimaryNeedsWriteable(t *testing.T) {
	readOnly := orchestrator.Instance{Alias: "cluster1-mysql-0", IsLastCheckValid: true, ReadOnly: true}
	downtimed := func(reason string) orchestrator.Instance {
		i := readOnly
		i.IsDowntimed = true
		i.DowntimeReason = reason
		return i
	}

	tests := map[string]struct {
		size     int32
		primary  orchestrator.Instance
		expected bool
	}{
		"read only single pod": {
			size:     1,
			primary:  readOnly,
			expected: true,
		},
		"read only with replicas": {
			size: 3,
			primary: orchestrator.Instance{
				Alias: "cluster1-mysql-0", IsLastCheckValid: true, ReadOnly: true,
				Replicas: []orchestrator.InstanceKey{{Hostname: "cluster1-mysql-1", Port: 3306}},
			},
		},
		"writable single pod": {
			size:    1,
			primary: orchestrator.Instance{Alias: "cluster1-mysql-0", IsLastCheckValid: true},
		},
		"dead single pod remembered as read only": {
			size:    1,
			primary: orchestrator.Instance{Alias: "cluster1-mysql-0", ReadOnly: true},
		},
		"single pod downtimed for a switchover": {
			size:    1,
			primary: downtimed(orchestrator.DowntimeReasonSwitchover),
		},
		"single pod downtimed for a forced promotion": {
			size:    1,
			primary: downtimed(orchestrator.DowntimeReasonForcePromote),
		},
		"single pod downtimed for a backup": {
			size:     1,
			primary:  downtimed("ps-backup-backup1"),
			expected: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &apiv1.PerconaServerMySQL{}
			cr.Spec.MySQL.Size = tt.size

			assert.Equal(t, tt.expected, primaryNeedsWriteable(cr, &tt.primary))
		})
	}
}

func TestFrozenByFailedTakeover(t *testing.T) {
	const (
		uuidOld  = "108a6e23-0500-11f2-8d07-069a9f19a2c8"
		uuidPrim = "ed4f18b1-0502-11f2-af59-4aeead8ab43d"
		uuidRep  = "d21ef99d-0502-11f2-8284-fa2a94407135"
	)
	key := func(host string) orchestrator.InstanceKey {
		return orchestrator.InstanceKey{Hostname: host, Port: 3306}
	}

	// the state a takeover from mysql-2 to mysql-0 left behind once mysql-0
	// stopped on a duplicate key: mysql-1 was moved below mysql-0 before the wait
	frozen := func() []*orchestrator.Instance {
		return []*orchestrator.Instance{
			{
				Key: key("mysql-2"), Alias: "mysql-2", ReadOnly: true, IsLastCheckValid: true,
				ServerUUID: uuidPrim, ExecutedGtidSet: uuidOld + ":1-7511," + uuidPrim + ":1-372",
			},
			{
				Key: key("mysql-0"), Alias: "mysql-0", ReadOnly: true, IsLastCheckValid: true,
				MasterKey: key("mysql-2"), ReplicationIOThreadRunning: true,
				ServerUUID: uuidOld, ExecutedGtidSet: uuidOld + ":1-7511," + uuidPrim + ":1-368",
			},
			{
				Key: key("mysql-1"), Alias: "mysql-1", ReadOnly: true, IsLastCheckValid: true,
				MasterKey: key("mysql-0"), ReplicationIOThreadRunning: true, ReplicationSQLThreadRunning: true,
				ServerUUID: uuidRep, ExecutedGtidSet: uuidOld + ":1-7511," + uuidPrim + ":1-368",
			},
		}
	}
	downtimed := func(reason string) func(i []*orchestrator.Instance) {
		return func(i []*orchestrator.Instance) {
			i[0].IsDowntimed = true
			i[0].DowntimeReason = reason
		}
	}

	pod := func(name string, started bool) corev1.Pod {
		return corev1.Pod{
			Name: name,
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{Name: mysql.AppName, Started: new(started)}},
			},
		}
	}

	tests := map[string]struct {
		primary  string
		mutate   func(i []*orchestrator.Instance)
		extraPod *corev1.Pod
		expected bool
	}{
		"candidate stopped on an applier error": {
			primary:  "mysql-2",
			expected: true,
		},
		"candidate with both threads stopped": {
			primary:  "mysql-2",
			mutate:   func(i []*orchestrator.Instance) { i[1].ReplicationIOThreadRunning = false },
			expected: true,
		},
		"downtime of another kind, such as a backup's": {
			primary:  "mysql-2",
			mutate:   downtimed("ps-backup-backup1"),
			expected: true,
		},
		"replica replicating, left to orchestrator": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[1].ReplicationSQLThreadRunning = true },
		},
		"one of two direct replicas replicating": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[2].MasterKey = key("mysql-2") },
		},
		"primary writable": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[0].ReadOnly = false },
		},
		"primary unreachable": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[0].IsLastCheckValid = false },
		},
		"primary replicates from another instance": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[0].MasterKey = key("mysql-0") },
		},
		"takeover still running": {
			primary: "mysql-2",
			mutate:  downtimed(orchestrator.DowntimeReasonSwitchover),
		},
		"forced promotion running": {
			primary: "mysql-2",
			mutate:  downtimed(orchestrator.DowntimeReasonForcePromote),
		},
		"failover aborted on this primary": {
			primary: "mysql-2",
			mutate:  downtimed(orchestrator.DowntimeReasonLostInRecovery),
		},
		"candidate promoted and writable": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[1].ReadOnly = false },
		},
		"writable instance outside the replication tree": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[2].MasterKey = orchestrator.InstanceKey{}; i[2].ReadOnly = false },
		},
		"replica unreachable": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[2].IsLastCheckValid = false },
		},
		"replica has a transaction the primary lacks": {
			primary: "mysql-2",
			mutate: func(i []*orchestrator.Instance) {
				i[2].ExecutedGtidSet = uuidOld + ":1-7511," + uuidPrim + ":1-368," + uuidRep + ":1"
			},
		},
		"replica ahead of the primary": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[1].ExecutedGtidSet = uuidOld + ":1-7511," + uuidPrim + ":1-373" },
		},
		"unparsable primary GTID set": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[0].ExecutedGtidSet = "not-a-gtid-set" },
		},
		"unparsable replica GTID set": {
			primary: "mysql-2",
			mutate:  func(i []*orchestrator.Instance) { i[2].ExecutedGtidSet = "not-a-gtid-set" },
		},
		"primary without replicas": {
			primary: "mysql-2",
			mutate: func(i []*orchestrator.Instance) {
				i[1].MasterKey = orchestrator.InstanceKey{}
				i[2].MasterKey = orchestrator.InstanceKey{}
			},
		},
		"primary unknown to orchestrator": {
			primary: "mysql-5",
		},
		"started pod orchestrator has not discovered": {
			primary:  "mysql-2",
			extraPod: new(pod("mysql-3", true)),
		},
		"pod orchestrator has not discovered that has not started": {
			primary:  "mysql-2",
			extraPod: new(pod("mysql-3", false)),
			expected: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			instances := frozen()
			if tt.mutate != nil {
				tt.mutate(instances)
			}

			pods := []corev1.Pod{pod("mysql-0", true), pod("mysql-1", true), pod("mysql-2", true)}
			if tt.extraPod != nil {
				pods = append(pods, *tt.extraPod)
			}

			assert.Equal(t, tt.expected, frozenByFailedTakeover(key(tt.primary), instances, pods))
		})
	}
}

func TestStillPrimary(t *testing.T) {
	key := func(host string) orchestrator.InstanceKey {
		return orchestrator.InstanceKey{Hostname: host, Port: 3306}
	}
	primary := &orchestrator.Instance{Key: key("mysql-0")}

	tests := map[string]struct {
		primary   *orchestrator.Instance
		instances []*orchestrator.Instance
		want      bool
	}{
		"unchanged": {
			primary:   primary,
			instances: []*orchestrator.Instance{{Key: key("mysql-1"), MasterKey: key("mysql-0")}, {Key: key("mysql-0"), IsLastCheckValid: true}},
			want:      true,
		},
		"replicates from outside the cluster": {
			primary:   &orchestrator.Instance{Key: key("mysql-0"), MasterKey: key("external")},
			instances: []*orchestrator.Instance{{Key: key("mysql-0"), MasterKey: key("external"), IsLastCheckValid: true}},
			want:      true,
		},
		"demoted to a replica": {
			primary:   primary,
			instances: []*orchestrator.Instance{{Key: key("mysql-0"), MasterKey: key("mysql-1"), IsLastCheckValid: true}, {Key: key("mysql-1")}},
		},
		"takeover started": {
			primary: primary,
			instances: []*orchestrator.Instance{
				{Key: key("mysql-0"), IsLastCheckValid: true, IsDowntimed: true, DowntimeReason: orchestrator.DowntimeReasonSwitchover},
			},
		},
		"went read-only": {
			primary:   primary,
			instances: []*orchestrator.Instance{{Key: key("mysql-0"), IsLastCheckValid: true, ReadOnly: true}},
		},
		"died": {
			primary:   primary,
			instances: []*orchestrator.Instance{{Key: key("mysql-0")}},
		},
		"not in the cluster anymore": {
			primary:   primary,
			instances: []*orchestrator.Instance{{Key: key("mysql-1")}},
		},
		"no instances": {primary: primary},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, stillPrimary(tt.primary, tt.instances))
		})
	}
}

func TestSetFailoverConditions(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	writable := &orchestrator.Instance{Alias: "cluster1-mysql-0", IsLastCheckValid: true}
	dead := &orchestrator.Instance{Key: orchestrator.InstanceKey{Hostname: "cluster1-mysql-0"}, Alias: "cluster1-mysql-0"}
	switchover := &orchestrator.Instance{
		Alias: "cluster1-mysql-0", IsLastCheckValid: true, ReadOnly: true,
		IsDowntimed: true, DowntimeReason: orchestrator.DowntimeReasonSwitchover,
	}
	recovering := metav1.Condition{Type: apiv1.ConditionFailoverInProgress, Status: metav1.ConditionTrue, Reason: reasonRecovering}
	aborted := metav1.Condition{Type: apiv1.ConditionPrimaryWritable, Status: metav1.ConditionFalse, Reason: reasonFailoverAborted}
	unknown := metav1.Condition{Type: apiv1.ConditionFailoverInProgress, Status: metav1.ConditionUnknown, Reason: reasonFailoverUnknown}

	type want struct {
		writable   metav1.ConditionStatus
		reason     string
		inProgress metav1.ConditionStatus
	}

	tests := map[string]struct {
		existing  []metav1.Condition
		obs       failoverObservation
		onTimeout apiv1.FailoverPolicy
		want      want
	}{
		"writable primary": {
			obs:  failoverObservation{primary: writable, seenKnown: true},
			want: want{writable: metav1.ConditionTrue, reason: reasonPrimaryWritable},
		},
		"writable primary ends the failover": {
			existing: []metav1.Condition{recovering},
			obs:      failoverObservation{primary: writable, failover: orchestrator.Failover{FirstSeen: now.Add(-time.Minute)}, seenKnown: true},
			want:     want{writable: metav1.ConditionTrue, reason: reasonPrimaryWritable},
		},
		"orchestrator cannot tell the primary": {
			existing: []metav1.Condition{recovering},
			want:     want{writable: metav1.ConditionUnknown, reason: reasonOrchestratorUnavailable},
		},
		"primary without an alias": {
			obs:  failoverObservation{primary: &orchestrator.Instance{}},
			want: want{writable: metav1.ConditionUnknown, reason: reasonOrchestratorUnavailable},
		},
		"switchover": {
			obs:  failoverObservation{primary: switchover},
			want: want{writable: metav1.ConditionFalse, reason: reasonSwitchover},
		},
		"switchover with the old primary writable again": {
			obs:  failoverObservation{primary: &orchestrator.Instance{Alias: "cluster1-mysql-0", IsLastCheckValid: true, IsDowntimed: true, DowntimeReason: orchestrator.DowntimeReasonSwitchover}},
			want: want{writable: metav1.ConditionTrue, reason: reasonPrimaryWritable},
		},
		"within the timeout": {
			obs:  failoverObservation{primary: dead, failover: orchestrator.Failover{FirstSeen: now.Add(-59 * time.Minute)}, seenKnown: true},
			want: want{writable: metav1.ConditionFalse, reason: reasonRecovering, inProgress: metav1.ConditionTrue},
		},
		"past the timeout while the last attempt may still succeed": {
			obs:  failoverObservation{primary: dead, failover: orchestrator.Failover{FirstSeen: now.Add(-time.Hour - orchestrator.FailoverOverrun + time.Second)}, seenKnown: true},
			want: want{writable: metav1.ConditionFalse, reason: reasonRecovering, inProgress: metav1.ConditionTrue},
		},
		"past the timeout and the last attempt": {
			existing: []metav1.Condition{recovering},
			obs:      failoverObservation{primary: dead, failover: orchestrator.Failover{FirstSeen: now.Add(-time.Hour - orchestrator.FailoverOverrun - time.Second)}, seenKnown: true},
			want:     want{writable: metav1.ConditionFalse, reason: reasonFailoverAborted},
		},
		"past the timeout with a policy that promotes anyway": {
			obs:       failoverObservation{primary: dead, failover: orchestrator.Failover{FirstSeen: now.Add(-2 * time.Hour)}, seenKnown: true},
			onTimeout: apiv1.FailoverPolicyForce,
			want:      want{writable: metav1.ConditionFalse, reason: reasonRecovering, inProgress: metav1.ConditionTrue},
		},
		"judged by the timeout the hook pinned": {
			existing: []metav1.Condition{recovering},
			obs:      failoverObservation{primary: dead, failover: orchestrator.Failover{FirstSeen: now.Add(-30 * time.Minute), Timeout: time.Minute}, seenKnown: true},
			want:     want{writable: metav1.ConditionFalse, reason: reasonFailoverAborted},
		},
		"nothing timing a failover is not an abort": {
			obs:  failoverObservation{primary: dead, seenKnown: true},
			want: want{writable: metav1.ConditionFalse, reason: reasonNoWritablePrimary},
		},
		"an abort stays one once its mark is gone": {
			existing: []metav1.Condition{aborted},
			obs:      failoverObservation{primary: dead, seenKnown: true},
			want:     want{writable: metav1.ConditionFalse, reason: reasonFailoverAborted},
		},
		"unreadable timing does not keep a running failover": {
			existing: []metav1.Condition{recovering},
			obs:      failoverObservation{primary: dead},
			want:     want{writable: metav1.ConditionFalse, reason: reasonFailoverUnknown, inProgress: metav1.ConditionUnknown},
		},
		"unreadable timing keeps an abort": {
			existing: []metav1.Condition{aborted},
			obs:      failoverObservation{primary: dead},
			want:     want{writable: metav1.ConditionFalse, reason: reasonFailoverAborted},
		},
		"orchestrator that cannot tell the primary keeps an abort": {
			existing: []metav1.Condition{aborted},
			want:     want{writable: metav1.ConditionFalse, reason: reasonFailoverAborted},
		},
		"a writable primary ends an abort": {
			existing: []metav1.Condition{aborted},
			obs:      failoverObservation{primary: writable},
			want:     want{writable: metav1.ConditionTrue, reason: reasonPrimaryWritable},
		},
		"autoRecovery off": {
			obs:  failoverObservation{primary: dead, autoRecoveryOff: true},
			want: want{writable: metav1.ConditionFalse, reason: reasonAutoRecoveryDisabled},
		},
		"autoRecovery off replaces an abort": {
			existing: []metav1.Condition{aborted},
			obs:      failoverObservation{primary: dead, autoRecoveryOff: true},
			want:     want{writable: metav1.ConditionFalse, reason: reasonAutoRecoveryDisabled},
		},
		"autoRecovery off with a writable primary": {
			obs:  failoverObservation{primary: writable, autoRecoveryOff: true},
			want: want{writable: metav1.ConditionTrue, reason: reasonPrimaryWritable},
		},
		"autoRecovery off during a switchover": {
			obs:  failoverObservation{primary: switchover, autoRecoveryOff: true},
			want: want{writable: metav1.ConditionFalse, reason: reasonSwitchover},
		},
		"readable timing replaces unknown": {
			existing: []metav1.Condition{unknown},
			obs:      failoverObservation{primary: dead, failover: orchestrator.Failover{FirstSeen: now.Add(-time.Minute)}, seenKnown: true},
			want:     want{writable: metav1.ConditionFalse, reason: reasonRecovering, inProgress: metav1.ConditionTrue},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// what the hook pins at its first attempt, unless the case does
			spec := &apiv1.FailoverSpec{OnTimeout: tt.onTimeout}
			spec.SetDefaults()
			if f := &tt.obs.failover; !f.FirstSeen.IsZero() {
				if f.Timeout == 0 {
					f.Timeout = spec.TimeoutDuration()
				}
				f.Policy = spec.OnTimeout
			}
			conds := append([]metav1.Condition(nil), tt.existing...)

			setFailoverConditions(&conds, 3, tt.obs, now)

			// updateFailoverConditions diffs one run and writes another
			again := append([]metav1.Condition(nil), tt.existing...)
			setFailoverConditions(&again, 3, tt.obs, now)
			assert.Equal(t, conds, again)

			pw := meta.FindStatusCondition(conds, apiv1.ConditionPrimaryWritable)
			require.NotNil(t, pw)
			assert.Equal(t, tt.want.writable, pw.Status)
			assert.Equal(t, tt.want.reason, pw.Reason)
			assert.Equal(t, int64(3), pw.ObservedGeneration)

			fip := meta.FindStatusCondition(conds, apiv1.ConditionFailoverInProgress)
			if tt.want.inProgress == "" {
				assert.Nil(t, fip)
			} else {
				require.NotNil(t, fip)
				assert.Equal(t, tt.want.inProgress, fip.Status)
			}
		})
	}
}

func TestSetFailoverConditionsNamesTheDeadline(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	spec := &apiv1.FailoverSpec{}
	spec.SetDefaults()

	tests := map[string]struct {
		candidate string
		want      string
	}{
		"before an attempt picked a candidate": {
			want: "Recovering the transactions stranded on cluster1-mysql-0 before a replica is promoted." +
				" The cluster has no writable primary until that is done or until 2026-12-09T12:50:00Z, when the Abort policy applies.",
		},
		"names the candidate": {
			candidate: "cluster1-mysql-2",
			want: "Recovering the transactions stranded on cluster1-mysql-0 before cluster1-mysql-2 is promoted." +
				" The cluster has no writable primary until that is done or until 2026-12-09T12:50:00Z, when the Abort policy applies.",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var conds []metav1.Condition

			setFailoverConditions(&conds, 1, failoverObservation{
				primary: &orchestrator.Instance{Key: orchestrator.InstanceKey{Hostname: "cluster1-mysql-0"}, Alias: "cluster1-mysql-0"},
				failover: orchestrator.Failover{
					FirstSeen: now.Add(-10 * time.Minute),
					Timeout:   spec.TimeoutDuration(),
					Policy:    spec.OnTimeout,
					Candidate: tt.candidate,
				},
				seenKnown: true,
			}, now)

			fip := meta.FindStatusCondition(conds, apiv1.ConditionFailoverInProgress)
			require.NotNil(t, fip)
			assert.Equal(t, tt.want, fip.Message)
		})
	}
}

func TestFailoverConditionsDropAsyncFailoverBlocked(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "upgraded")
	require.NoError(t, err)
	cr.Spec.CRVersion = "1.4.0"
	cr.Spec.MySQL.Size = 3
	cr.Status.Conditions = []metav1.Condition{{
		Type: apiv1.ConditionAsyncFailoverBlocked, Status: metav1.ConditionTrue, Reason: reasonNoWritablePrimary, //nolint:staticcheck
		LastTransitionTime: metav1.Now(),
	}}

	r := &PerconaServerMySQLReconciler{
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build(),
	}

	writable := &orchestrator.Instance{Alias: "upgraded-mysql-0", IsLastCheckValid: true}
	require.NoError(t, r.writeFailoverConditions(t.Context(), cr, failoverObservation{primary: writable, seenKnown: true}))

	got := new(apiv1.PerconaServerMySQL)
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionAsyncFailoverBlocked)) //nolint:staticcheck
	assert.NotNil(t, meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionPrimaryWritable))
}

// the reconcile waits for the operator's own switchover, so the observer only
// sees it through markSwitchover, and puts the condition back once it is done
func TestMarkSwitchover(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "switchover")
	require.NoError(t, err)
	cr.Spec.CRVersion = "1.4.0"
	cr.Spec.MySQL.Size = 3
	cr.Status.Conditions = []metav1.Condition{{
		Type: apiv1.ConditionPrimaryWritable, Status: metav1.ConditionTrue, Reason: reasonPrimaryWritable,
		Message: "The cluster has a writable primary", ObservedGeneration: cr.Generation,
		LastTransitionTime: metav1.Now(),
	}}

	r := &PerconaServerMySQLReconciler{
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build(),
	}

	require.NoError(t, r.markSwitchover(t.Context(), cr))

	got := new(apiv1.PerconaServerMySQL)
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
	pw := meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionPrimaryWritable)
	require.NotNil(t, pw)
	assert.Equal(t, metav1.ConditionFalse, pw.Status)
	assert.Equal(t, reasonSwitchover, pw.Reason)

	writable := &orchestrator.Instance{Alias: "switchover-mysql-1", IsLastCheckValid: true}
	require.NoError(t, r.writeFailoverConditions(t.Context(), cr, failoverObservation{primary: writable, seenKnown: true}))

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
	pw = meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionPrimaryWritable)
	require.NotNil(t, pw)
	assert.Equal(t, metav1.ConditionTrue, pw.Status)
	assert.Equal(t, reasonPrimaryWritable, pw.Reason)
}

func TestMarkSwitchoverBefore140(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "legacy")
	require.NoError(t, err)
	cr.Spec.CRVersion = "1.3.0"

	r := &PerconaServerMySQLReconciler{
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build(),
	}

	require.NoError(t, r.markSwitchover(t.Context(), cr))

	got := new(apiv1.PerconaServerMySQL)
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionPrimaryWritable))
}

func TestFailoverConditionsBefore140(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "legacy")
	require.NoError(t, err)
	cr.Spec.CRVersion = "1.3.0"
	cr.Spec.MySQL.Size = 3

	r := &PerconaServerMySQLReconciler{
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build(),
	}

	dead := &orchestrator.Instance{Alias: "legacy-mysql-0", ReadOnly: true}
	require.NoError(t, r.writeFailoverConditions(t.Context(), cr, failoverObservation{primary: dead}))

	got := new(apiv1.PerconaServerMySQL)
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
	blocked := meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionAsyncFailoverBlocked) //nolint:staticcheck
	require.NotNil(t, blocked)
	assert.Equal(t, metav1.ConditionTrue, blocked.Status)
	assert.Equal(t, reasonNoWritablePrimary, blocked.Reason)
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionPrimaryWritable))
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionFailoverInProgress))

	require.NoError(t, r.removeFailoverConditions(t.Context(), got))
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
	assert.NotNil(t, meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionAsyncFailoverBlocked)) //nolint:staticcheck
}

// A forced takeover leaves the old primary writing and never re-points it, so
// with a writable primary it splits the cluster instead of unblocking it.
// a single-pod cluster reaches the conditions only through the force-promote
// annotation; reporting them there would make them come and go with it
func TestFailoverConditionsSinglePod(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "single")
	require.NoError(t, err)
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
	cr.Spec.MySQL.Size = 1
	cr.Spec.Orchestrator.Enabled = true
	cr.Spec.Orchestrator.Size = 3
	cr.Status.Conditions = []metav1.Condition{{
		Type: apiv1.ConditionPrimaryWritable, Status: metav1.ConditionFalse, Reason: reasonNoWritablePrimary,
		LastTransitionTime: metav1.Now(),
	}}
	require.True(t, cr.CompareVersion("1.4.0") >= 0)

	r := &PerconaServerMySQLReconciler{
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build(),
	}

	require.NoError(t, r.reconcileFailoverConditions(t.Context(), cr))

	got := new(apiv1.PerconaServerMySQL)
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionPrimaryWritable))
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionFailoverInProgress))
}

func TestReconcileForcePromoteRefusesWritablePrimary(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "force-promote")
	require.NoError(t, err)
	cr.Annotations = map[string]string{naming.AnnotationForcePromote.String(): "async-failover-mysql-1"}

	recorder := record.NewFakeRecorder(10)
	r := &PerconaServerMySQLReconciler{
		Client:   fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr).Build(),
		Recorder: recorder,
	}

	primary := &orchestrator.Instance{Alias: "async-failover-mysql-0", IsLastCheckValid: true}

	// A nil orcPod and ClientCmd make any call to orchestrator panic.
	require.NoError(t, r.reconcileForcePromote(t.Context(), cr, nil, cr.ClusterHint(), primary))

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.NotContains(t, cr.Annotations, naming.AnnotationForcePromote.String())

	require.Len(t, recorder.Events, 1)
	event := <-recorder.Events
	assert.Contains(t, event, naming.EventFailoverForced)
	assert.Contains(t, event, "async-failover-mysql-0 is a writable primary")
}

const (
	forcePromoteCluster    = "async-failover-mysql-0:3306"
	forcePromoteOldPrimary = "async-failover-mysql-0"
)

func forcePromoteScripts(t *testing.T, refresh []fakeClientScript, takeover ...fakeClientScript) []fakeClientScript {
	t.Helper()

	instances, err := json.Marshal([]orchestrator.Instance{
		{Alias: forcePromoteOldPrimary, ClusterName: forcePromoteCluster},
		{Alias: "async-failover-mysql-1", ClusterName: forcePromoteCluster, IsLastCheckValid: true},
	})
	require.NoError(t, err)

	scripts := []fakeClientScript{
		{cmd: orcURL("api/cluster/" + forcePromoteCluster), stdout: instances},
		{cmd: orcURL("api/begin-downtime/" + forcePromoteOldPrimary + "/3306/percona-server-mysql-operator/force-promote/300s"), stdout: downtimeResp},
	}
	scripts = append(scripts, refresh...)
	scripts = append(scripts, takeover...)

	return append(scripts, fakeClientScript{cmd: orcURL("api/end-downtime/" + forcePromoteOldPrimary + "/3306"), stdout: okResp(t)})
}

func okResp(t *testing.T) []byte {
	t.Helper()

	ok, err := json.Marshal(map[string]string{"Code": "OK"})
	require.NoError(t, err)

	return ok
}

// reachable is what orchestrator answers when it can read the old primary now.
func reachable(t *testing.T, readOnly bool) []fakeClientScript {
	t.Helper()

	instance, err := json.Marshal(orchestrator.Instance{
		Key:              orchestrator.InstanceKey{Hostname: forcePromoteOldPrimary, Port: 3306},
		Alias:            forcePromoteOldPrimary,
		ReadOnly:         readOnly,
		IsLastCheckValid: true,
	})
	require.NoError(t, err)

	return []fakeClientScript{
		{cmd: orcURL("api/refresh/" + forcePromoteOldPrimary + "/3306"), stdout: okResp(t)},
		{cmd: orcURL("api/instance/" + forcePromoteOldPrimary + "/3306"), stdout: instance},
	}
}

func unreachable(t *testing.T) []fakeClientScript {
	t.Helper()

	failed, err := json.Marshal(map[string]string{"Code": "ERROR", "Message": "dial tcp: i/o timeout"})
	require.NoError(t, err)

	return []fakeClientScript{{cmd: orcURL("api/refresh/" + forcePromoteOldPrimary + "/3306"), stdout: failed}}
}

func takeover(t *testing.T, result []byte) []fakeClientScript {
	t.Helper()

	return []fakeClientScript{
		{cmd: orcURL("api/register-candidate/async-failover-mysql-1/3306/prefer"), stdout: okResp(t)},
		{cmd: orcURL("api/force-master-takeover/" + forcePromoteCluster + "/async-failover-mysql-1/3306"), stdout: result},
	}
}

func forcePromoteReconciler(t *testing.T, fc *fakeClient) (*PerconaServerMySQLReconciler, *apiv1.PerconaServerMySQL, *record.FakeRecorder) {
	t.Helper()

	cr, err := readDefaultCR("async-failover", "force-promote")
	require.NoError(t, err)
	cr.Annotations = map[string]string{naming.AnnotationForcePromote.String(): "async-failover-mysql-1"}

	recorder := record.NewFakeRecorder(10)

	return &PerconaServerMySQLReconciler{
		Client:    fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr).Build(),
		ClientCmd: fc,
		Recorder:  recorder,
	}, cr, recorder
}

func deadPrimary() *orchestrator.Instance {
	return &orchestrator.Instance{Key: orchestrator.InstanceKey{Hostname: forcePromoteOldPrimary, Port: 3306}, Alias: forcePromoteOldPrimary}
}

func TestReconcileForcePromoteRetriesTakeoverNotAttempted(t *testing.T) {
	notAttempted, err := json.Marshal(map[string]string{
		"Code":    "ERROR",
		"Message": "Unexpected error: recovery not attempted. This should not happen",
	})
	require.NoError(t, err)

	fc := &fakeClient{scripts: forcePromoteScripts(t, unreachable(t), takeover(t, notAttempted)...)}
	r, cr, recorder := forcePromoteReconciler(t, fc)

	err = r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, deadPrimary())
	require.ErrorIs(t, err, orchestrator.ErrRecoveryNotAttempted)
	assert.Equal(t, len(fc.scripts), fc.execCount, "the downtime must be ended on a retry too")

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.Equal(t, "async-failover-mysql-1", cr.Annotations[naming.AnnotationForcePromote.String()])
	assert.Empty(t, recorder.Events)
}

func TestReconcileForcePromoteRefusesPrimaryWritableOnRefresh(t *testing.T) {
	fc := &fakeClient{scripts: forcePromoteScripts(t, reachable(t, false))}
	r, cr, recorder := forcePromoteReconciler(t, fc)

	primary := deadPrimary()
	primary.ReadOnly = true
	primary.IsLastCheckValid = true

	require.NoError(t, r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, primary))
	assert.Equal(t, len(fc.scripts), fc.execCount, "no takeover may follow a writable refresh")

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.NotContains(t, cr.Annotations, naming.AnnotationForcePromote.String())

	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, forcePromoteOldPrimary+" is a writable primary")
}

func TestReconcileForcePromoteRefusesReachableReadOnlyPrimary(t *testing.T) {
	fc := &fakeClient{scripts: forcePromoteScripts(t, reachable(t, true))}
	r, cr, recorder := forcePromoteReconciler(t, fc)

	require.NoError(t, r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, deadPrimary()))
	assert.Equal(t, len(fc.scripts), fc.execCount, "no takeover may follow a reachable primary")

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.NotContains(t, cr.Annotations, naming.AnnotationForcePromote.String())

	require.Len(t, recorder.Events, 1)
	event := <-recorder.Events
	assert.Contains(t, event, forcePromoteOldPrimary+" is back read-only")
	assert.Contains(t, event, "IO and SQL threads running")
}

func TestReconcileForcePromoteTakesOverUnreachablePrimary(t *testing.T) {
	fc := &fakeClient{scripts: forcePromoteScripts(t, unreachable(t), takeover(t, okResp(t))...)}
	r, cr, _ := forcePromoteReconciler(t, fc)

	require.NoError(t, r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, deadPrimary()))
	assert.Equal(t, len(fc.scripts)-1, fc.execCount,
		"orchestrator's lost-in-recovery downtime has replaced ours, and ending it would drop that one")
}

func TestReconcileForcePromoteEndsDowntimeOnFailedTakeover(t *testing.T) {
	failed, err := json.Marshal(map[string]string{"Code": "ERROR", "Message": "no candidate"})
	require.NoError(t, err)

	fc := &fakeClient{scripts: forcePromoteScripts(t, unreachable(t), takeover(t, failed)...)}
	r, cr, recorder := forcePromoteReconciler(t, fc)

	require.NoError(t, r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, deadPrimary()))
	assert.Equal(t, len(fc.scripts), fc.execCount)

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.NotContains(t, cr.Annotations, naming.AnnotationForcePromote.String())

	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, "Could not force the promotion of async-failover-mysql-1")
}

func TestReconcileForcePromoteRetriesForeignDowntime(t *testing.T) {
	fc := &fakeClient{scripts: forcePromoteScripts(t, unreachable(t), takeover(t, okResp(t))...)}
	r, cr, recorder := forcePromoteReconciler(t, fc)

	primary := deadPrimary()
	primary.IsDowntimed = true
	primary.DowntimeOwner = orchestrator.DowntimeOwner
	primary.DowntimeReason = orchestrator.DowntimeReasonSwitchover

	err := r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, primary)
	require.Error(t, err)
	assert.Contains(t, err.Error(), orchestrator.DowntimeReasonSwitchover)
	assert.Equal(t, 1, fc.execCount, "only the cluster read may run, never a downtime")

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.Contains(t, cr.Annotations, naming.AnnotationForcePromote.String())
	assert.Empty(t, recorder.Events)
}

func TestReconcileForcePromoteRetriesFailedDowntime(t *testing.T) {
	fc := &fakeClient{scripts: forcePromoteScripts(t, unreachable(t), takeover(t, okResp(t))...)}
	fc.scripts[1].err = errors.New("connection reset")
	r, cr, recorder := forcePromoteReconciler(t, fc)

	require.Error(t, r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, deadPrimary()))
	// Every exec runs in script order, so a refresh, takeover or end-downtime
	// would have consumed the next script.
	assert.Equal(t, 2, fc.execCount)

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.Contains(t, cr.Annotations, naming.AnnotationForcePromote.String())
	assert.Empty(t, recorder.Events)
}

func TestReconcileForcePromoteRefusesUnknownPrimary(t *testing.T) {
	r, cr, recorder := forcePromoteReconciler(t, nil)
	r.ClientCmd = nil

	require.NoError(t, r.reconcileForcePromote(t.Context(), cr, nil, forcePromoteCluster, &orchestrator.Instance{}))

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.NotContains(t, cr.Annotations, naming.AnnotationForcePromote.String())

	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, "orchestrator does not know the cluster's primary")
}

func TestReconcileForcePromoteRetriesFailedReadAfterRefresh(t *testing.T) {
	failed, err := json.Marshal(map[string]string{"Code": "ERROR", "Message": "instance not found"})
	require.NoError(t, err)

	refresh := []fakeClientScript{
		{cmd: orcURL("api/refresh/" + forcePromoteOldPrimary + "/3306"), stdout: okResp(t)},
		{cmd: orcURL("api/instance/" + forcePromoteOldPrimary + "/3306"), stdout: failed},
	}
	fc := &fakeClient{scripts: forcePromoteScripts(t, refresh)}
	r, cr, recorder := forcePromoteReconciler(t, fc)

	require.Error(t, r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, deadPrimary()))
	assert.Equal(t, len(fc.scripts), fc.execCount, "no takeover may follow, and the downtime must end")

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.Contains(t, cr.Annotations, naming.AnnotationForcePromote.String())
	assert.Empty(t, recorder.Events)
}

func TestReconcileForcePromoteRetriesRefreshTransportFailure(t *testing.T) {
	refresh := []fakeClientScript{
		{cmd: orcURL("api/refresh/" + forcePromoteOldPrimary + "/3306"), err: errors.New("connection reset")},
	}
	fc := &fakeClient{scripts: forcePromoteScripts(t, refresh)}
	r, cr, recorder := forcePromoteReconciler(t, fc)

	require.Error(t, r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, deadPrimary()))
	assert.Equal(t, len(fc.scripts), fc.execCount, "no takeover may follow, and the downtime must end")

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.Contains(t, cr.Annotations, naming.AnnotationForcePromote.String())
	assert.Empty(t, recorder.Events)
}
func TestReconcileForcePromoteRetriesFailedRefreshOfReachablePrimary(t *testing.T) {
	fc := &fakeClient{scripts: forcePromoteScripts(t, unreachable(t))}
	r, cr, recorder := forcePromoteReconciler(t, fc)

	primary := deadPrimary()
	primary.ReadOnly = true
	primary.IsLastCheckValid = true

	err := r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, primary)
	require.ErrorIs(t, err, orchestrator.ErrInstanceUnreachable, "orchestrator just read it, so a failed refresh is no proof it is down")
	assert.Equal(t, len(fc.scripts), fc.execCount)

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.Contains(t, cr.Annotations, naming.AnnotationForcePromote.String())
	assert.Empty(t, recorder.Events)
}

// An orphaned primary claims the cluster's alias as well, so a promotion
// requested while orchestrator sees two live clusters could land on either.
func TestReconcileAsyncFailoverRefusesSplitTopology(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "split")
	require.NoError(t, err)
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
	cr.Spec.MySQL.Size = 3
	cr.Spec.Orchestrator.Enabled = true
	cr.Spec.Orchestrator.Size = 3
	cr.Annotations = map[string]string{naming.AnnotationForcePromote.String(): "true"}

	orcPod := &corev1.Pod{
		Name:      orchestrator.PodName(cr, 0),
		Namespace: cr.Namespace,
		Labels:    orchestrator.MatchLabels(cr),
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	instances, err := json.Marshal([]orchestrator.Instance{
		{Alias: "async-failover-mysql-0", ClusterName: "async-failover-mysql-0:3306"},
		{Alias: "async-failover-mysql-1", ClusterName: "async-failover-mysql-0:3306", IsLastCheckValid: true},
		{Alias: "async-failover-mysql-2", ClusterName: "async-failover-mysql-2:3306", IsLastCheckValid: true},
	})
	require.NoError(t, err)

	fc := &fakeClient{scripts: []fakeClientScript{allInstancesScriptWith(instances)}}
	recorder := record.NewFakeRecorder(10)
	r := &PerconaServerMySQLReconciler{
		Client:    fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr, orcPod).Build(),
		ClientCmd: fc,
		Recorder:  recorder,
	}

	require.NoError(t, r.reconcileAsyncFailover(t.Context(), cr))

	// Nothing past the lookup: no primary read, no candidate, no takeover.
	assert.Equal(t, 1, fc.execCount)

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.NotContains(t, cr.Annotations, naming.AnnotationForcePromote.String())

	require.Len(t, recorder.Events, 1)
	event := <-recorder.Events
	assert.Contains(t, event, naming.EventFailoverForced)
	assert.Contains(t, event, "orchestrator sees more than one live cluster: async-failover-mysql-0:3306, async-failover-mysql-2:3306")
}

// Readiness has to see the orphan too: judged by whichever cluster holds the
// alias, a cluster whose old primary is running on its own looks healthy.
func TestIsAsyncReadyReportsSplitTopology(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "split")
	require.NoError(t, err)

	orcPod := &corev1.Pod{
		Name:      orchestrator.PodName(cr, 0),
		Namespace: cr.Namespace,
		Labels:    orchestrator.MatchLabels(cr),
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	instances, err := json.Marshal([]orchestrator.Instance{
		{Alias: "async-failover-mysql-0", ClusterName: "async-failover-mysql-0:3306", IsLastCheckValid: true},
		{Alias: "async-failover-mysql-1", ClusterName: "async-failover-mysql-0:3306", IsLastCheckValid: true},
		{Alias: "async-failover-mysql-2", ClusterName: "async-failover-mysql-2:3306", IsLastCheckValid: true},
	})
	require.NoError(t, err)

	r := &PerconaServerMySQLReconciler{
		Client:    fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(orcPod).Build(),
		ClientCmd: &fakeClient{scripts: []fakeClientScript{allInstancesScriptWith(instances)}},
	}

	ready, msg, _, err := r.isAsyncReady(t.Context(), cr)
	require.NoError(t, err)
	assert.False(t, ready)
	assert.Contains(t, msg, "orchestrator sees more than one live cluster: async-failover-mysql-0:3306, async-failover-mysql-2:3306")
}

// A failover renames the cluster after the promoted primary while the recovery
// that promoted it keeps the old name, so the sweep has to find it by alias.
func TestReconcileAsyncFailoverAcksStaleRecoveryOfRenamedCluster(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "renamed")
	require.NoError(t, err)
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
	cr.Spec.MySQL.Size = 3
	cr.Spec.Orchestrator.Enabled = true
	cr.Spec.Orchestrator.Size = 3

	orcPod := &corev1.Pod{
		Name:      orchestrator.PodName(cr, 0),
		Namespace: cr.Namespace,
		Labels:    orchestrator.MatchLabels(cr),
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	instances, err := json.Marshal([]orchestrator.Instance{
		{Alias: "async-failover-mysql-0", ClusterName: "async-failover-mysql-2:3306", IsLastCheckValid: true},
		{Alias: "async-failover-mysql-1", ClusterName: "async-failover-mysql-2:3306", IsLastCheckValid: true},
		{Alias: "async-failover-mysql-2", ClusterName: "async-failover-mysql-2:3306", IsLastCheckValid: true},
	})
	require.NoError(t, err)

	uid := "1790238958385238030:553a064110b0d0e2356aac15ad73eabfbeb9aff81e0be4b264d20e27470bc7ee"
	recs, err := json.Marshal([]orchestrator.Recovery{
		{UID: uid, IsActive: true, IsSuccessful: true, RecoveryEndTimestamp: "2026-09-24 08:38:17"},
	})
	require.NoError(t, err)
	acked, err := json.Marshal(map[string]string{"Code": "OK"})
	require.NoError(t, err)

	fc := &fakeClient{scripts: []fakeClientScript{
		allInstancesScriptWith(instances),
		{
			cmd:    orcURL(fmt.Sprintf("api/audit-recovery/alias/%s?unacknowledged=true", cr.ClusterHint())),
			stdout: recs,
		},
		{
			cmd:    orcURL(fmt.Sprintf("api/ack-recovery/uid/%s?comment=%s", uid, url.QueryEscape(staleRecoveryComment))),
			stdout: acked,
		},
	}}
	r := &PerconaServerMySQLReconciler{
		Client:    fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr, orcPod).WithStatusSubresource(cr).Build(),
		ClientCmd: fc,
		Recorder:  record.NewFakeRecorder(10),
	}

	require.NoError(t, r.reconcileAsyncFailover(t.Context(), cr))
	assert.Equal(t, len(fc.scripts), fc.execCount, "no primary read without the force-promote annotation")
}

// The conditions are kept up to date without acting on the cluster, even with
// the force-promote annotation set.
func TestReconcileFailoverConditionsReplacesStaleConditions(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "report")
	require.NoError(t, err)
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
	cr.Spec.MySQL.Size = 3
	cr.Spec.Orchestrator.Enabled = true
	cr.Spec.Orchestrator.Size = 3
	cr.Annotations = map[string]string{naming.AnnotationForcePromote.String(): "true"}
	cr.Status.Conditions = []metav1.Condition{{
		Type:   apiv1.ConditionPrimaryWritable,
		Status: metav1.ConditionTrue,
		Reason: reasonPrimaryWritable,
	}}

	orcPod := &corev1.Pod{
		Name:      orchestrator.PodName(cr, 0),
		Namespace: cr.Namespace,
		Labels:    orchestrator.MatchLabels(cr),
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	instances, err := json.Marshal([]orchestrator.Instance{
		{Alias: "async-failover-mysql-0", ClusterName: "async-failover-mysql-0:3306"},
		{Alias: "async-failover-mysql-1", ClusterName: "async-failover-mysql-0:3306", IsLastCheckValid: true},
		{Alias: "async-failover-mysql-2", ClusterName: "async-failover-mysql-0:3306", IsLastCheckValid: true},
	})
	require.NoError(t, err)

	fc := &fakeClient{scripts: []fakeClientScript{
		allInstancesScriptWith(instances),
		{
			cmd: orcURL("api/master/async-failover-mysql-0:3306"),
			err: errors.New("orchestrator is down"),
		},
	}}
	recorder := record.NewFakeRecorder(10)
	r := &PerconaServerMySQLReconciler{
		Client:    fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr, orcPod).WithStatusSubresource(cr).Build(),
		ClientCmd: fc,
		Recorder:  recorder,
	}

	require.NoError(t, r.reconcileFailoverConditions(t.Context(), cr))
	assert.Equal(t, len(fc.scripts), fc.execCount, "no recovery sweep")

	got := new(apiv1.PerconaServerMySQL)
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
	assert.Contains(t, got.Annotations, naming.AnnotationForcePromote.String())
	assert.Empty(t, recorder.Events)

	pw := meta.FindStatusCondition(got.Status.Conditions, apiv1.ConditionPrimaryWritable)
	require.NotNil(t, pw)
	assert.Equal(t, metav1.ConditionUnknown, pw.Status)
	assert.Equal(t, reasonOrchestratorUnavailable, pw.Reason)
}

func TestStaleRecoveries(t *testing.T) {
	now := time.Unix(0, 1790100000000000000)
	uidAt := func(ago time.Duration, hash string) string {
		return fmt.Sprintf("%d:%s", now.Add(-ago).UnixNano(), hash)
	}

	finished := orchestrator.Recovery{UID: uidAt(time.Hour, "finished"), IsActive: true, IsSuccessful: true, RecoveryEndTimestamp: "2026-09-22 18:06:27"}
	abandoned := orchestrator.Recovery{UID: uidAt(time.Hour, "abandoned"), IsActive: true}
	fresh := orchestrator.Recovery{UID: uidAt(time.Minute, "fresh"), IsActive: true}
	expired := orchestrator.Recovery{UID: uidAt(8*time.Hour, "expired"), RecoveryEndTimestamp: "2026-09-22 10:06:27"}
	noTime := orchestrator.Recovery{UID: "garbage", IsActive: true}

	tests := map[string]struct {
		recs        []orchestrator.Recovery
		live        []string
		claimsKnown bool
		want        []orchestrator.Recovery
	}{
		"a finished recovery whose acknowledgement was lost": {
			recs: []orchestrator.Recovery{finished},
			want: []orchestrator.Recovery{finished},
		},
		"an abandoned recovery nobody holds a claim for": {
			recs:        []orchestrator.Recovery{abandoned},
			claimsKnown: true,
			want:        []orchestrator.Recovery{abandoned},
		},
		"a recovery whose hook is still in flight": {
			recs:        []orchestrator.Recovery{abandoned},
			live:        []string{abandoned.UID},
			claimsKnown: true,
		},
		"a recovery too young to have claimed its source": {
			recs:        []orchestrator.Recovery{fresh},
			claimsKnown: true,
		},
		"an unfinished recovery while the claims are unknown": {
			recs: []orchestrator.Recovery{abandoned, finished},
			want: []orchestrator.Recovery{finished},
		},
		"a recovery out of its active period blocks nothing": {
			recs:        []orchestrator.Recovery{expired},
			claimsKnown: true,
		},
		"a uid that says nothing about its age": {
			recs:        []orchestrator.Recovery{noTime},
			claimsKnown: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			live := make(map[string]bool)
			for _, uid := range tt.live {
				live[uid] = true
			}

			assert.Equal(t, tt.want, staleRecoveries(tt.recs, live, tt.claimsKnown, now))
		})
	}
}

// A lagging replica is still replicating, so it is reported in its own
// condition instead of holding the whole cluster back from ready.
func TestIsAsyncReadyIgnoresReplicationLag(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "lag")
	require.NoError(t, err)

	orcPod := &corev1.Pod{
		Name:      orchestrator.PodName(cr, 0),
		Namespace: cr.Namespace,
		Labels:    orchestrator.MatchLabels(cr),
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	const cluster = "async-failover-mysql-0:3306"
	lag := func(seconds int64) sql.NullInt64 { return sql.NullInt64{Int64: seconds, Valid: true} }
	primary := orchestrator.InstanceKey{Hostname: "async-failover-mysql-0", Port: 3306}

	tests := map[string]struct {
		instances []orchestrator.Instance
		ready     bool
		msg       string
		lagging   []string
	}{
		"no lag": {
			instances: []orchestrator.Instance{
				{Alias: "async-failover-mysql-0", ClusterName: cluster, IsLastCheckValid: true},
				{Alias: "async-failover-mysql-1", ClusterName: cluster, MasterKey: primary, IsLastCheckValid: true},
			},
			ready:   true,
			lagging: []string{},
		},
		"lag only": {
			instances: []orchestrator.Instance{
				{Alias: "async-failover-mysql-0", ClusterName: cluster, IsLastCheckValid: true},
				{Alias: "async-failover-mysql-2", ClusterName: cluster, MasterKey: primary, IsLastCheckValid: true, Problems: []string{"replication_lag"}, ReplicationLagSeconds: lag(75)},
				{Alias: "async-failover-mysql-1", ClusterName: cluster, MasterKey: primary, IsLastCheckValid: true, Problems: []string{"replication_lag"}, ReplicationLagSeconds: lag(142)},
			},
			ready:   true,
			lagging: []string{"async-failover-mysql-1", "async-failover-mysql-2"},
		},
		"lag with another problem": {
			instances: []orchestrator.Instance{
				{Alias: "async-failover-mysql-0", ClusterName: cluster, IsLastCheckValid: true},
				{Alias: "async-failover-mysql-1", ClusterName: cluster, MasterKey: primary, IsLastCheckValid: true, Problems: []string{"not_replicating", "replication_lag"}},
			},
			msg:     "async-failover-mysql-1: [not_replicating]",
			lagging: []string{"async-failover-mysql-1"},
		},
		"lagging primary": {
			instances: []orchestrator.Instance{
				{Alias: "async-failover-mysql-0", ClusterName: cluster, IsLastCheckValid: true, Problems: []string{"replication_lag"}, ReplicationLagSeconds: lag(320)},
				{Alias: "async-failover-mysql-1", ClusterName: cluster, MasterKey: primary, IsLastCheckValid: true},
			},
			ready:   true,
			lagging: []string{},
		},
		"downtimed lagging replica": {
			instances: []orchestrator.Instance{
				{Alias: "async-failover-mysql-0", ClusterName: cluster, IsLastCheckValid: true},
				{Alias: "async-failover-mysql-1", ClusterName: cluster, MasterKey: primary, IsLastCheckValid: true, IsDowntimed: true, Problems: []string{"replication_lag"}},
			},
			ready:   true,
			lagging: []string{},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			instances, err := json.Marshal(tt.instances)
			require.NoError(t, err)

			r := &PerconaServerMySQLReconciler{
				Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(orcPod).Build(),
				ClientCmd: &fakeClient{scripts: []fakeClientScript{
					allInstancesScriptWith(instances),
					{cmd: orcURL("api/cluster/" + cluster), stdout: instances},
				}},
			}

			ready, msg, lagging, err := r.isAsyncReady(t.Context(), cr)
			require.NoError(t, err)
			assert.Equal(t, tt.ready, ready)
			assert.Equal(t, tt.msg, msg)

			aliases := []string{}
			for _, i := range lagging {
				aliases = append(aliases, i.Alias)
			}
			assert.Equal(t, tt.lagging, aliases)
		})
	}
}

func TestReplicationLagCondition(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "lag")
	require.NoError(t, err)
	cr.Generation = 3

	cond := replicationLagCondition(cr, []*orchestrator.Instance{})
	assert.Equal(t, apiv1.ConditionReplicationLagging, cond.Type)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, reasonNoReplicationLag, cond.Reason)
	assert.EqualValues(t, 3, cond.ObservedGeneration)

	cond = replicationLagCondition(cr, []*orchestrator.Instance{
		{Alias: "async-failover-mysql-1", ReplicationLagSeconds: sql.NullInt64{Int64: 142, Valid: true}},
		{Alias: "async-failover-mysql-2"},
	})
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, reasonReplicationLagDetected, cond.Reason)
	assert.Contains(t, cond.Message, "async-failover-mysql-1 (142s), async-failover-mysql-2")
	assert.Contains(t, cond.Message, "ReasonableReplicationLagSeconds")
}

func TestForcePromoteCandidate(t *testing.T) {
	const uuid = "3e11fa47-71ca-11e1-9e33-c80aa9429562"
	inst := func(host, source, gtids string) *orchestrator.Instance {
		return &orchestrator.Instance{
			Key:             orchestrator.InstanceKey{Hostname: host, Port: 3306},
			Alias:           host,
			MasterKey:       orchestrator.InstanceKey{Hostname: source, Port: 3306},
			ExecutedGtidSet: gtids,
		}
	}

	withProblems := func(i *orchestrator.Instance, problems ...string) *orchestrator.Instance {
		i.Problems = problems
		return i
	}

	tests := map[string]struct {
		instances  []*orchestrator.Instance
		value      string
		want       string
		wantErrMsg string
	}{
		"named instance": {
			instances: []*orchestrator.Instance{inst("mysql-0", "", uuid+":1-10"), inst("mysql-1", "mysql-0", uuid+":1-5")},
			value:     "mysql-1",
			want:      "mysql-1",
		},
		"named instance outside the cluster": {
			instances:  []*orchestrator.Instance{inst("mysql-0", "", uuid+":1-10")},
			value:      "mysql-9",
			wantErrMsg: "mysql-9 is not an instance of this cluster",
		},
		"operator picks the replica holding every GTID whatever its source": {
			instances: []*orchestrator.Instance{
				inst("mysql-1", "mysql-0", uuid+":1-114"),
				inst("mysql-2", "mysql-1", uuid+":1-160"),
			},
			value: forcePromoteAny,
			want:  "mysql-2",
		},
		"a replica with problems holding every GTID is picked": {
			instances: []*orchestrator.Instance{
				withProblems(inst("mysql-1", "mysql-0", uuid+":1-160"), "not_replicating"),
				inst("mysql-2", "mysql-0", uuid+":1-114"),
			},
			value: forcePromoteAny,
			want:  "mysql-1",
		},
		"instances without a source are not candidates": {
			instances: []*orchestrator.Instance{
				inst("mysql-0", "", uuid+":1-500"),
				inst("mysql-1", "mysql-0", uuid+":1-10"),
			},
			value: forcePromoteAny,
			want:  "mysql-1",
		},
		"diverged replicas are not promoted": {
			instances: []*orchestrator.Instance{
				inst("mysql-1", "mysql-0", uuid+":1-5:7-12"),
				inst("mysql-2", "mysql-0", uuid+":1-8"),
			},
			value:      forcePromoteAny,
			wantErrMsg: "no replica holds every transaction",
		},
		"no replica to promote": {
			instances:  []*orchestrator.Instance{inst("mysql-0", "", uuid+":1-10")},
			value:      forcePromoteAny,
			wantErrMsg: "the cluster has no replica to promote",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := forcePromoteCandidate(tt.instances, tt.value)
			if tt.wantErrMsg != "" {
				require.ErrorContains(t, err, tt.wantErrMsg)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Only the leader runs the hook, so only its mark is the hook's clock; a pod
// on a lost node, ContainersReady but not PodReady, is never asked.
func TestFailoverOfReadsFromLeader(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "leader")
	require.NoError(t, err)

	orcPod := func(i int, ready corev1.ConditionStatus) *corev1.Pod {
		return &corev1.Pod{
			Name:      orchestrator.PodName(cr, i),
			Namespace: cr.Namespace,
			Labels:    orchestrator.MatchLabels(cr),
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
					{Type: corev1.PodReady, Status: ready},
				},
			},
		}
	}

	leader, err := json.Marshal(orchestrator.RaftStateLeader)
	require.NoError(t, err)
	follower, err := json.Marshal("Follower")
	require.NoError(t, err)

	first := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	fc := &fakeClient{scripts: []fakeClientScript{
		{cmd: orcURL("api/raft-state"), stdout: follower},
		{cmd: orcURL("api/raft-state"), stdout: leader},
		{
			cmd:    []string{"/opt/percona/orc-handler", "failovers"},
			stdout: []byte("leader-mysql-0 " + first.Format(time.RFC3339Nano) + " 2h0m0s ForceWithPossibleDataLoss leader-mysql-2\n"),
		},
	}}
	cmd := &podRecordingClient{fakeClient: fc}
	r := &PerconaServerMySQLReconciler{
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(orcPod(0, corev1.ConditionFalse), orcPod(1, corev1.ConditionTrue), orcPod(2, corev1.ConditionTrue)).Build(),
		ClientCmd: cmd,
	}

	got, known := r.failoverOf(t.Context(), cr, "leader-mysql-0")
	require.True(t, known)
	assert.True(t, first.Equal(got.FirstSeen))
	assert.Equal(t, 2*time.Hour, got.Timeout)
	assert.Equal(t, apiv1.FailoverPolicyForce, got.Policy)
	assert.Equal(t, "leader-mysql-2", got.Candidate)
	assert.Equal(t, len(fc.scripts), fc.execCount)
	assert.Equal(t, []string{orchestrator.PodName(cr, 1), orchestrator.PodName(cr, 2), orchestrator.PodName(cr, 2)}, cmd.pods)
}

// podRecordingClient records the pods it is asked to exec into
type podRecordingClient struct {
	*fakeClient
	pods []string
}

func (c *podRecordingClient) Exec(ctx context.Context, pod *corev1.Pod, container string, command []string, stdin io.Reader, stdout, stderr io.Writer, tty bool) error {
	c.pods = append(c.pods, pod.Name)
	return c.fakeClient.Exec(ctx, pod, container, command, stdin, stdout, stderr, tty)
}

// deadlineClient records the deadline of every exec and fails it
type deadlineClient struct {
	*fakeClient
	deadlines []time.Time
}

func (c *deadlineClient) Exec(ctx context.Context, _ *corev1.Pod, _ string, _ []string, _ io.Reader, _, _ io.Writer, _ bool) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return errors.New("exec without a deadline")
	}
	c.deadlines = append(c.deadlines, deadline)
	return context.DeadlineExceeded
}

// A stalled orchestrator must not hold the reconcile: every exec of the
// observation runs under its own deadline, not the reconcile's.
func TestObserveFailoverIsBounded(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "bounded")
	require.NoError(t, err)

	orcPod := &corev1.Pod{
		Name:      orchestrator.PodName(cr, 0),
		Namespace: cr.Namespace,
		Labels:    orchestrator.MatchLabels(cr),
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	cmd := &deadlineClient{fakeClient: &fakeClient{}}
	r := &PerconaServerMySQLReconciler{
		Client:    fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(orcPod).Build(),
		ClientCmd: cmd,
	}

	start := time.Now()
	obs := r.observeFailover(t.Context(), cr)

	assert.Nil(t, obs.primary)
	require.Len(t, cmd.deadlines, 1)
	assert.WithinDuration(t, start.Add(observeFailoverTimeout), cmd.deadlines[0], 5*time.Second)
}

func TestIsSwitchover(t *testing.T) {
	tests := map[string]struct {
		primary orchestrator.Instance
		want    bool
	}{
		"downtimed for a switchover": {
			primary: orchestrator.Instance{IsDowntimed: true, DowntimeReason: orchestrator.DowntimeReasonSwitchover},
			want:    true,
		},
		"downtimed for something else": {
			primary: orchestrator.Instance{IsDowntimed: true, DowntimeReason: orchestrator.DowntimeReasonForcePromote},
		},
		"a switchover downtime that has ended": {
			primary: orchestrator.Instance{DowntimeReason: orchestrator.DowntimeReasonSwitchover},
		},
		"not downtimed": {},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, isSwitchover(&tt.primary))
		})
	}
}

func readyOrcPod(cr *apiv1.PerconaServerMySQL, i int) *corev1.Pod {
	return &corev1.Pod{
		Name:      orchestrator.PodName(cr, i),
		Namespace: cr.Namespace,
		Labels:    orchestrator.MatchLabels(cr),
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
}

// A switchover leaves the primary read-only while it runs, which is no failover
// for the hook to be timing.
func TestObserveFailoverSkipsSwitchover(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "switchover")
	require.NoError(t, err)

	primary, err := json.Marshal(orchestrator.Instance{
		Key:            orchestrator.InstanceKey{Hostname: "async-failover-mysql-0", Port: 3306},
		Alias:          "async-failover-mysql-0",
		ReadOnly:       true,
		IsDowntimed:    true,
		DowntimeReason: orchestrator.DowntimeReasonSwitchover,
	})
	require.NoError(t, err)

	fc := &fakeClient{scripts: []fakeClientScript{
		allInstancesScriptWith([]byte("[]")),
		{cmd: orcURL("api/master/" + cr.ClusterHint()), stdout: primary},
	}}
	cmd := &podRecordingClient{fakeClient: fc}
	r := &PerconaServerMySQLReconciler{
		Client:    fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(readyOrcPod(cr, 0)).Build(),
		ClientCmd: cmd,
	}

	obs := r.observeFailover(t.Context(), cr)

	require.NotNil(t, obs.primary)
	assert.Equal(t, "async-failover-mysql-0", obs.primary.Alias)
	assert.Zero(t, obs.failover)
	assert.False(t, obs.seenKnown)
	assert.Len(t, cmd.pods, len(fc.scripts), "the hook's timing must not be read during a switchover")
}

func TestReconcileForcePromoteNamesTheCurrentPrimary(t *testing.T) {
	fc := &fakeClient{scripts: forcePromoteScripts(t, nil)[:1]}
	r, cr, recorder := forcePromoteReconciler(t, fc)
	cr.Annotations[naming.AnnotationForcePromote.String()] = forcePromoteOldPrimary
	require.NoError(t, r.Update(t.Context(), cr))

	require.NoError(t, r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, deadPrimary()))
	assert.Equal(t, 1, fc.execCount, "no downtime and no takeover for the primary itself")

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.NotContains(t, cr.Annotations, naming.AnnotationForcePromote.String())
	assert.Empty(t, recorder.Events)
}

func TestReconcileForcePromoteRefusesForeignInstance(t *testing.T) {
	fc := &fakeClient{scripts: forcePromoteScripts(t, nil)[:1]}
	r, cr, recorder := forcePromoteReconciler(t, fc)
	cr.Annotations[naming.AnnotationForcePromote.String()] = "other-mysql-1"
	require.NoError(t, r.Update(t.Context(), cr))

	require.NoError(t, r.reconcileForcePromote(t.Context(), cr, &corev1.Pod{}, forcePromoteCluster, deadPrimary()))
	assert.Equal(t, 1, fc.execCount)

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.NotContains(t, cr.Annotations, naming.AnnotationForcePromote.String())
	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, "other-mysql-1 is not an instance of this cluster")
}

// A single-pod cluster has no failover to watch, but a promotion asked for by
// hand is still answered.
func TestReconcileAsyncFailoverServesForcePromoteOnSinglePod(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "single")
	require.NoError(t, err)
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
	cr.Spec.MySQL.Size = 1
	cr.Spec.Orchestrator.Enabled = true
	cr.Spec.Orchestrator.Size = 1
	cr.Annotations = map[string]string{naming.AnnotationForcePromote.String(): forcePromoteAny}

	failed, err := json.Marshal(map[string]string{"Code": "ERROR", "Message": "unable to determine cluster name"})
	require.NoError(t, err)

	fc := &fakeClient{scripts: []fakeClientScript{allInstancesScriptWith(failed)}}
	recorder := record.NewFakeRecorder(10)
	r := &PerconaServerMySQLReconciler{
		Client:    fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr, readyOrcPod(cr, 0)).Build(),
		ClientCmd: fc,
		Recorder:  recorder,
	}

	require.NoError(t, r.reconcileAsyncFailover(t.Context(), cr))

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	assert.NotContains(t, cr.Annotations, naming.AnnotationForcePromote.String())
	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, "Could not force a promotion")
}

func TestLiveRecoveryClaims(t *testing.T) {
	cr, err := readDefaultCR("async-failover", "claims")
	require.NoError(t, err)

	active := []orchestrator.Recovery{{UID: "1765000000000000000:mysql-0", IsActive: true}}
	claims := func(out string) fakeClientScript {
		return fakeClientScript{cmd: []string{"/opt/percona/orc-handler", "claims"}, stdout: []byte(out)}
	}
	pending := readyOrcPod(cr, 1)
	pending.Status.Phase = corev1.PodPending

	tests := map[string]struct {
		recs      []orchestrator.Recovery
		pods      []client.Object
		scripts   []fakeClientScript
		want      map[string]bool
		wantKnown bool
		wantPods  []string
	}{
		"claims from every running orchestrator": {
			recs:      active,
			pods:      []client.Object{readyOrcPod(cr, 0), readyOrcPod(cr, 2)},
			scripts:   []fakeClientScript{claims("uid-a\n"), claims("uid-b\nuid-c\n")},
			want:      map[string]bool{"uid-a": true, "uid-b": true, "uid-c": true},
			wantKnown: true,
			wantPods:  []string{orchestrator.PodName(cr, 0), orchestrator.PodName(cr, 2)},
		},
		"a pod that is not running holds no claim": {
			recs:      active,
			pods:      []client.Object{readyOrcPod(cr, 0), pending},
			scripts:   []fakeClientScript{claims("uid-a\n")},
			want:      map[string]bool{"uid-a": true},
			wantKnown: true,
			wantPods:  []string{orchestrator.PodName(cr, 0)},
		},
		"a claim that cannot be read leaves the claims unknown": {
			recs: active,
			pods: []client.Object{readyOrcPod(cr, 0), readyOrcPod(cr, 2)},
			scripts: []fakeClientScript{
				{cmd: []string{"/opt/percona/orc-handler", "claims"}, err: errors.New("container not found")},
				claims("uid-b\n"),
			},
			want:     map[string]bool{},
			wantPods: []string{orchestrator.PodName(cr, 0)},
		},
		"nothing active needs no claims": {
			recs:     []orchestrator.Recovery{{UID: "1765000000000000000:mysql-0"}},
			pods:     []client.Object{readyOrcPod(cr, 0)},
			want:     map[string]bool{},
			wantPods: nil,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cmd := &podRecordingClient{fakeClient: &fakeClient{scripts: tt.scripts}}
			r := &PerconaServerMySQLReconciler{
				Client:    fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(tt.pods...).Build(),
				ClientCmd: cmd,
			}

			live, known := r.liveRecoveryClaims(t.Context(), cr, tt.recs)

			assert.Equal(t, tt.wantKnown, known)
			assert.Equal(t, tt.want, live)
			assert.Equal(t, tt.wantPods, cmd.pods)
		})
	}
}
