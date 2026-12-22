package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	xb "github.com/percona/percona-server-mysql-operator/pkg/xtrabackup"
)

func TestUsesPageTracking(t *testing.T) {
	withArgs := func(args ...string) *xb.BackupConfig {
		return &xb.BackupConfig{
			ContainerOptions: &apiv1.BackupContainerOptions{
				Args: apiv1.BackupContainerArgs{Xtrabackup: args},
			},
		}
	}

	tests := map[string]struct {
		conf *xb.BackupConfig
		want bool
	}{
		"nil config":                {conf: nil, want: false},
		"no container options":      {conf: &xb.BackupConfig{}, want: false},
		"no page tracking":          {conf: withArgs("--compress", "--parallel=2"), want: false},
		"page tracking":             {conf: withArgs("--compress", "--page-tracking"), want: true},
		"page tracking with value":  {conf: withArgs("--page-tracking=ON"), want: true},
		"similar flag is not match": {conf: withArgs("--page-tracking-foo"), want: false},
		"xbcloud arg is not match": {
			conf: &xb.BackupConfig{
				ContainerOptions: &apiv1.BackupContainerOptions{
					Args: apiv1.BackupContainerArgs{Xbcloud: []string{"--page-tracking"}},
				},
			},
			want: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, usesPageTracking(tt.conf))
		})
	}
}

type fakeMySQL struct {
	mu      sync.Mutex
	value   string
	queries []string
	getErr  error
	setErr  error
}

func (m *fakeMySQL) exec(_ context.Context, query string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.queries = append(m.queries, query)
	switch {
	case strings.HasPrefix(query, "SELECT @@GLOBAL."+maxDirtyPagesPctVar):
		if m.getErr != nil {
			return "", m.getErr
		}
		return m.value + "\n", nil
	case strings.HasPrefix(query, "SET GLOBAL "+maxDirtyPagesPctVar+"="):
		if m.setErr != nil {
			return "", m.setErr
		}
		m.value = strings.TrimPrefix(query, "SET GLOBAL "+maxDirtyPagesPctVar+"=")
		return "", nil
	}
	return "", errors.Errorf("unexpected query %q", query)
}

func (m *fakeMySQL) get() (string, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.value, append([]string(nil), m.queries...)
}

const waitLine = "2026-12-21T10:48:51.253330-00:00 0 [Note] [MY-011825] [Xtrabackup] " +
	"pagetracking: Sleeping for 1 second, waiting for checkpoint lsn 29927495 to reach to page tracking start lsn 30152534\n"

const otherLine = "2026-12-21T10:48:51.488935-00:00 1 [Note] [MY-011825] [Xtrabackup] >> log scanned up to (30241006)\n"

const (
	selectQuery  = "SELECT @@GLOBAL.innodb_max_dirty_pages_pct"
	forceQuery   = "SET GLOBAL innodb_max_dirty_pages_pct=0"
	restoreQuery = "SET GLOBAL innodb_max_dirty_pages_pct=90.000000"
)

func writeLines(t *testing.T, f *checkpointFlusher, line string, n int) {
	t.Helper()
	for range n {
		written, err := f.Write([]byte(line))
		require.NoError(t, err)
		require.Equal(t, len(line), written)
	}
}

func stateFilePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), ".innodb_max_dirty_pages_pct.orig")
}

func readState(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err)
	return strings.TrimSpace(string(data))
}

func TestCheckpointFlusher(t *testing.T) {
	ctx := context.Background()

	t.Run("does nothing below threshold", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		state := stateFilePath(t)
		f := newCheckpointFlusher(logr.Discard(), db.exec, state)

		writeLines(t, f, otherLine, 100)
		writeLines(t, f, waitLine, pageTrackingWaitThreshold-1)

		require.NoError(t, f.restore(ctx))
		value, queries := db.get()
		assert.Empty(t, queries)
		assert.Equal(t, "90.000000", value)
		assert.NoFileExists(t, state)
	})

	t.Run("saves original value, forces flushing once and restores it", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		state := stateFilePath(t)
		f := newCheckpointFlusher(logr.Discard(), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		value, _ := db.get()
		assert.Equal(t, "0", value)
		assert.Equal(t, "90.000000", readState(t, state), "original value must be saved while flushing is forced")

		// Further waits must not query MySQL again.
		writeLines(t, f, waitLine, 20)
		_, queries := db.get()
		assert.Len(t, queries, 2)

		require.NoError(t, f.restore(ctx))
		value, queries = db.get()
		assert.Equal(t, "90.000000", value)
		assert.Equal(t, []string{selectQuery, forceQuery, restoreQuery}, queries)
		assert.NoFileExists(t, state)

		// restore is idempotent.
		require.NoError(t, f.restore(ctx))
		_, queries = db.get()
		assert.Len(t, queries, 3)
	})

	t.Run("handles lines split across writes", func(t *testing.T) {
		db := &fakeMySQL{value: "75.000000"}
		f := newCheckpointFlusher(logr.Discard(), db.exec, stateFilePath(t))

		data := strings.Repeat(otherLine+waitLine, pageTrackingWaitThreshold)
		for i := 0; i < len(data); i += 7 {
			end := min(i+7, len(data))
			_, err := f.Write([]byte(data[i:end]))
			require.NoError(t, err)
		}
		value, _ := db.get()
		assert.Equal(t, "0", value)

		require.NoError(t, f.restore(ctx))
		value, _ = db.get()
		assert.Equal(t, "75.000000", value)
	})

	t.Run("incomplete line is not counted", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		f := newCheckpointFlusher(logr.Discard(), db.exec, stateFilePath(t))

		writeLines(t, f, waitLine, pageTrackingWaitThreshold-1)
		writeLines(t, f, strings.TrimSuffix(waitLine, "\n"), 1)
		_, queries := db.get()
		assert.Empty(t, queries)
	})

	t.Run("does not force flushing if reading the value fails", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000", getErr: errors.New("access denied")}
		state := stateFilePath(t)
		f := newCheckpointFlusher(logr.Discard(), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold+20)

		// A single attempt, no retries.
		_, queries := db.get()
		assert.Equal(t, []string{selectQuery}, queries)
		require.NoError(t, f.restore(ctx))
		value, queries := db.get()
		assert.Len(t, queries, 1)
		assert.Equal(t, "90.000000", value)
		assert.NoFileExists(t, state)
	})

	t.Run("does not force flushing if the value is invalid", func(t *testing.T) {
		db := &fakeMySQL{value: "not-a-number"}
		state := stateFilePath(t)
		f := newCheckpointFlusher(logr.Discard(), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold)

		_, queries := db.get()
		assert.Equal(t, []string{selectQuery}, queries)
		assert.NoFileExists(t, state)
	})

	t.Run("does not force flushing if the state file can't be written", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		state := filepath.Join(t.TempDir(), "missing-dir", "state")
		f := newCheckpointFlusher(logr.Discard(), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold+20)

		value, queries := db.get()
		assert.Equal(t, []string{selectQuery}, queries, "the variable must not be changed without a saved original value")
		assert.Equal(t, "90.000000", value)
		require.NoError(t, f.restore(ctx))
		_, queries = db.get()
		assert.Len(t, queries, 1)
	})

	t.Run("still restores if forcing returned an error", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000", setErr: errors.New("connection lost")}
		state := stateFilePath(t)
		f := newCheckpointFlusher(logr.Discard(), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold+20)
		_, queries := db.get()
		assert.Equal(t, []string{selectQuery, forceQuery}, queries)

		db.setErr = nil
		require.NoError(t, f.restore(ctx))
		value, queries := db.get()
		assert.Equal(t, "90.000000", value)
		assert.Equal(t, []string{selectQuery, forceQuery, restoreQuery}, queries)
		assert.NoFileExists(t, state)
	})

	t.Run("keeps state file if restoring fails", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		state := stateFilePath(t)
		f := newCheckpointFlusher(logr.Discard(), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		db.setErr = errors.New("connection refused")

		assert.Error(t, f.restore(ctx))
		assert.Equal(t, "90.000000", readState(t, state), "state file is needed for recovery")
	})

	t.Run("uses value from existing state file as original", func(t *testing.T) {
		// A previous backup was interrupted: the variable is still 0, the file has the original.
		db := &fakeMySQL{value: "0.000000"}
		state := stateFilePath(t)
		require.NoError(t, writeStateFile(state, "90.000000"))
		f := newCheckpointFlusher(logr.Discard(), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		require.NoError(t, f.restore(ctx))

		value, queries := db.get()
		assert.Equal(t, "90.000000", value)
		assert.Equal(t, []string{forceQuery, restoreQuery}, queries, "the current value (0) must not be read as original")
		assert.NoFileExists(t, state)
	})

	t.Run("does not force flushing after restore", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		f := newCheckpointFlusher(logr.Discard(), db.exec, stateFilePath(t))

		require.NoError(t, f.restore(ctx))
		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		_, queries := db.get()
		assert.Empty(t, queries)
	})
}

func TestRecoverForcedFlushing(t *testing.T) {
	ctx := context.Background()

	t.Run("no state file", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		require.NoError(t, recoverForcedFlushing(ctx, logr.Discard(), db.exec, stateFilePath(t)))
		_, queries := db.get()
		assert.Empty(t, queries)
	})

	t.Run("restores value and removes state file", func(t *testing.T) {
		db := &fakeMySQL{value: "0.000000"}
		state := stateFilePath(t)
		require.NoError(t, writeStateFile(state, "90.000000"))

		require.NoError(t, recoverForcedFlushing(ctx, logr.Discard(), db.exec, state))
		value, queries := db.get()
		assert.Equal(t, "90.000000", value)
		assert.Equal(t, []string{restoreQuery}, queries)
		assert.NoFileExists(t, state)
	})

	t.Run("keeps state file if restoring fails", func(t *testing.T) {
		db := &fakeMySQL{value: "0.000000", setErr: errors.New("connection refused")}
		state := stateFilePath(t)
		require.NoError(t, writeStateFile(state, "90.000000"))

		assert.Error(t, recoverForcedFlushing(ctx, logr.Discard(), db.exec, state))
		assert.Equal(t, "90.000000", readState(t, state))
	})

	t.Run("removes invalid state file without querying MySQL", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		state := stateFilePath(t)
		require.NoError(t, os.WriteFile(state, []byte("90; DROP TABLE x\n"), 0o600))

		require.NoError(t, recoverForcedFlushing(ctx, logr.Discard(), db.exec, state))
		_, queries := db.get()
		assert.Empty(t, queries)
		assert.NoFileExists(t, state)
	})
}

func TestStartFlushRecovery(t *testing.T) {
	t.Run("restores in the background", func(t *testing.T) {
		db := &fakeMySQL{value: "0.000000"}
		state := stateFilePath(t)
		require.NoError(t, writeStateFile(state, "90.000000"))

		h := &Handler{mysqlExecFunc: db.exec, flushStateFile: state}
		h.startFlushRecovery()

		assert.Eventually(t, func() bool {
			value, _ := db.get()
			_, err := os.Stat(state)
			return value == "90.000000" && os.IsNotExist(err)
		}, 5*time.Second, 10*time.Millisecond)
		assert.Eventually(t, func() bool { return !h.flushRecoveryRunning.Load() }, 5*time.Second, 10*time.Millisecond)
		assert.True(t, h.status.tryRunBackup(), "backup lock must be released")
	})

	t.Run("does nothing without state file", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		h := &Handler{mysqlExecFunc: db.exec, flushStateFile: stateFilePath(t)}
		h.startFlushRecovery()

		assert.False(t, h.flushRecoveryRunning.Load())
		_, queries := db.get()
		assert.Empty(t, queries)
	})

	t.Run("doesn't run while a backup holds the lock", func(t *testing.T) {
		db := &fakeMySQL{value: "0.000000"}
		state := stateFilePath(t)
		require.NoError(t, writeStateFile(state, "90.000000"))

		h := &Handler{mysqlExecFunc: db.exec, flushStateFile: state}
		require.True(t, h.status.tryRunBackup())
		h.startFlushRecovery()

		time.Sleep(100 * time.Millisecond)
		_, queries := db.get()
		assert.Empty(t, queries)
		assert.Equal(t, "90.000000", readState(t, state))

		// Simulate the backup cleaning up: recovery stops once the file is gone.
		require.NoError(t, os.Remove(state))
		h.status.doneBackup()
	})
}
