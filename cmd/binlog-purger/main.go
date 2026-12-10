// binlog-purger purges binary logs stored by the binlog server. It runs in the
// purge Job created by the operator, while the binlog server is stopped.
//
// The purge is requested either by the name of the last binary log to purge
// (--up-to) or by a timestamp (--before). In the latter case, the binary logs
// are listed with "binlog_server list" and the newest binary log containing only
// events older than the timestamp is purged with all binary logs before it.
//
// The result is printed as the last line of the output and written to the
// termination message of the container, so the operator can report it.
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
	"syscall"

	"github.com/pkg/errors"

	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
)

// maxMessageLength keeps the result within the termination message limit (4096 bytes).
const maxMessageLength = 3072

// runFn runs binlog_server with the given arguments and returns its stdout.
type runFn func(ctx context.Context, args ...string) (string, error)

func main() {
	configPath := flag.String("config", "", "path to the binlog_server configuration file")
	upTo := flag.String("up-to", "", "name of the last binary log to purge")
	before := flag.String("before", "", "purge binary logs containing only events older than this timestamp")
	terminationLog := flag.String("termination-log", "/dev/termination-log", "file to write the result to")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	result := purge(ctx, runBinlogServer, *configPath, *upTo, *before)
	if err := writeResult(result, *terminationLog); err != nil {
		log.Printf("write result: %v", err)
	}

	if result.Status == binlogserver.PurgeStatusError {
		os.Exit(1)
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

func purge(ctx context.Context, run runFn, configPath, upTo, before string) binlogserver.PurgeResult {
	fail := func(err error) binlogserver.PurgeResult {
		return binlogserver.PurgeResult{
			Status:  binlogserver.PurgeStatusError,
			UpTo:    upTo,
			Message: truncate(err.Error()),
		}
	}

	switch {
	case configPath == "":
		return fail(errors.New("--config is required"))
	case (upTo == "") == (before == ""):
		return fail(errors.New("exactly one of --up-to and --before is required"))
	}

	if before != "" {
		var err error
		upTo, err = resolveBefore(ctx, run, configPath, before)
		if errors.Is(err, binlogserver.ErrNothingToPurge) {
			return binlogserver.PurgeResult{
				Status:  binlogserver.PurgeStatusNothingToPurge,
				Message: fmt.Sprintf("no binary logs contain only events older than %s, except the latest one", before),
			}
		}
		if err != nil {
			return fail(err)
		}
		log.Printf("binary logs before %s end with %s", before, upTo)
	}

	log.Printf("purging binary logs up to %s", upTo)
	output, runErr := run(ctx, binlogserver.PurgeCommand, configPath, upTo)
	resp, err := binlogserver.ParsePurgeResponse(output)
	if err != nil {
		if runErr != nil {
			return fail(errors.Wrapf(runErr, "binlog_server %s", binlogserver.PurgeCommand))
		}
		return fail(errors.Wrapf(err, "parse binlog_server %s response", binlogserver.PurgeCommand))
	}

	result := binlogserver.PurgeResult{
		UpTo:    upTo,
		Purged:  len(resp.Result),
		Message: truncate(resp.Message),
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

// resolveBefore returns the name of the last binary log to purge for a purge by timestamp.
func resolveBefore(ctx context.Context, run runFn, configPath, before string) (string, error) {
	timestamp, err := binlogserver.ParsePurgeTimestamp(before)
	if err != nil {
		return "", err
	}

	output, runErr := run(ctx, binlogserver.ListCommand, configPath)
	resp, err := binlogserver.ParseListResponse(output)
	if err != nil {
		if runErr != nil {
			return "", errors.Wrapf(runErr, "binlog_server %s", binlogserver.ListCommand)
		}
		return "", errors.Wrapf(err, "parse binlog_server %s response", binlogserver.ListCommand)
	}
	if resp.Status != binlogserver.ResponseStatusSuccess {
		return "", errors.Errorf("binlog_server %s failed: %s", binlogserver.ListCommand, resp.Message)
	}

	return binlogserver.LastBinlogBefore(resp.Result, timestamp)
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

func truncate(s string) string {
	if len(s) <= maxMessageLength {
		return s
	}
	return s[:maxMessageLength] + "..."
}
