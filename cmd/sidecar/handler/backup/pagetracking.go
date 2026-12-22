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
)

const (
	// pageTrackingWaitMarker is logged by xtrabackup every second while it waits
	// for the InnoDB checkpoint LSN to reach the page tracking start LSN.
	pageTrackingWaitMarker = "pagetracking: Sleeping for 1 second, waiting for checkpoint lsn"

	// pageTrackingWaitThreshold is the number of wait messages (one per second)
	// after which dirty page flushing is forced. On a busy server the checkpoint
	// advances on its own within a few seconds, so flushing is forced only if it doesn't.
	pageTrackingWaitThreshold = 10

	maxDirtyPagesPctVar = "innodb_max_dirty_pages_pct"

	// maxDirtyPagesPctLwmVar is lowered by MySQL together with innodb_max_dirty_pages_pct
	// if the latter is set below it, so its original value must be restored too.
	maxDirtyPagesPctLwmVar = "innodb_max_dirty_pages_pct_lwm"

	flusherQueryTimeout = 30 * time.Second

	// flushRecoveryInterval is the delay between attempts to restore the original
	// values left by an interrupted backup, e.g. while MySQL is not reachable yet.
	flushRecoveryInterval = 10 * time.Second
)

// defaultFlushStateFile keeps the original innodb_max_dirty_pages_pct and
// innodb_max_dirty_pages_pct_lwm values while flushing is forced.
// It is on the backup logs emptyDir volume, which is writable
// even with a read-only root filesystem and survives sidecar container restarts.
// The name doesn't end with .log, so it is not picked up by the log collector.
var defaultFlushStateFile = filepath.Join(mysql.BackupLogDir, "."+maxDirtyPagesPctVar+".orig")

// mysqlExecFunc runs a query on the local MySQL instance and returns its output.
type mysqlExecFunc func(ctx context.Context, query string) (string, error)

// flushSettings are the original values of the variables changed by forcing flushing.
// Setting innodb_max_dirty_pages_pct to 0 also lowers innodb_max_dirty_pages_pct_lwm
// to 0, so both must be restored.
type flushSettings struct {
	maxPct string
	lwm    string
}

// selectFlushSettingsQuery returns both values separated by a tab (mysql -N -B output).
const selectFlushSettingsQuery = "SELECT @@GLOBAL." + maxDirtyPagesPctVar + ", @@GLOBAL." + maxDirtyPagesPctLwmVar

func (s flushSettings) validate() error {
	if err := validatePct(s.maxPct); err != nil {
		return errors.Wrap(err, maxDirtyPagesPctVar)
	}
	if err := validatePct(s.lwm); err != nil {
		return errors.Wrap(err, maxDirtyPagesPctLwmVar)
	}
	return nil
}

// restoreQuery sets both variables in a single statement. MySQL applies the assignments
// in order, and innodb_max_dirty_pages_pct goes first: innodb_max_dirty_pages_pct_lwm
// can't be set higher than the current innodb_max_dirty_pages_pct.
func (s flushSettings) restoreQuery() string {
	return "SET GLOBAL " + maxDirtyPagesPctVar + "=" + s.maxPct +
		", GLOBAL " + maxDirtyPagesPctLwmVar + "=" + s.lwm
}

func (s flushSettings) logValues() []any {
	return []any{maxDirtyPagesPctVar, s.maxPct, maxDirtyPagesPctLwmVar, s.lwm}
}

// parseFlushSettings parses the output of selectFlushSettingsQuery.
func parseFlushSettings(out string) (flushSettings, error) {
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return flushSettings{}, errors.Errorf("unexpected output %q", out)
	}
	s := flushSettings{maxPct: fields[0], lwm: fields[1]}
	if err := s.validate(); err != nil {
		return flushSettings{}, err
	}
	return s, nil
}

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
// than the threshold, sets innodb_max_dirty_pages_pct to 0 to force flushing
// (MySQL also lowers innodb_max_dirty_pages_pct_lwm to 0).
// The original values are saved to stateFile before the change and must be
// restored by calling restore() when xtrabackup exits. If the sidecar is
// interrupted before that, recoverForcedFlushing restores them from stateFile.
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
	orig     flushSettings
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

	orig, err := f.saveOriginalValues(ctx)
	if err != nil {
		f.failed = true
		f.log.Error(err, "failed to save the original values, not forcing dirty pages flush")
		return
	}

	// From here on the original values are saved, so the variables are always restored:
	// by restore() or, if the sidecar is interrupted, by recoverForcedFlushing.
	f.orig = orig
	f.engaged = true

	f.log.Info("Checkpoint doesn't advance, forcing dirty pages flush",
		append([]any{"waitSeconds", f.waits, "setting", maxDirtyPagesPctVar + "=0", "originalValues"}, orig.logValues()...)...)

	if _, err := f.exec(ctx, "SET GLOBAL "+maxDirtyPagesPctVar+"=0"); err != nil {
		// The statement may still have been applied (e.g. the connection dropped
		// after it), so restore() still sets the original values back.
		f.failed = true
		f.log.Error(err, "failed to force dirty pages flush", "variable", maxDirtyPagesPctVar)
	}
}

// saveOriginalValues returns the values innodb_max_dirty_pages_pct and
// innodb_max_dirty_pages_pct_lwm must be restored to and makes sure they are saved
// to the state file.
// If the state file already exists, a previous change wasn't restored yet: the
// file contains the original values, while the current values may still be 0.
func (f *checkpointFlusher) saveOriginalValues(ctx context.Context) (flushSettings, error) {
	pending, err := readStateFile(f.stateFile)
	if err != nil {
		return flushSettings{}, errors.Wrap(err, "read state file")
	}
	if pending != nil {
		return *pending, nil
	}

	out, err := f.exec(ctx, selectFlushSettingsQuery)
	if err != nil {
		return flushSettings{}, errors.Wrap(err, "get current values")
	}
	orig, err := parseFlushSettings(out)
	if err != nil {
		return flushSettings{}, errors.Wrap(err, "get current values")
	}

	if err := writeStateFile(f.stateFile, orig); err != nil {
		return flushSettings{}, errors.Wrap(err, "write state file")
	}
	return orig, nil
}

// restore sets innodb_max_dirty_pages_pct and innodb_max_dirty_pages_pct_lwm back to
// their original values if they were changed and removes the state file. After restore
// is called, the flusher no longer changes the variables. If restore fails, the state
// file is kept for recoverForcedFlushing.
func (f *checkpointFlusher) restore(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if !f.engaged || f.restored {
		f.restored = true
		return nil
	}
	if _, err := f.exec(ctx, f.orig.restoreQuery()); err != nil {
		return errors.Wrap(err, "restore dirty pages flushing settings")
	}
	f.restored = true
	f.log.Info("Restored dirty pages flushing settings", f.orig.logValues()...)

	if err := removeStateFile(f.stateFile); err != nil {
		// The values are restored. A leftover file only makes recovery set the same values again.
		f.log.Error(err, "failed to remove state file", "file", f.stateFile)
	}
	return nil
}

// recoverForcedFlushing restores innodb_max_dirty_pages_pct and innodb_max_dirty_pages_pct_lwm
// from the state file left by a backup that was interrupted while flushing was forced,
// and removes the file. It does nothing if the file doesn't exist.
func recoverForcedFlushing(ctx context.Context, log logr.Logger, exec mysqlExecFunc, stateFile string) error {
	orig, err := readStateFile(stateFile)
	if err != nil {
		if errors.Is(err, errInvalidStateFile) {
			log.Error(err, "removing invalid state file", "file", stateFile)
			return removeStateFile(stateFile)
		}
		return errors.Wrap(err, "read state file")
	}
	if orig == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, flusherQueryTimeout)
	defer cancel()

	if _, err := exec(ctx, orig.restoreQuery()); err != nil {
		return errors.Wrap(err, "restore dirty pages flushing settings")
	}
	log.Info("Restored dirty pages flushing settings left by an interrupted backup", orig.logValues()...)

	return removeStateFile(stateFile)
}

// startFlushRecovery restores the dirty pages flushing settings in the background if the
// state file left by an interrupted backup exists. It retries until the values are
// restored or the file is removed (e.g. by a backup that restored them). Recovery runs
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
				log.Error(err, "failed to restore dirty pages flushing settings left by an interrupted backup, will retry",
					"retryIn", flushRecoveryInterval)
			}

			time.Sleep(flushRecoveryInterval)
		}
	}()
}

var errInvalidStateFile = errors.New("invalid state file")

// readStateFile returns the values saved in the state file or nil if it doesn't exist.
// The file has the same format as the output of selectFlushSettingsQuery:
// innodb_max_dirty_pages_pct and innodb_max_dirty_pages_pct_lwm separated by whitespace.
func readStateFile(path string) (*flushSettings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	// The values are used in a SET statement, so only numbers are accepted.
	s, err := parseFlushSettings(string(data))
	if err != nil {
		return nil, errors.Wrapf(errInvalidStateFile, "%s: %v", path, err)
	}
	return &s, nil
}

// writeStateFile writes the values atomically, so an interrupted write never leaves a partial file.
func writeStateFile(path string, s flushSettings) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck

	if _, err := tmp.WriteString(s.maxPct + "\t" + s.lwm + "\n"); err != nil {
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
