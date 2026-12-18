package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	restclient "k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	failoverlock "github.com/percona/percona-server-mysql-operator/cmd/internal/failover"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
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

// A co-master ring is never built by the operator, but a re-provisioned
// primary can bootstrap into one. Its recovery promotes the other co-master,
// so it goes through the gate like a dead primary.
func TestRunFailoverGatesDeadCoMaster(t *testing.T) {
	tests := []string{
		"DeadCoMaster",
		"DeadCoMasterAndSomeReplicas",
	}

	for _, failureType := range tests {
		t.Run(failureType, func(t *testing.T) {
			err := runFailover(t.Context(), []string{"-failure-type", failureType})

			require.EqualError(t, err, "source flag should not be empty")
		})
	}
}

// Orchestrator makes a read-only primary writable once a replica replicates
// from it, which a primary that came back with an empty datadir also gets.
func TestRunFailoverChecksNonWriteableMaster(t *testing.T) {
	err := runFailover(t.Context(), []string{"-failure-type", "NoWriteableMasterStructureWarning"})

	require.EqualError(t, err, "source flag should not be empty")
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

		_, remaining, err := budget(g, source, timeout, testPolicy, "")

		require.NoError(t, err)
		assert.InDelta(t, timeout, remaining, float64(time.Minute))
	})

	t.Run("later attempts get what is left", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		backdateSeen(t, g, source, 40*time.Minute)

		_, remaining, err := budget(g, source, timeout, testPolicy, "")

		require.NoError(t, err)
		assert.InDelta(t, 20*time.Minute, remaining, float64(time.Minute))
	})

	t.Run("a spent budget goes negative", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		backdateSeen(t, g, source, 2*timeout)

		_, remaining, err := budget(g, source, timeout, testPolicy, "")

		require.NoError(t, err)
		assert.Negative(t, remaining)
	})

	// Orchestrator retries a recovery every RecoveryPeriodBlockSeconds, and the
	// attempts that leave a cluster stuck are the ones that fail in under a
	// second. A per-attempt timeout would never fire for them.
	t.Run("fast failures still spend the budget", func(t *testing.T) {
		g := testGate(t)

		for range 5 {
			_, remaining, err := budget(g, source, timeout, testPolicy, "")
			require.NoError(t, err)
			require.Positive(t, remaining)
		}

		backdateSeen(t, g, source, 2*timeout)

		_, remaining, err := budget(g, source, timeout, testPolicy, "")
		require.NoError(t, err)
		assert.Negative(t, remaining)
	})

	t.Run("a timeout longer than the idle bound still runs out", func(t *testing.T) {
		const timeout = 3 * seenIdle
		g := testGate(t)
		markSeen(t, g, source)
		backdateSeen(t, g, source, timeout+time.Hour)

		_, remaining, err := budget(g, source, timeout, testPolicy, "")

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

		_, remaining, err := budget(g, source, timeout, testPolicy, "")
		require.NoError(t, err)
		assert.Negative(t, remaining)
	})

	t.Run("an idle mark is replaced, not just ignored", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		require.NoError(t, backdate(t, g, seenDir, source, seenIdle+time.Minute))

		_, remaining, err := budget(g, source, timeout, testPolicy, "")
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
		_, _, err := budget(g, source, timeout, apiv1.FailoverPolicyAbort, "")
		require.NoError(t, err)

		mark, remaining, err := budget(g, source, time.Minute, apiv1.FailoverPolicyForce, "")

		require.NoError(t, err)
		assert.Equal(t, timeout, mark.timeout)
		assert.Equal(t, apiv1.FailoverPolicyAbort, mark.policy)
		assert.InDelta(t, timeout, remaining, float64(time.Minute))
	})

	t.Run("sources are timed apart", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		backdateSeen(t, g, source, 2*timeout)

		_, remaining, err := budget(g, "other-host", timeout, testPolicy, "")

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
		_, _, err := budget(g, source, 2*time.Hour, apiv1.FailoverPolicyAbort, "")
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

// workerExec runs the worker the way a mysql pod would, recording each command.
// An old worker exits on a flag it does not know before it touches anything.
type workerExec struct {
	old   bool
	err   error
	calls [][]string
}

func (w *workerExec) Exec(_ context.Context, _ *corev1.Pod, _ string, command []string, _ io.Reader, _, stderr io.Writer, _ bool) error {
	w.calls = append(w.calls, command)

	if w.old && slices.Contains(command, "-source-uuid") {
		fmt.Fprintln(stderr, "flag provided but not defined: -source-uuid")
		fmt.Fprintln(stderr, "Usage of /opt/percona/failover:")
		return errors.New("command terminated with exit code 2")
	}

	return w.err
}

func (w *workerExec) REST() restclient.Interface { return nil }
func (w *workerExec) Config() *restclient.Config { return nil }

func TestFetchStranded(t *testing.T) {
	const (
		candidate = "cluster1-mysql-2.cluster1-mysql.ps-7382"
		uuid      = "fcc71086-fadd-11f1-98b4-a8a159366a35"
	)
	withUUID := []string{failoverBinary, "-source", source, "-timeout", "1m0s", "-source-uuid", uuid}
	without := []string{failoverBinary, "-source", source, "-timeout", "1m0s"}

	newCluster := func(t *testing.T, exec *workerExec) *cluster {
		t.Helper()

		scheme := runtime.NewScheme()
		require.NoError(t, clientgoscheme.AddToScheme(scheme))
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cluster1-mysql-2", Namespace: "ps-7382"}}

		return &cluster{
			cr:     &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: "ps-7382"},
			client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build(),
			cliCmd: exec,
		}
	}

	tests := map[string]struct {
		exec  *workerExec
		calls [][]string
		err   string
	}{
		"a worker that checks the source": {
			exec:  &workerExec{},
			calls: [][]string{withUUID},
		},
		"a worker from before the check runs again without it": {
			exec:  &workerExec{old: true},
			calls: [][]string{withUUID, without},
		},
		"any other failure is not retried": {
			exec:  &workerExec{err: errors.New("command terminated with exit code 1")},
			calls: [][]string{withUUID},
			err: "run [" + strings.Join(withUUID, " ") + "] in pod cluster1-mysql-2, stdout: , stderr: : " +
				"command terminated with exit code 1",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := fetchStranded(t.Context(), newCluster(t, tt.exec), source, candidate, time.Minute, uuid, true)

			if tt.err != "" {
				require.EqualError(t, err, tt.err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.calls, tt.exec.calls)
		})
	}
}

func TestWorkerArgs(t *testing.T) {
	const uuid = "fcc71086-fadd-11f1-98b4-a8a159366a35"

	tests := map[string]struct {
		sourceUUID string
		check      bool
		want       []string
	}{
		"the pinned server_uuid is checked": {
			sourceUUID: uuid,
			check:      true,
			want:       []string{"-timeout", "1m0s", "-source-uuid", uuid},
		},
		"a worker that may predate the check is not asked to": {
			sourceUUID: uuid,
			want:       []string{"-timeout", "1m0s"},
		},
		"no server_uuid was pinned": {
			check: true,
			want:  []string{"-timeout", "1m0s"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, workerArgs(time.Minute, tt.sourceUUID, tt.check))
		})
	}
}

const (
	deadSource   = "cluster1-mysql-0.cluster1-mysql.ps"
	bestReplica  = "cluster1-mysql-1.cluster1-mysql.ps"
	otherReplica = "cluster1-mysql-2.cluster1-mysql.ps"

	clusterEndpoint  = "api/cluster/" + deadSource + ":3306"
	instanceEndpoint = "api/instance/" + deadSource + "/3306"

	applyCall = "worker cluster1-mysql-1 -source " + deadSource + " -timeout"
	probeCall = "worker cluster1-mysql-1 -source " + deadSource + " -probe -timeout 1m0s"
)

var errSourceBack = fmt.Errorf("command terminated with exit code 1, stdout: %s", failoverlock.ResultSourceRecovered)

func topology() []*orchestrator.Instance {
	return []*orchestrator.Instance{
		replica(deadSource, "", 0),
		replica(otherReplica, deadSource, 100),
		replica(bestReplica, deadSource, 200),
	}
}

func newOrcPod() *corev1.Pod {
	return &corev1.Pod{
		Name: "cluster1-orc-0", Namespace: "ps",
		Labels: map[string]string{
			naming.LabelInstance:  "cluster1",
			naming.LabelComponent: naming.ComponentOrchestrator,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			},
		},
	}
}

func mysqlPod(name, ip string) *corev1.Pod {
	return &corev1.Pod{
		Name: name, Namespace: "ps",
		Status: corev1.PodStatus{
			PodIP:             ip,
			ContainerStatuses: []corev1.ContainerStatus{{Name: mysql.AppName, Started: new(true)}},
		},
	}
}

func clusterPods() []*corev1.Pod {
	return []*corev1.Pod{
		newOrcPod(),
		mysqlPod("cluster1-mysql-0", "10.0.0.10"),
		mysqlPod("cluster1-mysql-1", "10.0.0.11"),
		mysqlPod("cluster1-mysql-2", "10.0.0.12"),
	}
}

func testOrcAPI() *orcAPI {
	return &orcAPI{bodies: map[string]any{
		clusterEndpoint:  topology(),
		instanceEndpoint: replica(deadSource, "", 0),
	}}
}

func testCluster(t *testing.T, api *orcAPI, pods []*corev1.Pod) *cluster {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	cr := &apiv1.PerconaServerMySQL{
		Name: "cluster1", Namespace: "ps",
		Spec: apiv1.PerconaServerMySQLSpec{Backup: &apiv1.BackupSpec{Enabled: true}},
	}

	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, pod := range pods {
		builder = builder.WithObjects(pod)
	}

	return &cluster{cr: cr, client: builder.Build(), cliCmd: api}
}

func eventReasons(t *testing.T, c *cluster) []string {
	t.Helper()

	list := new(corev1.EventList)
	require.NoError(t, c.client.List(t.Context(), list))

	reasons := make([]string, 0, len(list.Items))
	for _, e := range list.Items {
		reasons = append(reasons, e.Reason)
	}
	return reasons
}

func workerFails(flag string, err error) func(string, []string) error {
	return func(_ string, args []string) error {
		if slices.Contains(args, flag) {
			return err
		}
		return nil
	}
}

func workerBudget(t *testing.T, call string) time.Duration {
	t.Helper()

	fields := strings.Fields(call)
	i := slices.Index(fields, "-timeout")
	require.Positive(t, i, "no -timeout in %q", call)
	d, err := time.ParseDuration(fields[i+1])
	require.NoError(t, err)
	return d
}

func withoutBudget(t *testing.T, calls []string) []string {
	t.Helper()

	out := make([]string, 0, len(calls))
	for _, call := range calls {
		if strings.HasPrefix(call, applyCall+" ") {
			workerBudget(t, call)
			call = applyCall
		}
		out = append(out, call)
	}
	return out
}

func TestClusterFailover(t *testing.T) {
	tests := map[string]struct {
		instances   []*orchestrator.Instance
		noneStarted bool
		worker      func(pod string, args []string) error
		failed      []string
		wantErr     error
		wantErrMsg  string
		wantCalls   []string
		wantEvents  []string
	}{
		"applies, probes, bans the others, then prefers the candidate": {
			wantCalls: []string{
				clusterEndpoint,
				applyCall,
				probeCall,
				"api/register-candidate/" + otherReplica + "/3306/must_not",
				"api/register-candidate/" + bestReplica + "/3306/prefer",
			},
			wantEvents: []string{naming.EventFailoverWaiting},
		},
		"the worker fails": {
			worker:     workerFails("-timeout", errors.New("fetch logs from source: connection refused")),
			wantErrMsg: "connection refused",
			wantCalls:  []string{clusterEndpoint, applyCall},
			wantEvents: []string{naming.EventFailoverWaiting},
		},
		"the source came back while the worker ran": {
			worker:     workerFails("-probe", errSourceBack),
			wantErrMsg: failoverlock.ResultSourceRecovered,
			wantCalls:  []string{clusterEndpoint, applyCall, probeCall},
			wantEvents: []string{naming.EventFailoverWaiting},
		},
		"a replica that cannot be banned blocks the promotion": {
			failed:     []string{"api/register-candidate/" + otherReplica + "/3306/must_not"},
			wantErrMsg: "register " + otherReplica + " as must_not",
			wantCalls: []string{
				clusterEndpoint,
				applyCall,
				probeCall,
				"api/register-candidate/" + otherReplica + "/3306/must_not",
			},
			wantEvents: []string{naming.EventFailoverWaiting},
		},
		"the source has no replicas": {
			instances: []*orchestrator.Instance{replica(deadSource, "", 0)},
			wantCalls: []string{clusterEndpoint},
		},
		"no replica has started": {
			noneStarted: true,
			wantErr:     errNoStartedReplica,
			wantCalls:   []string{clusterEndpoint},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			api := testOrcAPI()
			api.worker = tt.worker
			if tt.instances != nil {
				api.bodies[clusterEndpoint] = tt.instances
			}
			if len(tt.failed) > 0 {
				api.failed = make(map[string]bool, len(tt.failed))
				for _, endpoint := range tt.failed {
					api.failed[endpoint] = true
				}
			}

			pods := clusterPods()
			if tt.noneStarted {
				for _, pod := range pods[2:] {
					pod.Status.ContainerStatuses[0].Started = new(false)
				}
			}
			c := testCluster(t, api, pods)

			err := c.failover(t.Context(), testGate(t), deadSource, "", "", true, time.Now().Add(time.Hour), apiv1.FailoverPolicyAbort)

			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
			case tt.wantErrMsg != "":
				require.ErrorContains(t, err, tt.wantErrMsg)
			default:
				require.NoError(t, err)
			}

			assert.Equal(t, tt.wantCalls, withoutBudget(t, api.calls))
			assert.ElementsMatch(t, tt.wantEvents, eventReasons(t, c))
		})
	}

	t.Run("the worker gets what is left of the budget", func(t *testing.T) {
		api := testOrcAPI()
		c := testCluster(t, api, clusterPods())

		require.NoError(t, c.failover(t.Context(), testGate(t), deadSource, "", "", true, time.Now().Add(30*time.Minute), apiv1.FailoverPolicyAbort))

		require.Greater(t, len(api.calls), 1)
		assert.InDelta(t, 30*time.Minute, workerBudget(t, api.calls[1]), float64(time.Minute))
	})

	t.Run("the source pod is gone and the budget is spent waiting for it", func(t *testing.T) {
		api := testOrcAPI()
		pods := slices.DeleteFunc(clusterPods(), func(p *corev1.Pod) bool { return p.Name == "cluster1-mysql-0" })
		c := testCluster(t, api, pods)

		err := c.failover(t.Context(), testGate(t), deadSource, "", "", true, time.Now(), apiv1.FailoverPolicyAbort)

		require.ErrorIs(t, err, errNoSourcePod)
		assert.Equal(t, []string{clusterEndpoint}, api.calls)
	})
}

func TestClusterTimedOut(t *testing.T) {
	t.Run("Abort leaves the cluster without a primary and says so", func(t *testing.T) {
		api := testOrcAPI()
		c := testCluster(t, api, clusterPods())

		err := c.timedOut(t.Context(), testGate(t), deadSource, "", time.Hour, apiv1.FailoverPolicyAbort)

		require.EqualError(t, err, "could not recover the transactions stranded on "+deadSource+" within 1h0m0s")
		assert.Empty(t, api.calls)
		assert.Equal(t, []string{naming.EventFailoverBlocked}, eventReasons(t, c))
	})

	t.Run("Abort reports a blocked failover once", func(t *testing.T) {
		c := testCluster(t, testOrcAPI(), clusterPods())
		g := testGate(t)

		for range 2 {
			require.Error(t, c.timedOut(t.Context(), g, deadSource, "", time.Hour, apiv1.FailoverPolicyAbort))
		}

		assert.Equal(t, []string{naming.EventFailoverBlocked}, eventReasons(t, c))
	})

	t.Run("Force probes, then lets orchestrator fall back to the others", func(t *testing.T) {
		api := testOrcAPI()
		c := testCluster(t, api, clusterPods())

		require.NoError(t, c.timedOut(t.Context(), testGate(t), deadSource, "", time.Hour, apiv1.FailoverPolicyForce))

		assert.Equal(t, []string{
			clusterEndpoint,
			probeCall,
			"api/register-candidate/" + otherReplica + "/3306/neutral",
			"api/register-candidate/" + bestReplica + "/3306/prefer",
		}, api.calls)
		assert.Equal(t, []string{naming.EventFailoverForced}, eventReasons(t, c))
	})

	t.Run("Force stands down for a source that is back", func(t *testing.T) {
		api := testOrcAPI()
		api.worker = workerFails("-probe", errSourceBack)
		c := testCluster(t, api, clusterPods())

		err := c.timedOut(t.Context(), testGate(t), deadSource, "", time.Hour, apiv1.FailoverPolicyForce)

		require.ErrorContains(t, err, failoverlock.ResultSourceRecovered)
		assert.Equal(t, []string{clusterEndpoint, probeCall}, api.calls)
		assert.Empty(t, eventReasons(t, c))
	})

	t.Run("Force with no replica to promote", func(t *testing.T) {
		api := testOrcAPI()
		api.bodies[clusterEndpoint] = []*orchestrator.Instance{replica(deadSource, "", 0)}
		c := testCluster(t, api, clusterPods())

		require.NoError(t, c.timedOut(t.Context(), testGate(t), deadSource, "", time.Hour, apiv1.FailoverPolicyForce))

		assert.Equal(t, []string{clusterEndpoint}, api.calls)
		assert.Empty(t, eventReasons(t, c))
	})
}

func TestProbeSource(t *testing.T) {
	errExec := errors.New("unable to upgrade connection: pod not found")

	tests := map[string]struct {
		sourceIP   string
		noSource   bool
		worker     error
		wantErr    error
		wantCalled bool
	}{
		"the source is still down": {sourceIP: "10.0.0.10", wantCalled: true},
		"the source is back":       {sourceIP: "10.0.0.10", worker: errSourceBack, wantErr: errSourceBack, wantCalled: true},
		"the probe cannot run":     {sourceIP: "10.0.0.10", worker: errExec, wantErr: errExec, wantCalled: true},
		"the source pod is gone":   {noSource: true},
		"the source pod has no IP": {sourceIP: ""},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			api := testOrcAPI()
			api.worker = func(string, []string) error { return tt.worker }

			pods := []*corev1.Pod{mysqlPod("cluster1-mysql-1", "10.0.0.11")}
			if !tt.noSource {
				pods = append(pods, mysqlPod("cluster1-mysql-0", tt.sourceIP))
			}
			c := testCluster(t, api, pods)

			err := probeSource(t.Context(), c, deadSource, bestReplica)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			if tt.wantCalled {
				assert.Equal(t, []string{probeCall}, api.calls)
			} else {
				assert.Empty(t, api.calls)
			}
		})
	}
}

func TestClusterAttempt(t *testing.T) {
	t.Run("backups disabled leave the promotion to orchestrator", func(t *testing.T) {
		api := testOrcAPI()
		c := testCluster(t, api, clusterPods())
		c.cr.Spec.Backup = nil
		g := testGate(t)

		require.NoError(t, c.attempt(t.Context(), g, deadSource, "", true, time.Hour, apiv1.FailoverPolicyAbort))

		assert.Empty(t, api.calls)
		assert.Equal(t, []string{naming.EventFailoverUnprotected}, eventReasons(t, c))
		_, ok, err := g.firstSeen(deadSource)
		require.NoError(t, err)
		assert.False(t, ok, "an unprotected cluster is not timed")
	})

	t.Run("the budget is spent", func(t *testing.T) {
		api := testOrcAPI()
		c := testCluster(t, api, clusterPods())
		g := testGate(t)
		_, _, err := g.markSeen(deadSource, time.Hour, apiv1.FailoverPolicyAbort, "")
		require.NoError(t, err)
		backdateSeen(t, g, deadSource, 2*time.Hour)

		err = c.attempt(t.Context(), g, deadSource, "", true, time.Hour, apiv1.FailoverPolicyForce)

		require.ErrorContains(t, err, "within 1h0m0s")
		assert.Equal(t, []string{instanceEndpoint}, api.calls)
	})

	t.Run("later attempts go by the timeout and policy the first one pinned", func(t *testing.T) {
		api := testOrcAPI()
		c := testCluster(t, api, clusterPods())
		g := testGate(t)
		_, _, err := g.markSeen(deadSource, 2*time.Hour, apiv1.FailoverPolicyForce, "")
		require.NoError(t, err)
		backdateSeen(t, g, deadSource, 90*time.Minute)

		require.NoError(t, c.attempt(t.Context(), g, deadSource, "", true, time.Hour, apiv1.FailoverPolicyAbort))

		require.Greater(t, len(api.calls), 2)
		assert.InDelta(t, 30*time.Minute, workerBudget(t, api.calls[2]), float64(time.Minute))
	})

	t.Run("a source that is back restarts the clock and its receivers", func(t *testing.T) {
		api := testOrcAPI()
		api.worker = workerFails("-probe", errSourceBack)
		c := testCluster(t, api, clusterPods())
		g := testGate(t)

		err := c.attempt(t.Context(), g, deadSource, "", true, time.Hour, apiv1.FailoverPolicyAbort)

		require.True(t, isSourceRecovered(err))
		_, ok, err := g.firstSeen(deadSource)
		require.NoError(t, err)
		assert.False(t, ok, "the next failure gets the whole budget")

		should, err := g.notifyOnce(deadSource, naming.EventFailoverFailed)
		require.NoError(t, err)
		assert.False(t, should, "the report of a failed recovery is muted")

		assert.Contains(t, api.calls, "worker cluster1-mysql-1 -source "+deadSource+" -start-receiver")
		assert.Contains(t, api.calls, "worker cluster1-mysql-2 -source "+deadSource+" -start-receiver")
	})

	t.Run("a failed attempt keeps the clock running", func(t *testing.T) {
		api := testOrcAPI()
		api.worker = workerFails("-timeout", errors.New("connection refused"))
		c := testCluster(t, api, clusterPods())
		g := testGate(t)

		require.Error(t, c.attempt(t.Context(), g, deadSource, "", true, time.Hour, apiv1.FailoverPolicyAbort))

		mark, ok, err := g.firstSeen(deadSource)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, time.Hour, mark.timeout)
	})
}
