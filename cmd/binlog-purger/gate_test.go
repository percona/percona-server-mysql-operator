package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
)

func TestPurgeGate(t *testing.T) {
	t.Run("cancel before start", func(t *testing.T) {
		listCanceled := false
		g := &purgeGate{cancelList: func() { listCanceled = true }}

		assert.True(t, g.cancel())
		assert.True(t, listCanceled, "listing must be interrupted")
		assert.False(t, g.start(), "a canceled purge must not start")
		assert.True(t, g.isCanceled())
	})

	t.Run("cancel after start", func(t *testing.T) {
		listCanceled := false
		g := &purgeGate{cancelList: func() { listCanceled = true }}

		assert.True(t, g.start())
		assert.False(t, g.cancel(), "a started purge must not be canceled")
		assert.False(t, listCanceled)
		assert.False(t, g.isCanceled())
	})
}

func TestPurgeCancellation(t *testing.T) {
	const config = "config.json"

	t.Run("canceled during listing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gate := &purgeGate{cancelList: cancel}

		run := func(ctx context.Context, args ...string) (string, error) {
			require.Equal(t, binlogserver.ListCommand, args[0], "purge_binlogs must not run")
			// The signal arrives while binlog_server list runs.
			require.True(t, gate.cancel())
			<-ctx.Done()
			return "", ctx.Err()
		}

		result := purge(ctx, gate, run, config, "binlog.000003", "")
		assert.Equal(t, canceledResult(), result)
	})

	t.Run("canceled after listing", func(t *testing.T) {
		gate := &purgeGate{}
		run := func(_ context.Context, args ...string) (string, error) {
			require.Equal(t, binlogserver.ListCommand, args[0], "purge_binlogs must not run")
			require.True(t, gate.cancel())
			return listOutput, nil
		}

		result := purge(t.Context(), gate, run, config, "binlog.000003", "")
		assert.Equal(t, canceledResult(), result)
	})

	t.Run("signal during purge doesn't interrupt it", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gate := &purgeGate{cancelList: cancel}

		run := func(runCtx context.Context, args ...string) (string, error) {
			if args[0] == binlogserver.ListCommand {
				return listOutput, nil
			}
			require.Equal(t, binlogserver.PurgeCommand, args[0])
			// The signal arrives while binlog_server purge_binlogs runs.
			assert.False(t, gate.cancel())
			cancel()
			assert.NoError(t, runCtx.Err(), "purge_binlogs must not be interrupted")
			return `{"status":"success","result":[{"name":"binlog.000001"},{"name":"binlog.000002"}]}`, nil
		}

		result := purge(ctx, gate, run, config, "binlog.000003", "")
		assert.Equal(t, binlogserver.PurgeResult{
			Status: binlogserver.PurgeStatusSuccess,
			UpTo:   "binlog.000002",
			First:  "binlog.000001",
			Purged: 2,
		}, result)
	})
}
