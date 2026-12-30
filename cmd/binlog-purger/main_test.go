package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

const listOutput = `[2026-09-09 14:00:00] [info] opened storage
{"status":"success","result":[` +
	`{"name":"binlog.000001","max_timestamp":"2026-09-09T12:30:00"},` +
	`{"name":"binlog.000002","max_timestamp":"2026-09-09T13:00:00"},` +
	`{"name":"binlog.000003","max_timestamp":"2026-09-09T13:30:00"}]}
`

type call struct {
	args   []string
	output string
	err    error
}

// fakeRunner returns the configured outputs of binlog_server calls in order.
type fakeRunner struct {
	t     *testing.T
	calls []call
	n     int
}

func (f *fakeRunner) run(_ context.Context, args ...string) (string, error) {
	f.t.Helper()
	require.Less(f.t, f.n, len(f.calls), "unexpected binlog_server call: %v", args)
	c := f.calls[f.n]
	f.n++
	assert.Equal(f.t, c.args, args)
	return c.output, c.err
}

func TestPurge(t *testing.T) {
	const config = "/etc/binlog_server/config/config.json"

	listCall := call{args: []string{"list", config}, output: listOutput}

	tests := map[string]struct {
		to       string
		before   string
		calls    []call
		expected binlogserver.PurgeResult
		// expectedMessage is checked instead of expected.Message for nothing_to_purge results.
		expectedMessage string
	}{
		"to binlog keeps it": {
			to: "binlog.000003",
			calls: []call{
				listCall,
				{
					args:   []string{"purge_binlogs", config, "binlog.000002"},
					output: "[info] purging\n" + `{"status":"success","result":[{"name":"binlog.000001"},{"name":"binlog.000002"}]}`,
				},
			},
			expected: binlogserver.PurgeResult{Status: binlogserver.PurgeStatusSuccess, UpTo: "binlog.000002", First: "binlog.000001", Purged: 2},
		},
		"to the second binlog": {
			to: "binlog.000002",
			calls: []call{
				listCall,
				{
					args:   []string{"purge_binlogs", config, "binlog.000001"},
					output: `{"status":"success","result":[{"name":"binlog.000001"}]}`,
				},
			},
			expected: binlogserver.PurgeResult{Status: binlogserver.PurgeStatusSuccess, UpTo: "binlog.000001", First: "binlog.000001", Purged: 1},
		},
		"to the oldest binlog": {
			to:              "binlog.000001",
			calls:           []call{listCall},
			expected:        binlogserver.PurgeResult{Status: binlogserver.PurgeStatusNothingToPurge},
			expectedMessage: "binlog.000001 is the oldest binary log",
		},
		"to missing binlog": {
			to:    "binlog.000009",
			calls: []call{listCall},
			expected: binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusInvalidRequest,
				Message: "binary log binlog.000009: binary log is not present in the storage",
			},
		},
		"to binlog in empty storage": {
			to:    "binlog.000001",
			calls: []call{{args: []string{"list", config}, output: `{"status":"success","result":[]}`}},
			expected: binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusInvalidRequest,
				Message: "binary log binlog.000001: binary log is not present in the storage",
			},
		},
		"before timestamp": {
			before: "2026-09-09T13:15:00Z",
			calls: []call{
				{args: []string{"list", config}, output: listOutput},
				{
					args:   []string{"purge_binlogs", config, "binlog.000002"},
					output: `{"status":"success","result":[{"name":"binlog.000001"},{"name":"binlog.000002"}]}`,
				},
			},
			expected: binlogserver.PurgeResult{Status: binlogserver.PurgeStatusSuccess, UpTo: "binlog.000002", First: "binlog.000001", Purged: 2},
		},
		"nothing before timestamp": {
			before:          "2026-09-09T12:00:00Z",
			calls:           []call{listCall},
			expected:        binlogserver.PurgeResult{Status: binlogserver.PurgeStatusNothingToPurge},
			expectedMessage: "2026-09-09T12:00:00Z",
		},
		"empty storage": {
			before:          "2026-09-09T12:00:00Z",
			calls:           []call{{args: []string{"list", config}, output: `{"status":"success","result":[]}`}},
			expected:        binlogserver.PurgeResult{Status: binlogserver.PurgeStatusNothingToPurge},
			expectedMessage: "2026-09-09T12:00:00Z",
		},
		"partial purge": {
			to: "binlog.000003",
			calls: []call{
				listCall,
				{
					args:   []string{"purge_binlogs", config, "binlog.000002"},
					output: `{"status":"warning","result":[{"name":"binlog.000001"},{"name":"binlog.000002"}],"message":"cannot delete binlog.000001"}`,
				},
			},
			expected: binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusWarning,
				UpTo:    "binlog.000002",
				First:   "binlog.000001",
				Purged:  2,
				Message: "cannot delete binlog.000001",
			},
		},
		"purge error": {
			to: "binlog.000003",
			calls: []call{
				listCall,
				{
					args:   []string{"purge_binlogs", config, "binlog.000002"},
					output: `{"status":"error","message":"cannot purge binlog.000002"}`,
					err:    errors.New("exit status 1"),
				},
			},
			expected: binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusError,
				UpTo:    "binlog.000002",
				Message: "cannot purge binlog.000002",
			},
		},
		"purge crashed": {
			to: "binlog.000003",
			calls: []call{
				listCall,
				{
					args:   []string{"purge_binlogs", config, "binlog.000002"},
					output: "[error] segmentation fault",
					err:    errors.New("signal: segmentation fault"),
				},
			},
			expected: binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusError,
				UpTo:    "binlog.000002",
				Message: "binlog_server purge_binlogs: signal: segmentation fault",
			},
		},
		"list error": {
			before: "2026-09-09T13:15:00Z",
			calls: []call{{
				args:   []string{"list", config},
				output: `{"status":"error","message":"cannot open storage"}`,
				err:    errors.New("exit status 1"),
			}},
			expected: binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusError,
				Message: "binlog_server list failed: cannot open storage",
			},
		},
		"list crashed": {
			to: "binlog.000002",
			calls: []call{{
				args:   []string{"list", config},
				output: "[error] segmentation fault",
				err:    errors.New("signal: segmentation fault"),
			}},
			expected: binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusError,
				Message: "binlog_server list: signal: segmentation fault",
			},
		},
		"invalid timestamp": {
			before: "yesterday",
			expected: binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusError,
				Message: `invalid timestamp "yesterday", expected RFC3339 or "2006-01-02 15:04:05"`,
			},
		},
		"no request": {
			expected: binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusError,
				Message: "exactly one of --to and --before is required",
			},
		},
		"both requests": {
			to:     "binlog.000002",
			before: "2026-09-09T13:15:00Z",
			expected: binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusError,
				Message: "exactly one of --to and --before is required",
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			runner := &fakeRunner{t: t, calls: tt.calls}
			result := purge(t.Context(), &purgeGate{}, runner.run, config, tt.to, tt.before)
			if tt.expected.Status == binlogserver.PurgeStatusNothingToPurge {
				assert.Equal(t, tt.expected.Status, result.Status)
				assert.Empty(t, result.UpTo)
				assert.Contains(t, result.Message, tt.expectedMessage)
			} else {
				assert.Equal(t, tt.expected, result)
			}
			assert.Equal(t, len(tt.calls), runner.n, "binlog_server calls")
		})
	}
}

func TestPurgeResultIsParsable(t *testing.T) {
	result := binlogserver.PurgeResult{
		Status:  binlogserver.PurgeStatusWarning,
		UpTo:    "binlog.000002",
		Message: util.Truncate(strings.Repeat("x", 10000), maxMessageLength),
	}
	assert.LessOrEqual(t, len(result.Message), maxMessageLength+3)

	path := filepath.Join(t.TempDir(), "termination-log")
	runner := &fakeRunner{t: t, calls: []call{
		{args: []string{"list", "config.json"}, output: listOutput},
		{
			args:   []string{"purge_binlogs", "config.json", "binlog.000002"},
			output: `{"status":"warning","result":[{"name":"binlog.000001"},{"name":"binlog.000002"}],"message":"` + strings.Repeat("x", 10000) + `"}`,
		},
	}}
	got := purge(t.Context(), &purgeGate{}, runner.run, "config.json", "binlog.000003", "")
	require.NoError(t, writeResult(got, path))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Less(t, len(data), 4096)

	parsed, err := binlogserver.ParsePurgeResult(string(data))
	require.NoError(t, err)
	assert.Equal(t, got, *parsed)
}
