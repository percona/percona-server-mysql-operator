package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	failoverlock "github.com/percona/percona-server-mysql-operator/cmd/internal/failover"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

func TestPodName(t *testing.T) {
	cr := &apiv1.PerconaServerMySQL{
		Name: "cluster1", Namespace: "ps",
	}

	tests := map[string]struct {
		host string
		want string
	}{
		"the hostname orchestrator reports": {
			host: "cluster1-mysql-0.cluster1-mysql.ps",
			want: "cluster1-mysql-0",
		},
		"without the namespace": {
			host: "cluster1-mysql-0.cluster1-mysql",
			want: "cluster1-mysql-0",
		},
		"a bare pod name": {
			host: "cluster1-mysql-0",
			want: "cluster1-mysql-0",
		},
		"a host of another cluster is left alone": {
			host: "cluster2-mysql-0.cluster2-mysql.ps2",
			want: "cluster2-mysql-0.cluster2-mysql.ps2",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, podName(cr, tt.host))
		})
	}
}

func TestRunFailoverSkipsNonFailoverRecoveries(t *testing.T) {
	tests := []string{
		"NoWriteableMasterStructureWarning",
		"MasterSingleReplicaNotReplicating",
		"UnreachableMaster",
		"",
	}

	for _, failureType := range tests {
		t.Run(failureType, func(t *testing.T) {
			err := runFailover(t.Context(), []string{
				"-source", "cluster1-mysql-0.cluster1-mysql.ps",
				"-failure-type", failureType,
			})

			require.NoError(t, err)
		})
	}
}

// A planned takeover synthesizes a DeadMaster recovery on a primary that is
// alive, frozen and already caught up with, so there is nothing to splice.
func TestRunFailoverSkipsPlannedTakeovers(t *testing.T) {
	tests := []string{
		"graceful-master-takeover",
		"force-master-takeover",
	}

	for _, command := range tests {
		t.Run(command, func(t *testing.T) {
			err := runFailover(t.Context(), []string{
				"-source", "cluster1-mysql-0.cluster1-mysql.ps",
				"-failure-type", "DeadMaster",
				"-command", command,
			})

			require.NoError(t, err)
		})
	}
}

func TestRunFailoverRejectsBadInput(t *testing.T) {
	tests := map[string]struct {
		args []string
		want string
	}{
		"no source": {
			args: []string{"-failure-type", "DeadMaster"},
			want: "source flag should not be empty",
		},
		"a non-positive timeout": {
			args: []string{"-source", source, "-failure-type", "DeadMaster", "-timeout", "0s"},
			want: "timeout must be positive",
		},
		"an unknown policy": {
			args: []string{"-source", source, "-failure-type", "DeadMaster", "-on-timeout", "Force"},
			want: "on-timeout must be Abort or ForceWithPossibleDataLoss",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := runFailover(context.Background(), tt.args)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestBudget(t *testing.T) {
	const timeout = time.Hour

	t.Run("the first attempt gets the whole timeout", func(t *testing.T) {
		g := testGate(t)

		_, remaining, err := budget(g, source, timeout, testPolicy)

		require.NoError(t, err)
		assert.InDelta(t, timeout, remaining, float64(time.Minute))
	})

	t.Run("later attempts get what is left", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		backdateSeen(t, g, source, 40*time.Minute)

		_, remaining, err := budget(g, source, timeout, testPolicy)

		require.NoError(t, err)
		assert.InDelta(t, 20*time.Minute, remaining, float64(time.Minute))
	})

	t.Run("a spent budget goes negative", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		backdateSeen(t, g, source, 2*timeout)

		_, remaining, err := budget(g, source, timeout, testPolicy)

		require.NoError(t, err)
		assert.Negative(t, remaining)
	})

	// Orchestrator retries a recovery every RecoveryPeriodBlockSeconds, and the
	// attempts that leave a cluster stuck are the ones that fail in under a
	// second. A per-attempt timeout would never fire for them.
	t.Run("fast failures still spend the budget", func(t *testing.T) {
		g := testGate(t)

		for range 5 {
			_, remaining, err := budget(g, source, timeout, testPolicy)
			require.NoError(t, err)
			require.Positive(t, remaining)
		}

		backdateSeen(t, g, source, 2*timeout)

		_, remaining, err := budget(g, source, timeout, testPolicy)
		require.NoError(t, err)
		assert.Negative(t, remaining)
	})

	t.Run("a timeout longer than the idle bound still runs out", func(t *testing.T) {
		const timeout = 3 * seenIdle
		g := testGate(t)
		markSeen(t, g, source)
		backdateSeen(t, g, source, timeout+time.Hour)

		_, remaining, err := budget(g, source, timeout, testPolicy)

		require.NoError(t, err)
		assert.Negative(t, remaining)
	})

	t.Run("an attempt longer than the idle bound still spends the budget", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		// The attempt started 2*seenIdle ago and is only now on its way out.
		backdateSeen(t, g, source, 2*seenIdle)
		require.NoError(t, backdate(t, g, seenDir, source, 2*seenIdle))

		require.NoError(t, g.refreshSeen(source))

		_, remaining, err := budget(g, source, timeout, testPolicy)
		require.NoError(t, err)
		assert.Negative(t, remaining)
	})

	t.Run("an idle mark is replaced, not just ignored", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		require.NoError(t, backdate(t, g, seenDir, source, seenIdle+time.Minute))

		_, remaining, err := budget(g, source, timeout, testPolicy)
		require.NoError(t, err)
		assert.InDelta(t, timeout, remaining, float64(time.Minute))

		// The clock has to start on this attempt, not the next one.
		at, ok, err := g.firstSeen(source)
		require.NoError(t, err)
		require.True(t, ok)
		assert.WithinDuration(t, time.Now(), at.first, time.Minute)
	})

	// the flags only change with orchestrator's config, which may be reloaded
	// while a failover is timed; the operator reports it by the pinned values
	t.Run("later attempts keep the first attempt's timeout and policy", func(t *testing.T) {
		g := testGate(t)
		_, _, err := budget(g, source, timeout, apiv1.FailoverPolicyAbort)
		require.NoError(t, err)

		mark, remaining, err := budget(g, source, time.Minute, apiv1.FailoverPolicyForce)

		require.NoError(t, err)
		assert.Equal(t, timeout, mark.timeout)
		assert.Equal(t, apiv1.FailoverPolicyAbort, mark.policy)
		assert.InDelta(t, timeout, remaining, float64(time.Minute))
	})

	t.Run("sources are timed apart", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		backdateSeen(t, g, source, 2*timeout)

		_, remaining, err := budget(g, "other-host", timeout, testPolicy)

		require.NoError(t, err)
		assert.Positive(t, remaining)
	})
}

func TestPinnedTimeout(t *testing.T) {
	t.Run("nothing timed", func(t *testing.T) {
		assert.Zero(t, pinnedTimeout(testGate(t), source))
	})

	t.Run("the timeout of the first attempt", func(t *testing.T) {
		g := testGate(t)
		_, _, err := budget(g, source, 2*time.Hour, apiv1.FailoverPolicyAbort)
		require.NoError(t, err)

		assert.Equal(t, 2*time.Hour, pinnedTimeout(g, source))
	})

	t.Run("an idle mark pins nothing", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		require.NoError(t, backdate(t, g, seenDir, source, seenIdle+time.Minute))

		assert.Zero(t, pinnedTimeout(g, source))
	})
}

// timedOut needs a cluster to talk to for anything beyond the abort path, and
// there is none in a unit test. What can be pinned down here is that aborting
// stays the outcome that needs no cluster at all, and that it reports why.
func TestTimedOutAborts(t *testing.T) {
	g := testGate(t)

	err := timedOut(context.Background(), g, source, "", time.Hour, apiv1.FailoverPolicyAbort)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not recover the transactions stranded on "+source)
	assert.Contains(t, err.Error(), "within 1h0m0s")
}

// The attempt that hands the whole budget to the worker still has to probe
// the source and acknowledge the recovery once the worker is done.
func TestHookTimeoutOutlastsTheBudget(t *testing.T) {
	timeout := time.Hour

	assert.GreaterOrEqual(t, hookTimeout(timeout), timeout+orchestrator.SourcePodWait+orchestrator.ProbeTimeout+ackWait)
	// an attempt cut at the hook's overrun still has time to acknowledge
	assert.GreaterOrEqual(t, hookTimeout(timeout), timeout+orchestrator.HookOverrun+ackWait)
}

func TestIsSourceRecovered(t *testing.T) {
	tests := map[string]struct {
		err  error
		want bool
	}{
		"no error":                     {err: nil},
		"an ordinary failure":          {err: errors.New("exec failed, stdout: , stderr: ERROR: connection refused")},
		"a failure naming the outcome": {err: errors.New("exec failed, stdout: " + failoverlock.ResultSourceRecovered + "\n, stderr: "), want: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, isSourceRecovered(tt.err))
		})
	}
}

func TestUnprotected(t *testing.T) {
	newCluster := func(t *testing.T, backup *apiv1.BackupSpec) *cluster {
		t.Helper()

		scheme := runtime.NewScheme()
		require.NoError(t, clientgoscheme.AddToScheme(scheme))
		require.NoError(t, apiv1.AddToScheme(scheme))

		cr := &apiv1.PerconaServerMySQL{
			Name: "cluster1", Namespace: "ps",
			Spec: apiv1.PerconaServerMySQLSpec{Backup: backup},
		}

		return &cluster{cr: cr, client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	}

	events := func(t *testing.T, c *cluster) []corev1.Event {
		t.Helper()

		list := new(corev1.EventList)
		require.NoError(t, c.client.List(t.Context(), list))
		return list.Items
	}

	tests := map[string]struct {
		backup *apiv1.BackupSpec
		want   bool
	}{
		"backups enabled":       {backup: &apiv1.BackupSpec{Enabled: true}},
		"backups disabled":      {backup: &apiv1.BackupSpec{Enabled: false}, want: true},
		"no backup section set": {backup: nil, want: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, tt.backup)

			assert.Equal(t, tt.want, c.unprotected(t.Context(), testGate(t), source))

			got := events(t, c)
			if !tt.want {
				assert.Empty(t, got)
				return
			}

			require.Len(t, got, 1)
			assert.Equal(t, corev1.EventTypeWarning, got[0].Type)
			assert.Equal(t, naming.EventFailoverUnprotected, got[0].Reason)
			assert.Contains(t, got[0].Message, source)
		})
	}

	t.Run("the warning is recorded once per source", func(t *testing.T) {
		c := newCluster(t, nil)
		g := testGate(t)

		assert.True(t, c.unprotected(t.Context(), g, source))
		assert.True(t, c.unprotected(t.Context(), g, source))

		assert.Len(t, events(t, c), 1)
	})
}

func TestRetry(t *testing.T) {
	t.Run("stops at the first success", func(t *testing.T) {
		calls := 0
		require.NoError(t, retry(t.Context(), time.Minute, func() error {
			calls++
			return nil
		}))
		assert.Equal(t, 1, calls)
	})

	t.Run("returns the last error once the wait is over", func(t *testing.T) {
		calls := 0
		err := retry(t.Context(), 0, func() error {
			calls++
			return errors.New("connection refused")
		})
		require.EqualError(t, err, "connection refused")
		assert.Equal(t, 1, calls)
	})

	t.Run("gives up when the context is done", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := retry(ctx, time.Minute, func() error { return errors.New("connection refused") })
		require.EqualError(t, err, "connection refused")
	})
}

// The worker gets only what the steps before it left of the budget, and never
// the zero it would take as no limit.
func TestWorkerTimeout(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	timeout, err := workerTimeout(now.Add(90*time.Second), now)
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, timeout)

	_, err = workerTimeout(now, now)
	assert.EqualError(t, err, "the budget ran out 0s ago, before the worker started")

	_, err = workerTimeout(now.Add(-time.Second), now)
	assert.EqualError(t, err, "the budget ran out 1s ago, before the worker started")
}
