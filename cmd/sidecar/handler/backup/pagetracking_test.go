package backup

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// fakeMySQL emulates how MySQL handles innodb_max_dirty_pages_pct and
// innodb_max_dirty_pages_pct_lwm: setting the former below the latter lowers the
// latter, and the latter can't be set higher than the former.
type fakeMySQL struct {
	mu      sync.Mutex
	maxPct  string
	lwm     string
	queries []string
	getErr  error
	setErr  error
}

func newFakeMySQL(maxPct, lwm string) *fakeMySQL {
	return &fakeMySQL{maxPct: maxPct, lwm: lwm}
}

func pctLess(a, b string) bool {
	x, errX := strconv.ParseFloat(a, 64)
	y, errY := strconv.ParseFloat(b, 64)
	return errX == nil && errY == nil && x < y
}

func (m *fakeMySQL) exec(_ context.Context, query string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.queries = append(m.queries, query)
	switch {
	case query == selectFlushSettingsQuery:
		if m.getErr != nil {
			return "", m.getErr
		}
		return m.maxPct + "\t" + m.lwm + "\n", nil
	case strings.HasPrefix(query, "SET "):
		if m.setErr != nil {
			return "", m.setErr
		}
		// Assignments are applied in order, like MySQL does.
		for assignment := range strings.SplitSeq(strings.TrimPrefix(query, "SET "), ", ") {
			name, value, ok := strings.Cut(strings.TrimPrefix(assignment, "GLOBAL "), "=")
			if !ok {
				return "", errors.Errorf("unexpected query %q", query)
			}
			switch name {
			case maxDirtyPagesPctVar:
				m.maxPct = value
				if pctLess(value, m.lwm) {
					m.lwm = value
				}
			case maxDirtyPagesPctLwmVar:
				if pctLess(m.maxPct, value) {
					value = m.maxPct
				}
				m.lwm = value
			default:
				return "", errors.Errorf("unexpected variable in query %q", query)
			}
		}
		return "", nil
	}
	return "", errors.Errorf("unexpected query %q", query)
}

func (m *fakeMySQL) get() (flushSettings, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return flushSettings{maxPct: m.maxPct, lwm: m.lwm}, append([]string(nil), m.queries...)
}

const waitLine = "2026-12-21T10:48:51.253330-00:00 0 [Note] [MY-011825] [Xtrabackup] " +
	"pagetracking: Sleeping for 1 second, waiting for checkpoint lsn 29927495 to reach to page tracking start lsn 30152534\n"

const otherLine = "2026-12-21T10:48:51.488935-00:00 1 [Note] [MY-011825] [Xtrabackup] >> log scanned up to (30241006)\n"

const (
	selectQuery  = "SELECT @@GLOBAL.innodb_max_dirty_pages_pct, @@GLOBAL.innodb_max_dirty_pages_pct_lwm"
	forceQuery   = "SET GLOBAL innodb_max_dirty_pages_pct=0"
	restoreQuery = "SET GLOBAL innodb_max_dirty_pages_pct=90.000000, GLOBAL innodb_max_dirty_pages_pct_lwm=10.000000"
)

var (
	origSettings   = flushSettings{maxPct: "90.000000", lwm: "10.000000"}
	forcedSettings = flushSettings{maxPct: "0", lwm: "0"}
)

// testLogger is configured like the sidecar logger (development mode), so a log call
// with an odd number of key/value arguments panics instead of passing silently.
func testLogger(t *testing.T) logr.Logger {
	t.Helper()
	return zap.New(zap.UseDevMode(true), zap.WriteTo(io.Discard))
}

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

func readState(t *testing.T, path string) *flushSettings {
	t.Helper()
	s, err := readStateFile(path)
	require.NoError(t, err)
	return s
}

func TestFlushSettings(t *testing.T) {
	t.Run("restore query sets the maximum before the low-water mark", func(t *testing.T) {
		assert.Equal(t, restoreQuery, origSettings.restoreQuery())
	})

	t.Run("parse", func(t *testing.T) {
		s, err := parseFlushSettings("90.000000\t10.000000\n")
		require.NoError(t, err)
		assert.Equal(t, origSettings, s)
	})

	for name, out := range map[string]string{
		"empty":         "",
		"single value":  "90.000000\n",
		"three values":  "90 10 5\n",
		"not a number":  "90 x\n",
		"out of range":  "90 101\n",
		"sql injection": "90;DROP 10\n",
	} {
		t.Run("parse invalid: "+name, func(t *testing.T) {
			_, err := parseFlushSettings(out)
			assert.Error(t, err)
		})
	}
}

func TestCheckpointFlusher(t *testing.T) {
	ctx := context.Background()

	t.Run("does nothing below threshold", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "10.000000")
		state := stateFilePath(t)
		f := newCheckpointFlusher(testLogger(t), db.exec, state)

		writeLines(t, f, otherLine, 100)
		writeLines(t, f, waitLine, pageTrackingWaitThreshold-1)

		require.NoError(t, f.restore(ctx))
		values, queries := db.get()
		assert.Empty(t, queries)
		assert.Equal(t, origSettings, values)
		assert.NoFileExists(t, state)
	})

	t.Run("saves original values, forces flushing once and restores both", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "10.000000")
		state := stateFilePath(t)
		f := newCheckpointFlusher(testLogger(t), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		values, _ := db.get()
		assert.Equal(t, forcedSettings, values, "MySQL lowers the low-water mark too")
		assert.Equal(t, &origSettings, readState(t, state), "original values must be saved while flushing is forced")

		// Further waits must not query MySQL again.
		writeLines(t, f, waitLine, 20)
		_, queries := db.get()
		assert.Len(t, queries, 2)

		require.NoError(t, f.restore(ctx))
		values, queries = db.get()
		assert.Equal(t, origSettings, values)
		assert.Equal(t, []string{selectQuery, forceQuery, restoreQuery}, queries)
		assert.NoFileExists(t, state)

		// restore is idempotent.
		require.NoError(t, f.restore(ctx))
		_, queries = db.get()
		assert.Len(t, queries, 3)
	})

	t.Run("handles lines split across writes", func(t *testing.T) {
		db := newFakeMySQL("75.000000", "5.000000")
		f := newCheckpointFlusher(testLogger(t), db.exec, stateFilePath(t))

		data := strings.Repeat(otherLine+waitLine, pageTrackingWaitThreshold)
		for i := 0; i < len(data); i += 7 {
			end := min(i+7, len(data))
			_, err := f.Write([]byte(data[i:end]))
			require.NoError(t, err)
		}
		values, _ := db.get()
		assert.Equal(t, forcedSettings, values)

		require.NoError(t, f.restore(ctx))
		values, _ = db.get()
		assert.Equal(t, flushSettings{maxPct: "75.000000", lwm: "5.000000"}, values)
	})

	t.Run("incomplete line is not counted", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "10.000000")
		f := newCheckpointFlusher(testLogger(t), db.exec, stateFilePath(t))

		writeLines(t, f, waitLine, pageTrackingWaitThreshold-1)
		writeLines(t, f, strings.TrimSuffix(waitLine, "\n"), 1)
		_, queries := db.get()
		assert.Empty(t, queries)
	})

	t.Run("does not force flushing if reading the values fails", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "10.000000")
		db.getErr = errors.New("access denied")
		state := stateFilePath(t)
		f := newCheckpointFlusher(testLogger(t), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold+20)

		// A single attempt, no retries.
		_, queries := db.get()
		assert.Equal(t, []string{selectQuery}, queries)
		require.NoError(t, f.restore(ctx))
		values, queries := db.get()
		assert.Len(t, queries, 1)
		assert.Equal(t, origSettings, values)
		assert.NoFileExists(t, state)
	})

	t.Run("does not force flushing if a value is invalid", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "not-a-number")
		state := stateFilePath(t)
		f := newCheckpointFlusher(testLogger(t), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold)

		_, queries := db.get()
		assert.Equal(t, []string{selectQuery}, queries)
		assert.NoFileExists(t, state)
	})

	t.Run("does not force flushing if the state file can't be written", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "10.000000")
		state := filepath.Join(t.TempDir(), "missing-dir", "state")
		f := newCheckpointFlusher(testLogger(t), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold+20)

		values, queries := db.get()
		assert.Equal(t, []string{selectQuery}, queries, "the variables must not be changed without saved original values")
		assert.Equal(t, origSettings, values)
		require.NoError(t, f.restore(ctx))
		_, queries = db.get()
		assert.Len(t, queries, 1)
	})

	t.Run("still restores if forcing returned an error", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "10.000000")
		db.setErr = errors.New("connection lost")
		state := stateFilePath(t)
		f := newCheckpointFlusher(testLogger(t), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold+20)
		_, queries := db.get()
		assert.Equal(t, []string{selectQuery, forceQuery}, queries)

		db.setErr = nil
		require.NoError(t, f.restore(ctx))
		values, queries := db.get()
		assert.Equal(t, origSettings, values)
		assert.Equal(t, []string{selectQuery, forceQuery, restoreQuery}, queries)
		assert.NoFileExists(t, state)
	})

	t.Run("keeps state file if restoring fails", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "10.000000")
		state := stateFilePath(t)
		f := newCheckpointFlusher(testLogger(t), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		db.setErr = errors.New("connection refused")

		assert.Error(t, f.restore(ctx))
		assert.Equal(t, &origSettings, readState(t, state), "state file is needed for recovery")
	})

	t.Run("uses values from existing state file as original", func(t *testing.T) {
		// A previous backup was interrupted: the variables are still 0, the file has the originals.
		db := newFakeMySQL("0.000000", "0.000000")
		state := stateFilePath(t)
		require.NoError(t, writeStateFile(state, origSettings))
		f := newCheckpointFlusher(testLogger(t), db.exec, state)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		require.NoError(t, f.restore(ctx))

		values, queries := db.get()
		assert.Equal(t, origSettings, values)
		assert.Equal(t, []string{forceQuery, restoreQuery}, queries, "the current values (0) must not be read as original")
		assert.NoFileExists(t, state)
	})

	t.Run("does not force flushing after restore", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "10.000000")
		f := newCheckpointFlusher(testLogger(t), db.exec, stateFilePath(t))

		require.NoError(t, f.restore(ctx))
		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		_, queries := db.get()
		assert.Empty(t, queries)
	})
}

func TestRecoverForcedFlushing(t *testing.T) {
	ctx := context.Background()

	t.Run("no state file", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "10.000000")
		require.NoError(t, recoverForcedFlushing(ctx, testLogger(t), db.exec, stateFilePath(t)))
		_, queries := db.get()
		assert.Empty(t, queries)
	})

	t.Run("restores both values and removes state file", func(t *testing.T) {
		db := newFakeMySQL("0.000000", "0.000000")
		state := stateFilePath(t)
		require.NoError(t, writeStateFile(state, origSettings))

		require.NoError(t, recoverForcedFlushing(ctx, testLogger(t), db.exec, state))
		values, queries := db.get()
		assert.Equal(t, origSettings, values)
		assert.Equal(t, []string{restoreQuery}, queries)
		assert.NoFileExists(t, state)
	})

	t.Run("keeps state file if restoring fails", func(t *testing.T) {
		db := newFakeMySQL("0.000000", "0.000000")
		db.setErr = errors.New("connection refused")
		state := stateFilePath(t)
		require.NoError(t, writeStateFile(state, origSettings))

		assert.Error(t, recoverForcedFlushing(ctx, testLogger(t), db.exec, state))
		assert.Equal(t, &origSettings, readState(t, state))
	})

	for name, content := range map[string]string{
		"sql injection":            "90; DROP TABLE x\n",
		"missing low-water mark":   "90.000000\n",
		"invalid low-water mark":   "90.000000\tx\n",
		"low-water mark injection": "90.000000\t10; DROP TABLE x\n",
	} {
		t.Run("removes invalid state file without querying MySQL: "+name, func(t *testing.T) {
			db := newFakeMySQL("90.000000", "10.000000")
			state := stateFilePath(t)
			require.NoError(t, os.WriteFile(state, []byte(content), 0o600))

			require.NoError(t, recoverForcedFlushing(ctx, testLogger(t), db.exec, state))
			_, queries := db.get()
			assert.Empty(t, queries)
			assert.NoFileExists(t, state)
		})
	}
}

func TestStartFlushRecovery(t *testing.T) {
	t.Run("restores in the background", func(t *testing.T) {
		db := newFakeMySQL("0.000000", "0.000000")
		state := stateFilePath(t)
		require.NoError(t, writeStateFile(state, origSettings))

		h := &Handler{mysqlExecFunc: db.exec, flushStateFile: state}
		h.startFlushRecovery()

		assert.Eventually(t, func() bool {
			values, _ := db.get()
			_, err := os.Stat(state)
			return values == origSettings && os.IsNotExist(err)
		}, 5*time.Second, 10*time.Millisecond)
		assert.Eventually(t, func() bool { return !h.flushRecoveryRunning.Load() }, 5*time.Second, 10*time.Millisecond)
		assert.True(t, h.status.tryRunBackup(), "backup lock must be released")
	})

	t.Run("does nothing without state file", func(t *testing.T) {
		db := newFakeMySQL("90.000000", "10.000000")
		h := &Handler{mysqlExecFunc: db.exec, flushStateFile: stateFilePath(t)}
		h.startFlushRecovery()

		assert.False(t, h.flushRecoveryRunning.Load())
		_, queries := db.get()
		assert.Empty(t, queries)
	})

	t.Run("doesn't run while a backup holds the lock", func(t *testing.T) {
		db := newFakeMySQL("0.000000", "0.000000")
		state := stateFilePath(t)
		require.NoError(t, writeStateFile(state, origSettings))

		h := &Handler{mysqlExecFunc: db.exec, flushStateFile: state}
		require.True(t, h.status.tryRunBackup())
		h.startFlushRecovery()

		time.Sleep(100 * time.Millisecond)
		_, queries := db.get()
		assert.Empty(t, queries)
		assert.Equal(t, &origSettings, readState(t, state))

		// Simulate the backup cleaning up: recovery stops once the file is gone.
		require.NoError(t, os.Remove(state))
		h.status.doneBackup()
	})
}
