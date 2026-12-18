package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/cmd/bootstrap/utils"
	"github.com/percona/percona-server-mysql-operator/cmd/internal/db"
	"github.com/percona/percona-server-mysql-operator/cmd/internal/failover"
	"github.com/percona/percona-server-mysql-operator/cmd/sidecar/handler"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

const (
	// stagingMarker marks the staging directory as this job's own. Emptying the
	// directory is a recursive delete, so one without the marker is one we did not
	// create and must not touch.
	stagingMarker = ".failover-staging"
	sourceLogsDir = "/var/lib/mysql/source-logs"

	// logFileName is shared by every attempt: the lock keeps them from
	// writing it at the same time
	logFileName = "failover.log"
)

const (
	relayLogApplyPoll = time.Second
	sidecarPoll       = 500 * time.Millisecond

	// sidecarDialTimeout bounds one attempt to reach the source's sidecar. A
	// deleted pod's IP drops the connection rather than refusing it, and the
	// system's own timeout would spend most of the stall bound on one attempt.
	sidecarDialTimeout = 5 * time.Second
	jobTimeout         = time.Hour

	// sourceStallTimeout is how long the source may go without sending
	// anything. It is a bound on silence, not on the transfer: the job's
	// deadline covers the transfer, and a bound on it would be a cap on how
	// much can be stranded.
	sourceStallTimeout = 2 * time.Minute

	// drainHeartbeat is how often the drain logs while nothing changes. The
	// hook runs this job over an exec stream, which the kubelet closes once
	// it is idle for long enough.
	drainHeartbeat = time.Minute

	// applierRestartTimeout bounds starting the applier again after a failed
	// attempt, which runs once the attempt's own deadline may have passed
	applierRestartTimeout = 10 * time.Second
)

var errRelayApplyTimeout = fmt.Errorf("timeout while waiting for relay log apply")

var errSpliceNotRolledBack = errors.New("the relay log keeps a partial splice")

var binlogMagic = []byte{0xfe, 'b', 'i', 'n'}

type database interface {
	replicaStatuser

	StopReplication(ctx context.Context) error
	ResetReplication(ctx context.Context) error
	FlushRelayLogs(ctx context.Context) error
	GetSourceLogPos(ctx context.Context) (db.ReplicaPosition, error)
	RelayLogPaths(ctx context.Context) (string, string, error)
	StartSQLThread(ctx context.Context) error
	StartIOThread(ctx context.Context) error
	StartReplicaThreads(ctx context.Context) error
	GetGTIDExecuted(ctx context.Context) (string, error)
	GTIDSubtract(ctx context.Context, set, other string) (string, error)
	Close() error
}

var _ database = (*db.DB)(nil)

type failoverConfig struct {
	newDatabase    func(ctx context.Context) (database, error)
	newSourceDB    func(ctx context.Context, host string) (sourceDatabase, error)
	sourceURL      func(host string) string
	sourcePassword func() (string, error)
	source         string
	sourceUUID     string
	stagingDir     string
	logDir         string
	lockPath       string
	wait           bool
	probe          bool
	clear          bool
	startReceiver  bool
	applyPoll      time.Duration
	stallTimeout   time.Duration
	sourcePoll     time.Duration
	sourceTimeout  time.Duration
	receiverWait   time.Duration
}

type flags struct {
	source        string
	sourceUUID    string
	stagingDir    string
	wait          bool
	probe         bool
	clear         bool
	startReceiver bool
	stallTimeout  time.Duration
	timeout       time.Duration
}

func parseFlags() flags {
	f := flags{}
	flag.StringVar(&f.source, "source", "", "Server to fetch the missing binary logs from.")
	flag.StringVar(&f.sourceUUID, "source-uuid", "", "server_uuid of the server that failed. Fetching from a source that reports another one fails. Empty skips the check.")
	flag.StringVar(&f.stagingDir, "staging-dir", sourceLogsDir, "Directory the fetched binary logs are staged in. Its contents are wiped first, so it must be empty or a directory an earlier run created.")
	flag.BoolVar(&f.wait, "wait", true, "Wait for the applier to work through the fetched logs. With -wait=false the job returns as soon as the SQL thread is started.")
	flag.BoolVar(&f.clear, "clear-source", false, "Only drop the replication channel a promotion left behind on this server. Nothing is fetched and -source is not read.")
	flag.BoolVar(&f.startReceiver, "start-receiver", false, "Only start a receiver that replicates from -source and gave up retrying while it was down. Nothing is fetched.")
	flag.BoolVar(&f.probe, "probe", false, "Only check whether the source is back and holds everything this replica does, standing down if so. Nothing is fetched.")
	flag.DurationVar(&f.stallTimeout, "stall-timeout", sourceStallTimeout, "How long the source may go without sending anything: its sidecar not listening yet, the headers, or the next bytes of the body. The fetch as a whole is bounded by -timeout.")
	flag.DurationVar(&f.timeout, "timeout", jobTimeout, "How long the whole job may take, fetching the logs from the source and waiting for the applier included. Zero or less means no limit.")
	flag.Parse()

	return f
}

func config(f flags) failoverConfig {
	return failoverConfig{
		newDatabase:    func(ctx context.Context) (database, error) { return connectToDB(ctx) },
		newSourceDB:    func(ctx context.Context, host string) (sourceDatabase, error) { return connectTo(ctx, host) },
		sourceURL:      sourceStreamURL,
		sourcePassword: func() (string, error) { return utils.GetSecret(apiv1.UserOperator) },
		source:         f.source,
		sourceUUID:     f.sourceUUID,
		stagingDir:     f.stagingDir,
		logDir:         mysql.DataMountPath,
		lockPath:       failover.LockPath,
		wait:           f.wait,
		probe:          f.probe,
		clear:          f.clear,
		startReceiver:  f.startReceiver,
		applyPoll:      relayLogApplyPoll,
		stallTimeout:   f.stallTimeout,
		sourcePoll:     sourceProbePoll,
		sourceTimeout:  sourceProbeTimeout,
		receiverWait:   receiverWait,
	}
}

func main() {
	flags := parseFlags()

	// UTC with microseconds, so the attempts in failover.log line up with
	// orchestrator's own log
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds | log.LUTC)

	// Nothing else bounds the fetch, and the job runs from a failover hook that
	// holds up the promotion for as long as it takes.
	ctx := context.Background()
	if flags.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, flags.timeout)
		defer cancel()
	}

	if err := run(ctx, config(flags)); err != nil {
		if errors.Is(err, errSourceRecovered) {
			fmt.Println(failover.ResultSourceRecovered)
		}

		// run has logged the error already.
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg failoverConfig) (err error) {
	// The error is logged here rather so that it lands in the log file too
	closeLog := func() {}
	defer func() {
		if err != nil {
			log.Printf("ERROR: %v", err)
		}
		closeLog()
	}()

	if cfg.clear {
		return clearSource(ctx, cfg)
	}
	if cfg.startReceiver {
		return startReceiver(ctx, cfg)
	}

	// Read the input before touching replication: failing after STOP REPLICA
	// would leave the replica stopped for nothing.
	host, err := sourceHost(cfg.source)
	if err != nil {
		return err
	}
	if cfg.stallTimeout <= 0 {
		return fmt.Errorf("-stall-timeout must be positive, got %s", cfg.stallTimeout)
	}

	stagingDir, err := stagingPath(cfg.stagingDir)
	if err != nil {
		return err
	}
	if err := checkStagingDir(stagingDir); err != nil {
		return err
	}
	password, err := cfg.sourcePassword()
	if err != nil {
		return fmt.Errorf("get %s password: %w", apiv1.UserOperator, err)
	}

	lock, err := failover.Lock(cfg.lockPath)
	if err != nil {
		return err
	}
	defer lock.Close() //nolint:errcheck

	logFile := filepath.Join(cfg.logDir, logFileName)

	if f, err := os.OpenFile(logFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0666); err != nil {
		log.Printf("WARNING: keeping the log on stderr only: %v", err)
	} else {
		log.SetOutput(io.MultiWriter(os.Stderr, f))
		closeLog = func() {
			log.SetOutput(os.Stderr)
			f.Close() //nolint:errcheck
		}
	}

	log.Printf("=== Attempt started at %s (pid %d): %s", time.Now().UTC().Format(time.RFC3339Nano), os.Getpid(), strings.Join(os.Args, " "))
	log.Printf("Fetching binary logs from %s", host)

	d, err := cfg.newDatabase(ctx)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	log.Printf("Connected to DB")

	defer func() {
		if err := d.Close(); err != nil {
			log.Printf("ERROR: failed to close database connection: %v", err)
		}
	}()

	status, err := d.ShowReplicaStatus(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			log.Printf("Not a replica, nothing to apply")
			removeSpliceState(filepath.Join(cfg.logDir, spliceStateFile))
			return nil
		}

		return fmt.Errorf("show replica status: %w", err)
	}

	// Nothing has been touched yet, so a source that is already back costs us
	// only the probe.
	watch := newSourceWatch(cfg, d, status["Source_Host"])
	if watch.confirmed(ctx) {
		if status["Replica_IO_Running"] == "Yes" && status["Replica_SQL_Running"] == "Yes" {
			return errSourceRecovered
		}

		// an attempt that failed after its STOP REPLICA left the receiver down,
		// and the applier too if its splice could not be rolled back
		return watch.standDown(ctx)
	}

	if cfg.probe {
		log.Printf("Source %s is not back, nothing to stand down for", host)
		return nil
	}

	if err := d.StopReplication(ctx); err != nil {
		return fmt.Errorf("stop replica: %w", err)
	}
	log.Printf("Stopped replication")

	applierStartAttempted := false
	defer func() {
		if err != nil && !applierStartAttempted && !errors.Is(err, errSpliceNotRolledBack) {
			restartApplier(ctx, d)
		}
	}()

	if err := d.FlushRelayLogs(ctx); err != nil {
		return fmt.Errorf("flush relay logs: %w", err)
	}
	log.Printf("Flushed relay logs")

	positions, err := d.GetSourceLogPos(ctx)
	if err != nil {
		return fmt.Errorf("get replica positions: %w", err)
	}
	log.Printf("Replica positions: SourceHost=%s SourceUUID=%s SourceLog=%s SourcePos=%d RelayLog=%s RelayLogPos=%d GTIDExecuted=%s",
		positions.SourceHost, positions.SourceUUID, positions.SourceLog, positions.SourcePos, positions.RelayLog, positions.RelayPos, positions.GTIDExecuted)

	relayLogBasename, relayLogIndex, err := d.RelayLogPaths(ctx)
	if err != nil {
		return fmt.Errorf("get relay log paths: %w", err)
	}
	log.Printf("Relay log paths: basename=%s index=%s", relayLogBasename, relayLogIndex)

	relayLogs, err := readRelayIndex(relayLogIndex, filepath.Dir(relayLogBasename))
	if err != nil {
		return fmt.Errorf("read relay log index: %w", err)
	}
	log.Printf("Relay index lists %d relay log(s)", len(relayLogs))

	statePath := filepath.Join(cfg.logDir, spliceStateFile)
	state, err := loadSpliceState(statePath)
	if err != nil {
		log.Printf("WARNING: ignoring the record of an earlier splice: %v", err)
	}

	// a stand-down leaves the receiver where the last splice found it, so an
	// unchanged position means that splice is still in the relay logs
	at := sourceCoord{File: positions.SourceLog, Pos: positions.SourcePos}
	fetchFrom := at
	resumed := false
	switch {
	case state == nil:
	case !state.resumes(positions.SourceHost, positions.SourceUUID, at):
		log.Printf("Dropping the record of a splice from %s (%s) at %s: the receiver has moved or the source changed since",
			state.SourceHost, state.SourceUUID, state.Start)
		removeSpliceState(statePath)
	case !state.delivered(relayLogs, positions.GTIDExecuted):
		log.Printf("Dropping the record of a splice from %s at %s: %s is gone and %q is not all applied",
			state.SourceHost, state.Start, state.RelayLog, state.GTIDs)
		removeSpliceState(statePath)
	default:
		resumed = true
		log.Printf("Resuming after the splice of an earlier attempt: %s -> %s", state.Start, state.End)
		fetchFrom = state.End
	}

	// the recorded end is a transaction boundary, so an orphan there means the
	// record is wrong and nothing may be dropped
	var incomplete *incompleteTx
	var dropOrphan bool
	if !resumed {
		// failing to find it fails the attempt only if the fetched logs start inside a transaction
		incomplete, err = trailingIncompleteTx(relayLogs, positions.RelayLog, positions.SourcePos)
		if err != nil {
			log.Printf("WARNING: not waiting for a transaction the relay log may end inside: %v", err)
		}
		// without knowing what the relay logs end inside, a fetched head with no GTID
		// event might be the only copy of that transaction's rest
		dropOrphan = err == nil
		if incomplete != nil {
			log.Printf("Relay log ends inside transaction %s after %d of its %d bytes", incomplete, incomplete.received, incomplete.txLen)
		}
	}

	sourceLogs, err := fetchLogsFromSource(ctx, stagingDir, cfg.sourceURL(host), password, cfg.sourceUUID, fetchFrom.File, fetchFrom.Pos, cfg.stallTimeout)
	if err != nil {
		if resumed && errors.Is(err, errFetchRefused) {
			// a wrong record would fail every retry the same way
			removeSpliceState(statePath)
		}
		return fmt.Errorf("fetch logs from source: %w", err)
	}
	log.Printf("Fetched %d binary log(s) from source", len(sourceLogs))

	// with no closed relay log, updateRelayLogs refuses whatever the source sent,
	// so leave the fetched logs as they came
	var fetchedGTIDs string
	var dropped int64
	if _, err := relayLogs.lastClosed(); err != nil {
		log.Printf("WARNING: not checking the fetched logs: %v", err)
	} else {
		fetchedGTIDs, dropped, err = trimSourceLogs(sourceLogs, incomplete, dropOrphan)
		if err != nil {
			if resumed && errors.Is(err, errOrphanTail) {
				// a wrong record would fail every retry the same way
				removeSpliceState(statePath)
			}
			return fmt.Errorf("check fetched logs: %w", err)
		}
		log.Printf("Fetched logs carry GTIDs %q", fetchedGTIDs)
	}

	// the applier takes source coordinates from Rotate events, so without one the
	// first segment would count on from whatever log it was on before
	startAt := sourceCoord{File: fetchFrom.File, Pos: fetchFrom.Pos + uint64(dropped)}
	var first *sourceCoord
	if incomplete == nil && len(sourceLogs) > 0 {
		if fi, err := os.Stat(sourceLogs[0]); err == nil && fi.Size() > 0 {
			first = &startAt
		}
	}

	relayLog, err := updateRelayLogs(sourceLogs, first, positions.RelayLog, relayLogs)
	if err != nil {
		return fmt.Errorf("update relay logs: %w", err)
	}

	// what the earlier splice relayed may not be applied yet
	waitGTIDs := fetchedGTIDs
	if resumed {
		waitGTIDs = joinGTIDSets(state.GTIDs, fetchedGTIDs)
	}

	if n, err := pendingBytes(sourceLogs); err == nil && n > 0 {
		recordSplice(statePath, spliceState{SourceHost: positions.SourceHost, SourceUUID: positions.SourceUUID, Start: at, GTIDs: waitGTIDs, RelayLog: filepath.Base(relayLog)}, startAt, sourceLogs)
	}

	applierStartAttempted = true
	if err := d.StartSQLThread(ctx); err != nil {
		return fmt.Errorf("start SQL_THREAD: %w", err)
	}
	log.Printf("Started SQL_THREAD")

	if !cfg.wait {
		log.Printf("Leaving the applier to work through %s on its own", filepath.Base(relayLog))
		removeStagingDir(stagingDir)
		return nil
	}

	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()

	if err := waitForRelayLogsApplied(ctx, d, watchSource(watchCtx, watch), waitGTIDs, cfg.applyPoll); err != nil {
		if errors.Is(err, errSourceRecovered) {
			removeStagingDir(stagingDir)
			return watch.standDown(ctx)
		}

		return fmt.Errorf("apply relay logs: %w", err)
	}

	removeStagingDir(stagingDir)
	log.Println("DONE.")

	return nil
}

// recordSplice saves where the splice ended; failing to only costs a retry the
// refetch, so it is no reason to give up the failover
func recordSplice(path string, s spliceState, startAt sourceCoord, sourceLogs []string) {
	var err error
	s.End, err = spliceEnd(sourceLogs, startAt)
	if err == nil {
		err = saveSpliceState(path, s)
	}
	if err != nil {
		log.Printf("WARNING: not recording the splice in %s: %v", path, err)
		return
	}

	log.Printf("Recorded the splice %s -> %s into %s", s.Start, s.End, s.RelayLog)
}

// restartApplier starts the applier a failed attempt stopped
func restartApplier(ctx context.Context, d database) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), applierRestartTimeout)
	defer cancel()

	if err := d.StartSQLThread(ctx); err != nil {
		log.Printf("WARNING: failed to start the SQL_THREAD this attempt stopped: %v", err)
		return
	}

	log.Printf("Started the SQL_THREAD this attempt stopped")
}

func sourceHost(source string) (string, error) {
	host := strings.TrimSpace(source)
	if host == "" {
		return "", errors.New("-source is not set")
	}

	return host, nil
}

// stagingPath is where the binary logs fetched from the source are staged before
// they are spliced into the relay log. Its contents are deleted before every
// fetch, so a path that could hold anything mysqld owns is rejected outright.
func stagingPath(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", errors.New("-staging-dir is not set")
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("-staging-dir %s is not an absolute path", dir)
	}

	dir = filepath.Clean(dir)
	if dir == string(filepath.Separator) {
		return "", errors.New("-staging-dir must not be the filesystem root")
	}
	if dir == mysql.DataMountPath || strings.HasPrefix(mysql.DataMountPath, dir+string(filepath.Separator)) {
		return "", fmt.Errorf("-staging-dir %s holds the MySQL data directory %s", dir, mysql.DataMountPath)
	}

	return dir, nil
}

// checkStagingDir refuses a directory this job did not create.
func checkStagingDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read dir %s: %w", dir, err)
	}

	if len(entries) == 0 {
		return nil
	}
	for _, entry := range entries {
		if entry.Name() == stagingMarker {
			return nil
		}
	}

	return fmt.Errorf("%s has no %s marker: it is not a staging directory this job may wipe", dir, stagingMarker)
}

// prepareStagingDir empties the staging directory and marks it as this job's own.
func prepareStagingDir(dir string) error {
	if err := checkStagingDir(dir); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove dir %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}

	marker := filepath.Join(dir, stagingMarker)
	if err := os.WriteFile(marker, nil, 0644); err != nil {
		return fmt.Errorf("create %s: %w", marker, err)
	}

	return nil
}

// removeStagingDir drops the staged logs once they are spliced into the relay log
func removeStagingDir(dir string) {
	if err := checkStagingDir(dir); err != nil {
		log.Printf("WARNING: keeping the staged logs: %v", err)
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("WARNING: remove staged logs in %s: %v", dir, err)
		return
	}

	log.Printf("Removed the staged logs in %s", dir)
}

func sourceStreamURL(host string) string {
	return fmt.Sprintf("http://%s/failover/stream",
		net.JoinHostPort(host, strconv.Itoa(mysql.SidecarHTTPPort)))
}

func connectToDB(ctx context.Context) (*db.DB, error) {
	podHostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("get hostname: %w", err)
	}

	podIP, err := utils.GetPodIP(podHostname)
	if err != nil {
		return nil, fmt.Errorf("get pod IP: %w", err)
	}

	return connectTo(ctx, podIP)
}

func connectTo(ctx context.Context, host string) (*db.DB, error) {
	operatorPass, err := utils.GetSecret(apiv1.UserOperator)
	if err != nil {
		return nil, fmt.Errorf("get %s password: %w", apiv1.UserOperator, err)
	}

	return db.NewDatabase(ctx, db.DBParams{
		User: apiv1.UserOperator,
		Pass: operatorPass,
		Host: host,
	})
}

var errFetchStalled = errors.New("the source stopped sending")

// errSourceReprovisioned is the source answering from a datadir other than
// the one the failed primary wrote: the transactions stranded on it are gone
var errSourceReprovisioned = errors.New("the source is not the server that failed")

// errFetchRefused is the source saying it cannot stream from where it was asked to
var errFetchRefused = errors.New("the source refused the requested position")

// fetchLogsFromSource stages the binary logs the source streams into stagingDir
// and returns their paths in the order they arrived, which is rotation order.
// The fetch ends when the source goes silent for stall, whether it is the
// sidecar not listening yet, the headers or the body.
func fetchLogsFromSource(ctx context.Context, stagingDir, sourceURL, password, wantUUID, binlog string, position uint64, stall time.Duration) ([]string, error) {
	body, err := json.Marshal(handler.StreamConfig{BinaryLog: binlog, Position: int64(position)})
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	watchdog := time.AfterFunc(stall, func() { cancel(errFetchStalled) })
	defer watchdog.Stop()

	resp, err := postStream(ctx, sourceURL, password, body)
	if err != nil {
		return nil, fmt.Errorf("stream logs from source: %w", stalled(ctx, err, stall))
	}
	defer resp.Body.Close() //nolint:errcheck

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusNotFound:
		return nil, fmt.Errorf("%w: %s", errFetchRefused, resp.Status)
	default:
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}

	// a primary re-provisioned under the same name can hold a log of the same
	// name, whose unrelated content would pass for having nothing to add
	switch got := resp.Header.Get(handler.ServerUUIDHeader); {
	case wantUUID == "":
	case got == "":
		log.Printf("WARNING: the source does not report its server_uuid, not checking it is %s", wantUUID)
	case got != wantUUID:
		return nil, fmt.Errorf("%w: its server_uuid is %s, want %s", errSourceReprovisioned, got, wantUUID)
	}

	if err := prepareStagingDir(stagingDir); err != nil {
		return nil, err
	}

	logs := make([]string, 0)

	tr := tar.NewReader(&progressReader{r: resp.Body, progress: func() { watchdog.Reset(stall) }})

	copyBinlog := func(path string, hdr *tar.Header) error {
		out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode))
		if err != nil {
			return err
		}
		defer out.Close() //nolint:errcheck

		n, err := io.CopyN(out, tr, hdr.Size)
		if err != nil {
			return err
		}

		log.Printf("wrote %s (%d bytes)", path, n)

		return nil
	}

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, stalled(ctx, err, stall)
		}

		if hdr.Typeflag != tar.TypeReg {
			continue
		}

		name := filepath.Base(hdr.Name)
		target := filepath.Join(stagingDir, name)

		if err := copyBinlog(target, hdr); err != nil {
			return nil, stalled(ctx, err, stall)
		}

		logs = append(logs, target)
	}

	if len(logs) == 0 {
		return nil, errors.New("source streamed no binary logs")
	}

	return logs, nil
}

// postStream asks the source's sidecar for the stream, waiting for it to listen.
// Every attempt resolves the source again: a source whose pod was recreated
// comes back at another address.
func postStream(ctx context.Context, sourceURL, password string, body []byte) (*http.Response, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: sidecarDialTimeout}).DialContext
	client := &http.Client{Transport: transport}
	var dialErr error

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, sourceURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Add("Content-Type", "application/json")
		req.SetBasicAuth(string(apiv1.UserOperator), password)

		resp, err := client.Do(req)
		// the transport reports only the cancellation, not why we were still retrying
		if err != nil && ctx.Err() != nil && dialErr != nil {
			return nil, fmt.Errorf("%w, last dial error: %w", err, dialErr)
		}
		if !isDialError(err) {
			return resp, err
		}
		if dialErr == nil {
			log.Printf("Waiting for the source sidecar to listen: %v", err)
		}
		dialErr = err

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w, last attempt: %w", ctx.Err(), err)
		case <-time.After(sidecarPoll):
		}
	}
}

// isDialError reports whether the request never reached the sidecar: its pod
// is not resolvable yet, not listening yet, or gone from the address it had.
func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// stalled names the watchdog as the reason when it is. The transport only
// reports that its request was cancelled; the context carries why.
func stalled(ctx context.Context, err error, stall time.Duration) error {
	if errors.Is(context.Cause(ctx), errFetchStalled) {
		return fmt.Errorf("source sent nothing for %s: %w: %w", stall, errFetchStalled, err)
	}

	return err
}

// progressReader reports every read that returned something.
type progressReader struct {
	r        io.Reader
	progress func()
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.progress()
	}

	return n, err
}

// relayIndex holds the relay logs the index file lists, in the order mysqld rotated them.
type relayIndex []string

// readRelayIndex reads the relay log index as paths in relayDir.
func readRelayIndex(relayLogIndex, relayDir string) (relayIndex, error) {
	f, err := os.Open(relayLogIndex)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", relayLogIndex, err)
	}
	defer f.Close() //nolint:errcheck

	relayLogs := make(relayIndex, 0)

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		entry := strings.TrimSpace(scanner.Text())
		if entry == "" {
			continue
		}
		relayLogs = append(relayLogs, filepath.Join(relayDir, filepath.Base(entry)))
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", relayLogIndex, err)
	}

	return relayLogs, nil
}

// place is how far along the index relayLog sits, or -1 when the index does not list it.
func (r relayIndex) place(relayLog string) int {
	relayLog = strings.TrimSpace(relayLog)
	if relayLog == "" {
		return -1
	}

	name := filepath.Base(relayLog)
	for i, entry := range r {
		if filepath.Base(entry) == name {
			return i
		}
	}

	return -1
}

// lastClosed returns the newest relay log mysqld has already closed
func (r relayIndex) lastClosed() (string, error) {
	if len(r) < 2 {
		return "", fmt.Errorf("the index lists %d relay log(s), so no relay log is closed and none can be appended to", len(r))
	}

	return r[len(r)-2], nil
}

// consumeBinlogMagic consumes the binary log magic number a relay log may only
// carry at offset 0.
func consumeBinlogMagic(src io.Reader) error {
	magic := make([]byte, len(binlogMagic))
	if _, err := io.ReadFull(src, magic); err != nil {
		return fmt.Errorf("read magic number: %w", err)
	}
	if !bytes.Equal(magic, binlogMagic) {
		return fmt.Errorf("unexpected magic number %#x: not a binary log", magic)
	}

	return nil
}

// appendLog copies srcPath into dst, dropping the binary log magic number a relay
// log may only carry at offset 0.
func appendLog(dst io.Writer, srcPath string, stripMagic bool) (int64, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer src.Close() //nolint:errcheck

	if stripMagic {
		if err := consumeBinlogMagic(src); err != nil {
			return 0, err
		}
	}

	return io.Copy(dst, src)
}

// validateSourceLogs checks every log that must carry a magic number before a
// single byte reaches the relay log, so the splice cannot fail halfway through
// on input we could have rejected up front.
func validateSourceLogs(sourceLogs []string) error {
	for i, sourceLog := range sourceLogs {
		// The first log is the source's binary log cut at the position the replica
		// had already read, so it carries no magic number. Every later one is a
		// whole file and does.
		if i == 0 {
			continue
		}

		src, err := os.Open(sourceLog)
		if err != nil {
			return err
		}

		err = consumeBinlogMagic(src)
		src.Close() //nolint:errcheck

		if err != nil {
			return fmt.Errorf("check %s: %w", sourceLog, err)
		}
	}

	return nil
}

// pendingBytes is how much the source actually streamed. The source cuts the
// first log at the position the replica had already read, so a replica holding
// everything the source has gets that one log with nothing in it.
func pendingBytes(sourceLogs []string) (uint64, error) {
	var total uint64

	for _, sourceLog := range sourceLogs {
		fi, err := os.Stat(sourceLog)
		if err != nil {
			return 0, fmt.Errorf("stat %s: %w", sourceLog, err)
		}
		total += uint64(fi.Size())
	}

	return total, nil
}

// sourceCoord is a position in one of the source's binary logs
type sourceCoord struct {
	File string `json:"file"`
	Pos  uint64 `json:"pos"`
}

func (c sourceCoord) String() string {
	return fmt.Sprintf("%s:%d", c.File, c.Pos)
}

// updateRelayLogs appends the binary logs fetched from the source to the newest
// relay log mysqld has already closed; first, if any, is where the first of them
// starts in the source's binary log
func updateRelayLogs(sourceLogs []string, first *sourceCoord, relayLog string, relayLogs relayIndex) (string, error) {
	pending, err := pendingBytes(sourceLogs)
	if err != nil {
		return "", err
	}

	if pending == 0 {
		log.Printf("Source has nothing beyond what the replica received; skipping the splice")
		return relayLog, nil
	}

	if err := validateSourceLogs(sourceLogs); err != nil {
		return "", err
	}

	target, err := relayLogs.lastClosed()
	if err != nil {
		return "", fmt.Errorf("get relay log to append to: %w", err)
	}

	applierPlace := relayLogs.place(relayLog)
	if applierPlace < 0 {
		return "", fmt.Errorf("the index does not list the applier's relay log %q", relayLog)
	}
	if applierPlace > relayLogs.place(target) {
		return "", fmt.Errorf("applier is on %s, ahead of the newest closed relay log %s", relayLog, filepath.Base(target))
	}

	fi, err := os.Stat(target)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", target, err)
	}
	startPos := uint64(fi.Size())

	log.Printf("updateRelayLogs sourceLogs=%d pending=%d relayLog=%s target=%s startPos=%d", len(sourceLogs), pending, relayLog, target, startPos)

	if err := spliceInto(target, startPos, first, sourceLogs); err != nil {
		return "", err
	}

	return target, nil
}

// spliceInto appends every source log to the relay log, leaving it at the length
// it had before if any of them fails. mysqld reads a half-written append as a
// corrupt event and the SQL thread never gets past it, so a failed splice must
// leave nothing behind for the next attempt to trip over.
func spliceInto(target string, startPos uint64, first *sourceCoord, sourceLogs []string) error {
	relay, err := os.OpenFile(target, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", target, err)
	}

	for i, sourceLog := range sourceLogs {
		if i == 0 && first != nil {
			if err := appendFirstRotate(relay, sourceLog, *first); err != nil {
				return errors.Join(
					fmt.Errorf("append Rotate event for %s: %w", first, err),
					rollbackSplice(relay, target, startPos),
				)
			}
		}

		// A receiver precedes every source rotation with an artificial Rotate event
		// naming the new file. Without it the applier keeps reporting the previous
		// file's name while taking the new file's positions, so its source
		// coordinates go backwards — and orchestrator ranks promotion candidates by
		// exactly those coordinates.
		if i > 0 {
			if err := appendRotate(relay, sourceLog); err != nil {
				return errors.Join(
					fmt.Errorf("append Rotate event for %s: %w", filepath.Base(sourceLog), err),
					rollbackSplice(relay, target, startPos),
				)
			}
		}

		// The first log is the source's binary log cut at the position the replica
		// had already read, so it carries no magic number. Every later one is a
		// whole file and does.
		w, err := appendLog(relay, sourceLog, i > 0)
		if err != nil {
			return errors.Join(
				fmt.Errorf("append %s to %s: %w", sourceLog, target, err),
				rollbackSplice(relay, target, startPos),
			)
		}

		log.Printf("written %d bytes from %s into %s", w, filepath.Base(sourceLog), filepath.Base(target))
	}

	// the splice record is saved durably after this, and a retry trusts it
	// without reading the relay log back
	if err := relay.Sync(); err != nil {
		return errors.Join(
			fmt.Errorf("sync %s: %w", target, err),
			rollbackSplice(relay, target, startPos),
		)
	}

	return relay.Close()
}

func rollbackSplice(relay *os.File, target string, startPos uint64) error {
	defer relay.Close() //nolint:errcheck

	if err := relay.Truncate(int64(startPos)); err != nil {
		return fmt.Errorf("%w: truncate %s back to %d: %w", errSpliceNotRolledBack, target, startPos, err)
	}

	return nil
}

type replicaStatuser interface {
	ShowReplicaStatus(ctx context.Context) (map[string]string, error)
}

type applierStatuser interface {
	replicaStatuser

	GTIDSubtract(ctx context.Context, set, other string) (string, error)
}

// waitForRelayLogsApplied blocks until the SQL thread has worked through the relay log
func waitForRelayLogsApplied(
	ctx context.Context,
	s applierStatuser,
	recovered <-chan struct{},
	fetchedGTIDs string,
	poll time.Duration,
) error {
	started := time.Now()

	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	var prevLog, prevPos, missing string
	lastReport := started

	for {
		// Promoting while the source is serving again would leave the cluster
		// with two writable primaries, so it wins over a finished drain.
		select {
		case <-recovered:
			return errSourceRecovered
		default:
		}

		status, err := s.ShowReplicaStatus(ctx)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				log.Printf("Replication channel is gone; the instance was already promoted")
				return nil
			}

			return fmt.Errorf("show replica status: %w", err)
		}

		if sqlErr := status["Last_SQL_Error"]; sqlErr != "" {
			return fmt.Errorf("SQL_THREAD failed: %s", sqlErr)
		}
		if status["Replica_SQL_Running"] != "Yes" {
			return errors.New("SQL_THREAD is not running")
		}

		currentLog, currentPos := status["Relay_Log_File"], status["Relay_Log_Pos"]
		// empty until the applier has initialized, so keep waiting
		if currentLog != "" {
			if currentLog != prevLog || currentPos != prevPos {
				log.Printf("Applying %s:%s (source %s:%s)", currentLog, currentPos,
					status["Relay_Source_Log_File"], status["Exec_Source_Log_Pos"])
				lastReport = time.Now()
			}

			drained := strings.Contains(status["Replica_SQL_Running_State"], "read all relay log")
			stable := currentLog == prevLog && currentPos == prevPos

			if drained && stable {
				missing, err = missingGTIDs(ctx, s, status, fetchedGTIDs)
				if err != nil {
					return err
				}

				if missing == "" {
					log.Printf("Applied all relay logs: %s:%s source=%s:%s GTIDExecuted=%s",
						currentLog, currentPos, status["Relay_Source_Log_File"],
						status["Exec_Source_Log_Pos"], status["Executed_Gtid_Set"])
					return nil
				}
			}

			prevLog, prevPos = currentLog, currentPos
		}

		if time.Since(lastReport) >= drainHeartbeat {
			log.Printf("Still applying %s:%s after %s (state %q, missing %q)", prevLog, prevPos,
				time.Since(started).Truncate(time.Second), status["Replica_SQL_Running_State"], missing)
			lastReport = time.Now()
		}

		select {
		case <-recovered:
			return errSourceRecovered
		case <-ctx.Done():
			return fmt.Errorf("gave up after %s at %s:%s, missing %q: %w: %w", time.Since(started).Truncate(time.Millisecond), prevLog, prevPos, missing, errRelayApplyTimeout, ctx.Err())
		case <-ticker.C:
		}
	}
}

// missingGTIDs returns the transactions the applier has yet to execute.
func missingGTIDs(ctx context.Context, s applierStatuser, status map[string]string, fetchedGTIDs string) (string, error) {
	want := joinGTIDSets(status["Retrieved_Gtid_Set"], fetchedGTIDs)
	if want == "" {
		return "", nil
	}

	missing, err := s.GTIDSubtract(ctx, want, status["Executed_Gtid_Set"])
	if err != nil {
		return "", fmt.Errorf("compare executed GTIDs: %w", err)
	}

	return missing, nil
}
