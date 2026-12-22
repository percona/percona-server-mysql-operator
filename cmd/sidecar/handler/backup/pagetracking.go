package backup

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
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

	// flushRecoveryInterval is the delay between attempts to restore the original
	// value left by an interrupted backup, e.g. while MySQL is not reachable yet.
	flushRecoveryInterval = 10 * time.Second
)

// defaultFlushStateFile keeps the original innodb_max_dirty_pages_pct value while
// flushing is forced. It is on the backup logs emptyDir volume, which is writable
// even with a read-only root filesystem and survives sidecar container restarts.
// The name doesn't end with .log, so it is not picked up by the log collector.
var defaultFlushStateFile = filepath.Join(mysql.BackupLogDir, "."+maxDirtyPagesPctVar+".orig")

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
// The original value is saved to stateFile before the change and must be
// restored by calling restore() when xtrabackup exits. If the sidecar is
// interrupted before that, recoverForcedFlushing restores it from stateFile.
type checkpointFlusher struct {
	log       logr.Logger
	exec      mysqlExecFunc
	stateFile string
	threshold int

	mu       sync.Mutex
	buf      []byte
	waits    int
	engaged  bool
	failed   bool
	origPct  string
	restored bool
}

func newCheckpointFlusher(log logr.Logger, exec mysqlExecFunc, stateFile string) *checkpointFlusher {
	return &checkpointFlusher{
		log:       log.WithName("pagetracking"),
		exec:      exec,
		stateFile: stateFile,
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

	orig, err := f.saveOriginalValue(ctx)
	if err != nil {
		f.failed = true
		f.log.Error(err, "failed to save the original value, not forcing dirty pages flush", "variable", maxDirtyPagesPctVar)
		return
	}

	// From here on the original value is saved, so the variable is always restored:
	// by restore() or, if the sidecar is interrupted, by recoverForcedFlushing.
	f.origPct = orig
	f.engaged = true

	f.log.Info("Checkpoint doesn't advance, forcing dirty pages flush",
		"waitSeconds", f.waits, "variable", maxDirtyPagesPctVar, "originalValue", orig)

	if _, err := f.exec(ctx, "SET GLOBAL "+maxDirtyPagesPctVar+"=0"); err != nil {
		// The statement may still have been applied (e.g. the connection dropped
		// after it), so restore() still sets the original value back.
		f.failed = true
		f.log.Error(err, "failed to force dirty pages flush", "variable", maxDirtyPagesPctVar)
	}
}

// saveOriginalValue returns the value innodb_max_dirty_pages_pct must be restored to
// and makes sure it is saved to the state file.
// If the state file already exists, a previous change wasn't restored yet: the
// file contains the original value, while the current value may still be 0.
func (f *checkpointFlusher) saveOriginalValue(ctx context.Context) (string, error) {
	pending, err := readStateFile(f.stateFile)
	if err != nil {
		return "", errors.Wrap(err, "read state file")
	}
	if pending != "" {
		return pending, nil
	}

	out, err := f.exec(ctx, "SELECT @@GLOBAL."+maxDirtyPagesPctVar)
	if err != nil {
		return "", errors.Wrap(err, "get current value")
	}
	orig := strings.TrimSpace(out)
	if err := validatePct(orig); err != nil {
		return "", errors.Wrap(err, "get current value")
	}

	if err := writeStateFile(f.stateFile, orig); err != nil {
		return "", errors.Wrap(err, "write state file")
	}
	return orig, nil
}

// restore sets innodb_max_dirty_pages_pct back to its original value if it was changed
// and removes the state file. After restore is called, the flusher no longer changes
// the variable. If restore fails, the state file is kept for recoverForcedFlushing.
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

	if err := removeStateFile(f.stateFile); err != nil {
		// The value is restored. A leftover file only makes recovery set the same value again.
		f.log.Error(err, "failed to remove state file", "file", f.stateFile)
	}
	return nil
}

// recoverForcedFlushing restores innodb_max_dirty_pages_pct from the state file left by
// a backup that was interrupted while flushing was forced, and removes the file.
// It does nothing if the file doesn't exist.
func recoverForcedFlushing(ctx context.Context, log logr.Logger, exec mysqlExecFunc, stateFile string) error {
	orig, err := readStateFile(stateFile)
	if err != nil {
		if errors.Is(err, errInvalidStateFile) {
			log.Error(err, "removing invalid state file", "file", stateFile)
			return removeStateFile(stateFile)
		}
		return errors.Wrap(err, "read state file")
	}
	if orig == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, flusherQueryTimeout)
	defer cancel()

	if _, err := exec(ctx, "SET GLOBAL "+maxDirtyPagesPctVar+"="+orig); err != nil {
		return errors.Wrapf(err, "restore %s to %s", maxDirtyPagesPctVar, orig)
	}
	log.Info("Restored dirty pages flushing setting left by an interrupted backup",
		"variable", maxDirtyPagesPctVar, "value", orig)

	return removeStateFile(stateFile)
}

// startFlushRecovery restores innodb_max_dirty_pages_pct in the background if the
// state file left by an interrupted backup exists. It retries until the value is
// restored or the file is removed (e.g. by a backup that restored it). Recovery runs
// under the backup lock, so it never interferes with a running backup's flusher.
// At most one recovery runs at a time.
func (h *Handler) startFlushRecovery() {
	if _, err := os.Stat(h.flushStateFile); os.IsNotExist(err) {
		return
	}
	if !h.flushRecoveryRunning.CompareAndSwap(false, true) {
		return
	}

	log := logf.Log.WithName("sidecar").WithName("pagetracking recovery")

	go func() {
		defer h.flushRecoveryRunning.Store(false)

		for {
			if _, err := os.Stat(h.flushStateFile); os.IsNotExist(err) {
				return
			}

			if h.status.tryRunBackup() {
				err := recoverForcedFlushing(context.Background(), log, h.mysqlExecFunc, h.flushStateFile)
				h.status.doneBackup()
				if err == nil {
					return
				}
				log.Error(err, "failed to restore dirty pages flushing setting left by an interrupted backup, will retry",
					"retryIn", flushRecoveryInterval)
			}

			time.Sleep(flushRecoveryInterval)
		}
	}()
}

var errInvalidStateFile = errors.New("invalid state file")

// readStateFile returns the value saved in the state file or an empty string if it doesn't exist.
func readStateFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	value := strings.TrimSpace(string(data))
	// The value is used in a SET statement, so only a number is accepted.
	if err := validatePct(value); err != nil {
		return "", errors.Wrapf(errInvalidStateFile, "%s: %v", path, err)
	}
	return value, nil
}

// writeStateFile writes the value atomically, so an interrupted write never leaves a partial file.
func writeStateFile(path, value string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck

	if _, err := tmp.WriteString(value + "\n"); err != nil {
		tmp.Close() //nolint:errcheck
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close() //nolint:errcheck
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func removeStateFile(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func validatePct(value string) error {
	pct, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return errors.Errorf("%q is not a number", value)
	}
	if pct < 0 || pct > 100 {
		return errors.Errorf("%q is out of range [0, 100]", value)
	}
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
