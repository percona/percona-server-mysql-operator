// binlog-purger purges binary logs stored by the binlog server. It runs in the
// purge Job created by the operator, while the binlog server is stopped.
//
// The purge is requested either by a binary log name (--to) or by a timestamp
// (--before). The binary logs are listed with "binlog_server list" and the last
// binary log to purge is resolved:
//   - --to purges all binary logs before the given one, which is kept, like
//     MySQL's PURGE BINARY LOGS TO;
//   - --before purges the binary logs containing only events older than the
//     timestamp. The latest binary log is never purged.
//
// Then "binlog_server purge_binlogs" is run up to the resolved binary log.
// The result is printed as the last line of the output and written to the
// termination message of the container, so the operator can report it.
//
// A termination signal received before "binlog_server purge_binlogs" starts
// cancels the purge. Once the purge has started, it is never interrupted by
// the helper: signals are ignored until it finishes.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"

	"github.com/pkg/errors"

	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

// maxMessageLength keeps the result within the termination message limit (4096 bytes).
const maxMessageLength = 3072

// runFn runs binlog_server with the given arguments and returns its stdout.
type runFn func(ctx context.Context, args ...string) (string, error)

func main() {
	configPath := flag.String("config", "", "path to the binlog_server configuration file")
	to := flag.String("to", "", "purge binary logs before this one, which is kept")
	before := flag.String("before", "", "purge binary logs containing only events older than this timestamp")
	terminationLog := flag.String("termination-log", "/dev/termination-log", "file to write the result to")
	flag.Parse()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gate := &purgeGate{cancelList: cancel}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		for sig := range signals {
			if gate.cancel() {
				log.Printf("received %s before the purge started, canceling", sig)
			} else {
				log.Printf("received %s while purging binary logs, the purge is not interrupted", sig)
			}
		}
	}()

	result := purge(ctx, gate, runBinlogServer, *configPath, *to, *before)
	if err := writeResult(result, *terminationLog); err != nil {
		log.Printf("write result: %v", err)
	}

	if result.Status == binlogserver.PurgeStatusError {
		os.Exit(1)
	}
}

// purgeGate makes starting the purge and canceling it mutually exclusive.
// Binlog and index operations of binlog_server are not atomic, so once
// "binlog_server purge_binlogs" is started, it must not be interrupted:
// a termination signal received before the purge starts cancels it, and a
// signal received after that is ignored, letting the purge finish (the purge
// pod has a long termination grace period).
type purgeGate struct {
	mu       sync.Mutex
	canceled bool
	started  bool
	// cancelList interrupts "binlog_server list", which is read-only.
	cancelList context.CancelFunc
}

// cancel cancels the purge unless it has started. It reports whether the purge is canceled.
func (g *purgeGate) cancel() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.started {
		return false
	}
	g.canceled = true
	if g.cancelList != nil {
		g.cancelList()
	}
	return true
}

// start marks the purge as started unless it is canceled. It reports whether the purge may start.
func (g *purgeGate) start() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.canceled {
		return false
	}
	g.started = true
	return true
}

func (g *purgeGate) isCanceled() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.canceled
}

// canceledResult is reported when the purge is canceled before binlog_server purge_binlogs started.
func canceledResult() binlogserver.PurgeResult {
	return binlogserver.PurgeResult{
		Status:  binlogserver.PurgeStatusError,
		Message: "purge is canceled before it started: no binary logs were purged",
	}
}

// writeResult prints the result as the last line of the output and writes it
// to the termination log, which is read by the operator.
func writeResult(result binlogserver.PurgeResult, terminationLog string) error {
	data, err := json.Marshal(result)
	if err != nil {
		return errors.Wrap(err, "marshal result")
	}
	fmt.Println(string(data))
	return errors.Wrap(os.WriteFile(terminationLog, data, 0o644), "write termination log")
}

// purge resolves the request and purges the binary logs. The purge doesn't
// start if gate is canceled, and once it has started, ctx cancellation doesn't
// interrupt it.
func purge(ctx context.Context, gate *purgeGate, run runFn, configPath, to, before string) binlogserver.PurgeResult {
	fail := func(err error) binlogserver.PurgeResult {
		return binlogserver.PurgeResult{
			Status:  binlogserver.PurgeStatusError,
			Message: util.Truncate(err.Error(), maxMessageLength),
		}
	}

	switch {
	case configPath == "":
		return fail(errors.New("--config is required"))
	case (to == "") == (before == ""):
		return fail(errors.New("exactly one of --to and --before is required"))
	}

	upTo, err := resolveUpTo(ctx, run, configPath, to, before)
	if gate.isCanceled() {
		return canceledResult()
	}
	if errors.Is(err, binlogserver.ErrNothingToPurge) {
		msg := fmt.Sprintf("%s is the oldest binary log", to)
		if before != "" {
			msg = fmt.Sprintf("no binary logs contain only events older than %s, except the latest one", before)
		}
		return binlogserver.PurgeResult{Status: binlogserver.PurgeStatusNothingToPurge, Message: msg}
	}
	if errors.Is(err, binlogserver.ErrBinlogNotFound) {
		// Reported like the operator's own check of the request, which is
		// skipped if the binary logs can't be listed before the purge.
		return binlogserver.PurgeResult{Status: binlogserver.PurgeStatusInvalidRequest, Message: util.Truncate(err.Error(), maxMessageLength)}
	}
	if err != nil {
		return fail(err)
	}

	if !gate.start() {
		return canceledResult()
	}

	log.Printf("purging binary logs up to %s", upTo)
	output, runErr := run(context.WithoutCancel(ctx), binlogserver.PurgeCommand, configPath, upTo)
	resp, err := binlogserver.ParsePurgeResponse(output)
	if err != nil {
		if runErr != nil {
			err = errors.Wrapf(runErr, "binlog_server %s", binlogserver.PurgeCommand)
		} else {
			err = errors.Wrapf(err, "parse binlog_server %s response", binlogserver.PurgeCommand)
		}
		result := fail(err)
		result.UpTo = upTo
		return result
	}

	result := binlogserver.PurgeResult{
		UpTo:    upTo,
		Purged:  len(resp.Result),
		Message: util.Truncate(resp.Message, maxMessageLength),
	}
	if len(resp.Result) > 0 {
		result.First = resp.Result[0].Name
	}

	switch resp.Status {
	case binlogserver.ResponseStatusSuccess:
		result.Status = binlogserver.PurgeStatusSuccess
	case binlogserver.ResponseStatusWarning:
		result.Status = binlogserver.PurgeStatusWarning
	default:
		result.Status = binlogserver.PurgeStatusError
		if result.Message == "" {
			result.Message = fmt.Sprintf("binlog_server %s returned status %q", binlogserver.PurgeCommand, resp.Status)
		}
	}
	return result
}

// resolveUpTo returns the name of the last binary log to purge.
func resolveUpTo(ctx context.Context, run runFn, configPath, to, before string) (string, error) {
	// Validate the timestamp before listing the binary logs.
	if before != "" {
		if _, err := binlogserver.ParsePurgeTimestamp(before); err != nil {
			return "", err
		}
	}

	binlogs, err := listBinlogs(ctx, run, configPath)
	if err != nil {
		return "", err
	}
	upTo, err := binlogserver.ResolvePurgeTarget(binlogs, to, before)
	if err != nil {
		return "", err
	}
	log.Printf("purging binary logs before %s%s: the last one to purge is %s", to, before, upTo)
	return upTo, nil
}

// listBinlogs returns the binary logs in the storage with "binlog_server list".
func listBinlogs(ctx context.Context, run runFn, configPath string) ([]binlogserver.BinlogEntry, error) {
	output, runErr := run(ctx, binlogserver.ListCommand, configPath)
	resp, err := binlogserver.ParseListResponse(output)
	if err != nil {
		if runErr != nil {
			return nil, errors.Wrapf(runErr, "binlog_server %s", binlogserver.ListCommand)
		}
		return nil, errors.Wrapf(err, "parse binlog_server %s response", binlogserver.ListCommand)
	}
	if resp.Status != binlogserver.ResponseStatusSuccess {
		return nil, errors.Errorf("binlog_server %s failed: %s", binlogserver.ListCommand, resp.Message)
	}
	return resp.Result, nil
}

// runBinlogServer runs binlog_server, streaming its output to the container logs.
func runBinlogServer(ctx context.Context, args ...string) (string, error) {
	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, binlogserver.BinlogServerBinary, args...)
	cmd.Stdout = io.MultiWriter(os.Stdout, &stdout)
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	return stdout.String(), err
}
