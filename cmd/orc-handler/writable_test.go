package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

func TestSourceHoldsReplicas(t *testing.T) {
	const (
		host0 = "cluster1-mysql-0.cluster1-mysql.ps"
		host1 = "cluster1-mysql-1.cluster1-mysql.ps"
		host2 = "cluster1-mysql-2.cluster1-mysql.ps"
		old   = "fcc71086-fadd-11f1-98b4-a8a159366a35"
		fresh = "11805791-fade-11f1-bd7e-a8a159366a35"
		uuid1 = "22905791-fade-11f1-bd7e-a8a159366a35"
		uuid2 = "33a05791-fade-11f1-bd7e-a8a159366a35"
	)

	uuids := map[string]string{host0: old, host1: uuid1, host2: uuid2}
	instance := func(host, master, executed string) *orchestrator.Instance {
		return &orchestrator.Instance{
			Key:             orchestrator.InstanceKey{Hostname: host, Port: 3306},
			MasterKey:       orchestrator.InstanceKey{Hostname: master, Port: 3306},
			ExecutedGtidSet: executed,
			ServerUUID:      uuids[host],
		}
	}
	unread := func(host, master string) *orchestrator.Instance {
		i := instance(host, master, "")
		i.ServerUUID = ""
		return i
	}

	tests := map[string]struct {
		instances []*orchestrator.Instance
		err       string
	}{
		"a restarted primary holding everything": {
			instances: []*orchestrator.Instance{
				instance(host0, "", old+":1-293"),
				instance(host1, host0, old+":1-289"),
				instance(host2, host0, old+":1-293"),
			},
		},
		"a re-provisioned primary its replicas reattached to": {
			instances: []*orchestrator.Instance{
				instance(host0, "", fresh+":1-2"),
				instance(host1, host0, old+":1-289,\n"+fresh+":1-2"),
				instance(host2, host0, fresh+":1-2"),
			},
			err: host1 + " holds " + old + ":1-289 that " + host0 + " lacks",
		},
		"a replica with an errant transaction of its own": {
			instances: []*orchestrator.Instance{
				instance(host0, "", old+":1-293"),
				instance(host1, host0, old+":1-293,\n"+uuid1+":1"),
			},
		},
		"a former primary's transactions its peer replicated": {
			instances: []*orchestrator.Instance{
				instance(host0, "", old+":1-2"),
				instance(host1, host0, old+":1-2,\n"+uuid1+":1-100"),
				instance(host2, host0, old+":1-2,\n"+uuid1+":1-100"),
			},
			err: host2 + " holds " + uuid1 + ":1-100 that " + host0 + " lacks",
		},
		"an empty primary behind a former primary": {
			instances: []*orchestrator.Instance{
				instance(host0, "", ""),
				instance(host1, host0, uuid1+":1-100"),
			},
			err: host1 + " holds " + uuid1 + ":1-100 that " + host0 + " lacks",
		},
		"a fresh cluster": {
			instances: []*orchestrator.Instance{
				instance(host0, "", ""),
				instance(host1, host0, ""),
			},
		},
		"a replica whose GTID set was not read": {
			instances: []*orchestrator.Instance{
				instance(host0, "", fresh+":1-2"),
				unread(host1, host0),
			},
			err: "orchestrator could not read the GTID set of " + host1,
		},
		"a source whose GTID set was not read": {
			instances: []*orchestrator.Instance{
				unread(host0, ""),
				instance(host1, host0, old+":1-289"),
			},
			err: "orchestrator could not read the GTID set of " + host0,
		},
		"a source orchestrator does not know": {
			instances: []*orchestrator.Instance{instance(host1, host0, old+":1-289")},
			err:       "orchestrator does not know " + host0,
		},
		"a GTID set that does not parse": {
			instances: []*orchestrator.Instance{
				instance(host0, "", old+":1-293"),
				instance(host1, host0, "garbage"),
			},
			err: "parse the GTID set of " + host1 + ": parse entry: malformed GTID set entry \"garbage\"",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := sourceHoldsReplicas(tt.instances, host0)

			if tt.err == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.err)
		})
	}
}

// A replica that restarts while its primary's failover is pending can come up
// as a primary of its own, holding everything the live pods hold but not what
// was stranded. Only the hook may promote while that failover runs.
func TestPendingFailover(t *testing.T) {
	const other = "cluster1-mysql-0.cluster1-mysql.ps-7382"

	t.Run("no failover is pending", func(t *testing.T) {
		got, _, err := testGate(t).pendingFailover(source)

		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("the failover of another source is pending", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, other)

		got, mark, err := g.pendingFailover(source)

		require.NoError(t, err)
		assert.Equal(t, other, got)
		assert.Equal(t, testTimeout, mark.timeout)
	})

	// a primary that restarted comes back read-only while its own failover is
	// timed, and must be made writable again
	t.Run("the source's own failover does not count", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)

		got, _, err := g.pendingFailover(source)

		require.NoError(t, err)
		assert.Empty(t, got)
	})

	// nothing else renews the mark once orchestrator stops retrying the failover
	t.Run("a refusal keeps the failover pending", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, other)
		backdateSeen(t, g, other, 2*seenIdle)
		require.NoError(t, backdate(t, g, seenDir, other, seenIdle-time.Minute))
		before, ok, err := g.firstSeen(other)
		require.NoError(t, err)
		require.True(t, ok)

		err = refusePending(t.Context(), g, source, other, before)

		require.EqualError(t, err, "refuse to make "+source+" writable: the failover of "+other+" is pending")
		age, ok, err := g.markAge(seenDir, other)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Less(t, age, time.Minute)
		after, _, err := g.firstSeen(other)
		require.NoError(t, err)
		assert.True(t, before.first.Equal(after.first), "a refusal must not restart the timeout")
	})

	t.Run("a refusal does not bring back a failover that ended", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, other)
		mark, _, err := g.firstSeen(other)
		require.NoError(t, err)
		require.NoError(t, g.clearSeen(other))

		require.Error(t, refusePending(t.Context(), g, source, other, mark))

		_, ok, err := g.firstSeen(other)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("a failover gone idle does not count", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, other)
		require.NoError(t, backdate(t, g, seenDir, other, 2*seenIdle))

		got, _, err := g.pendingFailover(source)

		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

// Orchestrator stops reporting the dead primary once it comes back replicating
// from the restarted replica, so no attempt is left to report the timeout.
func TestPendingRefusal(t *testing.T) {
	const pending = "cluster1-mysql-0.cluster1-mysql.ps-7382"
	first := time.Date(2026, 12, 22, 9, 23, 4, 0, time.UTC)
	mark := seen{first: first, timeout: 10 * time.Minute, policy: testPolicy}

	refusing := "Refusing to make " + source + " writable while the failover of " + pending +
		" is pending: it may lack the transactions stranded there."
	timedOut := "Could not recover the transactions stranded on " + pending + " within 10m0s. " + source +
		" restarted as a primary meanwhile and may lack them, so it stays read-only and the cluster" +
		" has no writable primary."

	tests := map[string]struct {
		after       time.Duration
		wantAbout   string
		wantMessage string
	}{
		"before the timeout": {after: 10*time.Minute - time.Second, wantAbout: source, wantMessage: refusing},
		"at the timeout":     {after: 10 * time.Minute, wantAbout: pending, wantMessage: timedOut},
		"long after it":      {after: 50 * time.Minute, wantAbout: pending, wantMessage: timedOut},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			about, message := pendingRefusal(source, pending, mark, first.Add(tt.after))

			assert.Equal(t, tt.wantAbout, about)
			assert.Equal(t, tt.wantMessage, message)
		})
	}
}
