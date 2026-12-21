package backup

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	xb "github.com/percona/percona-server-mysql-operator/pkg/xtrabackup"
)

const (
	pageTrackingFlag = "--page-tracking"

	// pageTrackingWaitMarker is logged by xtrabackup every second while it waits
	// for the InnoDB checkpoint LSN to reach the page tracking start LSN.
	pageTrackingWaitMarker = "pagetracking: Sleeping for 1 second, waiting for checkpoint lsn"

	// pageTrackingWaitThreshold is the number of wait messages (one per second)
	// after which dirty page flushing is forced. On a busy server the checkpoint
	// advances on its own within a few seconds, so flushing is forced only if it doesn't.
	pageTrackingWaitThreshold = 10

	maxDirtyPagesPctVar = "innodb_max_dirty_pages_pct"

	flusherQueryTimeout = 30 * time.Second
)

// usesPageTracking reports whether xtrabackup is run with --page-tracking.
func usesPageTracking(conf *xb.BackupConfig) bool {
	if conf == nil {
		return false
	}
	for _, arg := range conf.ContainerOptions.GetArgs().Xtrabackup {
		if arg == pageTrackingFlag || strings.HasPrefix(arg, pageTrackingFlag+"=") {
			return true
		}
	}
	return false
}

// mysqlExecFunc runs a query on the local MySQL instance and returns its output.
type mysqlExecFunc func(ctx context.Context, query string) (string, error)

// checkpointFlusher unblocks xtrabackup --page-tracking backups that wait for
// the checkpoint LSN to reach the page tracking start LSN.
//
// The checkpoint advances only when the oldest dirty pages are flushed. On a
// server with a light but constant write load (e.g. pt-heartbeat on the async
// primary) InnoDB is never idle and the dirty page ratio stays below
// innodb_max_dirty_pages_pct_lwm, so the page cleaner doesn't flush and
// xtrabackup waits indefinitely.
//
// checkpointFlusher receives xtrabackup's stderr and, once the wait lasts longer
// than the threshold, sets innodb_max_dirty_pages_pct to 0 to force flushing.
// The original value must be restored by calling restore() when xtrabackup exits.
type checkpointFlusher struct {
	log       logr.Logger
	exec      mysqlExecFunc
	threshold int

	mu       sync.Mutex
	buf      []byte
	waits    int
	engaged  bool
	failed   bool
	origPct  string
	restored bool
}

func newCheckpointFlusher(log logr.Logger, exec mysqlExecFunc) *checkpointFlusher {
	return &checkpointFlusher{
		log:       log.WithName("pagetracking"),
		exec:      exec,
		threshold: pageTrackingWaitThreshold,
	}
}

// Write implements io.Writer for xtrabackup's stderr.
// It never returns an error so it doesn't interrupt the log stream.
func (f *checkpointFlusher) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.buf = append(f.buf, p...)
	for {
		i := bytes.IndexByte(f.buf, '\n')
		if i < 0 {
			break
		}
		f.observe(string(f.buf[:i]))
		f.buf = f.buf[i+1:]
	}
	return len(p), nil
}

func (f *checkpointFlusher) observe(line string) {
	if !strings.Contains(line, pageTrackingWaitMarker) {
		return
	}
	f.waits++
	if f.engaged || f.failed || f.restored || f.waits < f.threshold {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), flusherQueryTimeout)
	defer cancel()

	orig, err := f.exec(ctx, "SELECT @@GLOBAL."+maxDirtyPagesPctVar)
	if err != nil {
		f.failed = true
		f.log.Error(err, "failed to get current value", "variable", maxDirtyPagesPctVar)
		return
	}
	orig = strings.TrimSpace(orig)
	if orig == "" {
		f.failed = true
		f.log.Error(errors.New("empty value"), "failed to get current value", "variable", maxDirtyPagesPctVar)
		return
	}

	f.log.Info("Checkpoint doesn't advance, forcing dirty pages flush",
		"waitSeconds", f.waits, "variable", maxDirtyPagesPctVar, "originalValue", orig)

	if _, err := f.exec(ctx, "SET GLOBAL "+maxDirtyPagesPctVar+"=0"); err != nil {
		f.failed = true
		f.log.Error(err, "failed to force dirty pages flush", "variable", maxDirtyPagesPctVar)
		return
	}
	f.origPct = orig
	f.engaged = true
}

// restore sets innodb_max_dirty_pages_pct back to its original value if it was changed.
// After restore is called, the flusher no longer changes the variable.
func (f *checkpointFlusher) restore(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if !f.engaged || f.restored {
		f.restored = true
		return nil
	}
	if _, err := f.exec(ctx, "SET GLOBAL "+maxDirtyPagesPctVar+"="+f.origPct); err != nil {
		return errors.Wrapf(err, "restore %s to %s", maxDirtyPagesPctVar, f.origPct)
	}
	f.restored = true
	f.log.Info("Restored dirty pages flushing setting", "variable", maxDirtyPagesPctVar, "value", f.origPct)
	return nil
}

// execMySQL runs a query on the local MySQL instance as the xtrabackup user.
// The output contains neither column names nor table formatting.
func execMySQL(ctx context.Context, query string) (string, error) {
	pass, err := getSecret(apiv1.UserXtraBackup)
	if err != nil {
		return "", errors.Wrap(err, "get password")
	}

	cmd := exec.CommandContext(ctx, "mysql", "-u", string(apiv1.UserXtraBackup), "-p", "-N", "-B", "-e", query)
	cmd.Stdin = strings.NewReader(pass + "\n")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", errors.Wrapf(err, "run %q: %s", query, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
