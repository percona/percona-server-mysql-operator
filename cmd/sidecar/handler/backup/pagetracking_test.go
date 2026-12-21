package backup

import (
	"context"
	"strings"
	"sync"
	"testing"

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

const waitLine = "2026-12-21T10:48:51.253330-00:00 0 [Note] [MY-011825] [Xtrabackup] " +
	"pagetracking: Sleeping for 1 second, waiting for checkpoint lsn 29927495 to reach to page tracking start lsn 30152534\n"

const otherLine = "2026-12-21T10:48:51.488935-00:00 1 [Note] [MY-011825] [Xtrabackup] >> log scanned up to (30241006)\n"

func writeLines(t *testing.T, f *checkpointFlusher, line string, n int) {
	t.Helper()
	for range n {
		written, err := f.Write([]byte(line))
		require.NoError(t, err)
		require.Equal(t, len(line), written)
	}
}

func TestCheckpointFlusher(t *testing.T) {
	ctx := context.Background()

	t.Run("does nothing below threshold", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		f := newCheckpointFlusher(logr.Discard(), db.exec)

		writeLines(t, f, otherLine, 100)
		writeLines(t, f, waitLine, pageTrackingWaitThreshold-1)

		assert.Empty(t, db.queries)
		require.NoError(t, f.restore(ctx))
		assert.Empty(t, db.queries)
		assert.Equal(t, "90.000000", db.value)
	})

	t.Run("forces flushing once and restores original value", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		f := newCheckpointFlusher(logr.Discard(), db.exec)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		assert.Equal(t, "0", db.value)

		// Further waits must not query MySQL again.
		writeLines(t, f, waitLine, 20)
		assert.Len(t, db.queries, 2)

		require.NoError(t, f.restore(ctx))
		assert.Equal(t, "90.000000", db.value)
		assert.Equal(t, []string{
			"SELECT @@GLOBAL.innodb_max_dirty_pages_pct",
			"SET GLOBAL innodb_max_dirty_pages_pct=0",
			"SET GLOBAL innodb_max_dirty_pages_pct=90.000000",
		}, db.queries)

		// restore is idempotent.
		require.NoError(t, f.restore(ctx))
		assert.Len(t, db.queries, 3)
	})

	t.Run("handles lines split across writes", func(t *testing.T) {
		db := &fakeMySQL{value: "75.000000"}
		f := newCheckpointFlusher(logr.Discard(), db.exec)

		data := strings.Repeat(otherLine+waitLine, pageTrackingWaitThreshold)
		for i := 0; i < len(data); i += 7 {
			end := min(i+7, len(data))
			_, err := f.Write([]byte(data[i:end]))
			require.NoError(t, err)
		}
		assert.Equal(t, "0", db.value)

		require.NoError(t, f.restore(ctx))
		assert.Equal(t, "75.000000", db.value)
	})

	t.Run("incomplete line is not counted", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		f := newCheckpointFlusher(logr.Discard(), db.exec)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold-1)
		writeLines(t, f, strings.TrimSuffix(waitLine, "\n"), 1)
		assert.Empty(t, db.queries)
	})

	t.Run("does not change the variable if reading it fails", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000", getErr: errors.New("access denied")}
		f := newCheckpointFlusher(logr.Discard(), db.exec)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold+20)

		// A single attempt, no retries.
		assert.Equal(t, []string{"SELECT @@GLOBAL.innodb_max_dirty_pages_pct"}, db.queries)
		require.NoError(t, f.restore(ctx))
		assert.Len(t, db.queries, 1)
		assert.Equal(t, "90.000000", db.value)
	})

	t.Run("does not restore if setting the variable fails", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000", setErr: errors.New("access denied")}
		f := newCheckpointFlusher(logr.Discard(), db.exec)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold+20)
		assert.Len(t, db.queries, 2)

		require.NoError(t, f.restore(ctx))
		assert.Len(t, db.queries, 2)
	})

	t.Run("returns error if restoring fails", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		f := newCheckpointFlusher(logr.Discard(), db.exec)

		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		db.setErr = errors.New("connection refused")

		assert.Error(t, f.restore(ctx))
	})

	t.Run("does not force flushing after restore", func(t *testing.T) {
		db := &fakeMySQL{value: "90.000000"}
		f := newCheckpointFlusher(logr.Discard(), db.exec)

		require.NoError(t, f.restore(ctx))
		writeLines(t, f, waitLine, pageTrackingWaitThreshold)
		assert.Empty(t, db.queries)
	})
}
