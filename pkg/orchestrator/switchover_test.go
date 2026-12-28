package orchestrator

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	restclient "k8s.io/client-go/rest"
)

const execFails = "exec fails"

type orcRoutes struct {
	answers map[string][]string
	calls   []string
}

func (o *orcRoutes) Exec(_ context.Context, _ *corev1.Pod, _ string, cmd []string, _ io.Reader, stdout, _ io.Writer, _ bool) error {
	for route, bodies := range o.answers {
		if !strings.Contains(cmd[2], "localhost:3000/api/"+route) {
			continue
		}
		o.calls = append(o.calls, route)
		body := bodies[0]
		if len(bodies) > 1 {
			o.answers[route] = bodies[1:]
		}
		if body == execFails {
			return errors.New("curl timed out")
		}
		_, err := io.WriteString(stdout, body)
		return err
	}
	return nil
}

func (*orcRoutes) REST() restclient.Interface { return nil }
func (*orcRoutes) Config() *restclient.Config { return nil }

func TestSwitchoverUnfitReason(t *testing.T) {
	fit := func() Instance {
		return Instance{
			IsLastCheckValid:            true,
			ReplicationIOThreadRunning:  true,
			ReplicationSQLThreadRunning: true,
			ReplicationLagSeconds:       sql.NullInt64{Int64: 5, Valid: true},
		}
	}

	tests := map[string]struct {
		mutate func(i *Instance)
		want   string
	}{
		"fit":                 {mutate: func(*Instance) {}},
		"lag at the limit":    {mutate: func(i *Instance) { i.ReplicationLagSeconds.Int64 = 120 }},
		"unreachable":         {mutate: func(i *Instance) { i.IsLastCheckValid = false }, want: "orchestrator cannot reach it"},
		"io thread stopped":   {mutate: func(i *Instance) { i.ReplicationIOThreadRunning = false }, want: "replication is not running"},
		"sql thread stopped":  {mutate: func(i *Instance) { i.ReplicationSQLThreadRunning = false }, want: "replication is not running"},
		"lag unknown":         {mutate: func(i *Instance) { i.ReplicationLagSeconds = sql.NullInt64{} }, want: "replication lag is unknown"},
		"lag above the limit": {mutate: func(i *Instance) { i.ReplicationLagSeconds.Int64 = 121 }, want: "replication lag 121s exceeds 2m0s"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			inst := fit()
			tc.mutate(&inst)
			assert.Equal(t, tc.want, inst.SwitchoverUnfitReason(2*time.Minute))
		})
	}
}

func TestInstanceDecodesReplicationThreads(t *testing.T) {
	inst := new(Instance)
	err := unmarshalOrcResponse([]byte(`{"ReplicationIOThreadRuning":true,"ReplicationSQLThreadRuning":false,"ReplicationLagSeconds":{"Int64":3,"Valid":true}}`), inst)

	require.NoError(t, err)
	assert.True(t, inst.ReplicationIOThreadRunning)
	assert.False(t, inst.ReplicationSQLThreadRunning)
	assert.Equal(t, sql.NullInt64{Int64: 3, Valid: true}, inst.ReplicationLagSeconds)
}

func TestEnsureNodeIsPrimary(t *testing.T) {
	const (
		oldPrimary    = `{"Key":{"Hostname":"mysql-2","Port":3306},"InstanceAlias":"mysql-2"}`
		newPrimary    = `{"Key":{"Hostname":"mysql-0","Port":3306},"InstanceAlias":"mysql-0"}`
		ok            = `{"Code":"OK","Message":"ok"}`
		refused       = `{"Code":"ERROR","Message":"Desired replica mysql-0 is lagging"}`
		inSwitchover  = `{"Key":{"Hostname":"mysql-2","Port":3306},"InstanceAlias":"mysql-2","ReadOnly":true,"IsDowntimed":true,"DowntimeOwner":"percona-server-mysql-operator","DowntimeReason":"graceful-switchover"}`
		catchUpFailed = `{"Code":"ERROR","Message":"WaitForExecBinlogCoordinatesToReach: reached maxWait 2m0s on mysql-0"}`
		frozenOld     = `{"Key":{"Hostname":"mysql-2","Port":3306},"InstanceAlias":"mysql-2","ReadOnly":true}`
		writableOld   = `{"Key":{"Hostname":"mysql-2","Port":3306},"InstanceAlias":"mysql-2"}`
		replicaOfOld  = `{"Key":{"Hostname":"mysql-0","Port":3306},"InstanceAlias":"mysql-0","ReadOnly":true,"MasterKey":{"Hostname":"mysql-2","Port":3306}}`
		promoted      = `{"Key":{"Hostname":"mysql-0","Port":3306},"InstanceAlias":"mysql-0"}`
		otherPromoted = `{"Key":{"Hostname":"mysql-1","Port":3306},"InstanceAlias":"mysql-1"}`
		oldReplicates = `{"Key":{"Hostname":"mysql-2","Port":3306},"InstanceAlias":"mysql-2","ReadOnly":true,"MasterKey":{"Hostname":"mysql-0","Port":3306}}`
	)
	cluster := func(instances ...string) string { return "[" + strings.Join(instances, ",") + "]" }

	tests := map[string]struct {
		answers      map[string][]string
		wantErr      error
		wantErrIn    string
		wantErrNotIs error
		wantCalls    []string
	}{
		"takeover succeeds": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {newPrimary},
				"end-downtime/":                 {ok},
			},
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "end-downtime/"},
		},
		"empty reply keeps the downtime": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {""},
				"end-downtime/":                 {ok},
			},
			wantErr:   ErrEmptyResponse,
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto"},
		},
		"unresolved switchover blocks another takeover": {
			answers: map[string][]string{
				"master/":                       {inSwitchover},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {refused},
			},
			wantErr:   ErrSwitchoverInProgress,
			wantCalls: []string{"master/"},
		},
		"failed call keeps the downtime": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {execFails},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "curl timed out",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto"},
		},
		"failed takeover ends the downtime": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {refused},
				"all-instances":                 {cluster(writableOld, replicaOfOld)},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "graceful takeover: Desired replica mysql-0 is lagging",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "all-instances", "end-downtime/"},
		},
		"failed end of downtime after a failed takeover keeps the takeover error": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {refused},
				"all-instances":                 {cluster(writableOld, replicaOfOld)},
				"end-downtime/":                 {execFails},
			},
			wantErrIn: "Desired replica mysql-0 is lagging",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "all-instances", "end-downtime/"},
		},
		"failed catch-up makes the frozen primary writable again": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {catchUpFailed},
				"all-instances":                 {cluster(frozenOld, replicaOfOld)},
				"set-writeable/":                {ok},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "graceful takeover: WaitForExecBinlogCoordinatesToReach",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "all-instances", "set-writeable/", "end-downtime/"},
		},
		"failed takeover after the promotion leaves the old primary read-only": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {catchUpFailed},
				"all-instances":                 {cluster(frozenOld, promoted)},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "graceful takeover",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "all-instances", "end-downtime/"},
		},
		"failed takeover after the old primary was repointed leaves it read-only": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {catchUpFailed},
				"all-instances":                 {cluster(oldReplicates, replicaOfOld)},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "graceful takeover",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "all-instances", "end-downtime/"},
		},
		"failed takeover with the candidate unknown leaves the old primary read-only": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {catchUpFailed},
				"all-instances":                 {cluster(frozenOld)},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "graceful takeover",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "all-instances", "end-downtime/"},
		},
		"failed restore of writes is reported with the takeover error": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {catchUpFailed},
				"all-instances":                 {cluster(frozenOld, replicaOfOld)},
				"set-writeable/":                {execFails},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "reached maxWait 2m0s on mysql-0; restore writes on mysql-2: run",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "all-instances", "set-writeable/", "end-downtime/"},
		},
		"failed lookup after a failed takeover is reported without its sentinel": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {catchUpFailed},
				"all-instances":                 {`{"Code":"ERROR","Message":"Unauthorized"}`},
				"end-downtime/":                 {ok},
			},
			wantErrIn:    "reached maxWait 2m0s on mysql-0; restore writes on mysql-2: get instances",
			wantErrNotIs: ErrUnauthorized,
			wantCalls:    []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "all-instances", "end-downtime/"},
		},
		"failed takeover with another writable instance leaves the old primary read-only": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {catchUpFailed},
				"all-instances":                 {cluster(frozenOld, replicaOfOld, otherPromoted)},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "graceful takeover",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "all-instances", "end-downtime/"},
		},
		"failed takeover of a primary that was read-only before leaves it read-only": {
			answers: map[string][]string{
				"master/":                       {frozenOld},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {catchUpFailed},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "graceful takeover",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "end-downtime/"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cli := &orcRoutes{answers: tc.answers}

			err := EnsureNodeIsPrimary(t.Context(), cli, &corev1.Pod{}, "cluster", "mysql-0", 3306, 2*time.Minute)

			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
			case tc.wantErrIn != "":
				require.ErrorContains(t, err, tc.wantErrIn)
			default:
				require.NoError(t, err)
			}
			if tc.wantErrNotIs != nil {
				assert.NotErrorIs(t, err, tc.wantErrNotIs)
			}
			assert.Equal(t, tc.wantCalls, cli.calls)
		})
	}
}
