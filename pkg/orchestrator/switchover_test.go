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
		oldPrimary          = `{"Key":{"Hostname":"mysql-2","Port":3306},"InstanceAlias":"mysql-2"}`
		oldPrimaryStranded  = `{"Key":{"Hostname":"mysql-2","Port":3306},"InstanceAlias":"mysql-2","ReadOnly":true}`
		oldPrimaryWritable  = `{"Key":{"Hostname":"mysql-2","Port":3306},"InstanceAlias":"mysql-2","ReadOnly":false}`
		oldPrimaryDemoted   = `{"Key":{"Hostname":"mysql-2","Port":3306},"InstanceAlias":"mysql-2","ReadOnly":true,"MasterKey":{"Hostname":"mysql-0","Port":3306}}`
		targetReplicating   = `{"Key":{"Hostname":"mysql-0","Port":3306},"InstanceAlias":"mysql-0","MasterKey":{"Hostname":"mysql-2","Port":3306}}`
		targetPromoted      = `{"Key":{"Hostname":"mysql-0","Port":3306},"InstanceAlias":"mysql-0"}`
		newPrimary          = `{"Key":{"Hostname":"mysql-0","Port":3306},"InstanceAlias":"mysql-0"}`
		ok                  = `{"Code":"OK","Message":"ok"}`
		refused             = `{"Code":"ERROR","Message":"Desired replica mysql-0 is lagging"}`
		failedAfterPromoted = `{"Code":"ERROR","Message":"ChangeMasterTo failed on mysql-2"}`
		inSwitchover        = `{"Key":{"Hostname":"mysql-2","Port":3306},"InstanceAlias":"mysql-2","ReadOnly":true,"IsDowntimed":true,"DowntimeOwner":"percona-server-mysql-operator","DowntimeReason":"graceful-switchover"}`
	)

	tests := map[string]struct {
		answers   map[string][]string
		wantErr   error
		wantErrIn string
		wantCalls []string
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
				"refresh/":                      {ok, ok},
				"instance/":                     {targetReplicating, inSwitchover},
				"set-writeable/":                {ok},
				"end-downtime/":                 {ok},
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
		"takeover failed before promotion makes the old primary writable": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {refused},
				"refresh/":                      {ok, ok},
				"instance/":                     {targetReplicating, oldPrimaryStranded},
				"set-writeable/":                {ok},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "Desired replica mysql-0 is lagging",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "refresh/", "instance/", "refresh/", "instance/", "set-writeable/", "end-downtime/"},
		},
		"takeover failed after promotion leaves the old primary read-only": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {failedAfterPromoted},
				"refresh/":                      {ok},
				"instance/":                     {targetPromoted},
				"set-writeable/":                {ok},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "ChangeMasterTo failed on mysql-2",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "refresh/", "instance/", "end-downtime/"},
		},
		"old primary already replicating is left alone": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {refused},
				"refresh/":                      {ok, ok},
				"instance/":                     {targetReplicating, oldPrimaryDemoted},
				"set-writeable/":                {ok},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "Desired replica mysql-0 is lagging",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "refresh/", "instance/", "refresh/", "instance/", "end-downtime/"},
		},
		"writable old primary is left alone": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {refused},
				"refresh/":                      {ok, ok},
				"instance/":                     {targetReplicating, oldPrimaryWritable},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "Desired replica mysql-0 is lagging",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "refresh/", "instance/", "refresh/", "instance/", "end-downtime/"},
		},
		"unreadable target leaves the old primary alone": {
			answers: map[string][]string{
				"master/":                       {oldPrimary},
				"begin-downtime/":               {ok},
				"graceful-master-takeover-auto": {refused},
				"refresh/":                      {execFails},
				"end-downtime/":                 {ok},
			},
			wantErrIn: "refresh mysql-0 after the failed takeover",
			wantCalls: []string{"master/", "begin-downtime/", "graceful-master-takeover-auto", "refresh/", "end-downtime/"},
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
			assert.Equal(t, tc.wantCalls, cli.calls)
		})
	}
}
