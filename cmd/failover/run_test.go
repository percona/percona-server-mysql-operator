package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/percona-server-mysql-operator/cmd/internal/db"
	"github.com/percona/percona-server-mysql-operator/cmd/internal/failover"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

type fakeDatabase struct {
	*fakeStatuser

	ops []string

	positions    db.ReplicaPosition
	positionsErr error

	basename string
	index    string
	pathsErr error

	stopErr     error
	onStop      func()
	resetErr    error
	flushErr    error
	startErr    error
	startCtxErr error
	threadsErr  error
	ioErr       error
	gtidErr     error
	gtidMu      sync.Mutex
	gtid        string
	gtidAhead   string

	closed   int
	closeErr error
}

var _ database = (*fakeDatabase)(nil)

func (f *fakeDatabase) StopReplication(context.Context) error {
	f.ops = append(f.ops, "StopReplication")
	if f.onStop != nil {
		f.onStop()
	}
	return f.stopErr
}

func (f *fakeDatabase) ResetReplication(context.Context) error {
	f.ops = append(f.ops, "ResetReplication")
	return f.resetErr
}

func (f *fakeDatabase) FlushRelayLogs(context.Context) error {
	f.ops = append(f.ops, "FlushRelayLogs")
	return f.flushErr
}

func (f *fakeDatabase) GetSourceLogPos(context.Context) (db.ReplicaPosition, error) {
	f.ops = append(f.ops, "GetSourceLogPos")
	return f.positions, f.positionsErr
}

func (f *fakeDatabase) RelayLogPaths(context.Context) (string, string, error) {
	f.ops = append(f.ops, "RelayLogPaths")
	return f.basename, f.index, f.pathsErr
}

func (f *fakeDatabase) StartSQLThread(ctx context.Context) error {
	f.ops = append(f.ops, "StartSQLThread")
	f.startCtxErr = ctx.Err()
	return f.startErr
}

// Close stays out of ops: run closes the connection on every path, so recording
// it would say nothing about the statement order the other ops pin down.
func (f *fakeDatabase) Close() error {
	f.closed++
	return f.closeErr
}

func (f *fakeDatabase) StartReplicaThreads(context.Context) error {
	f.ops = append(f.ops, "StartReplicaThreads")
	return f.threadsErr
}

func (f *fakeDatabase) StartIOThread(context.Context) error {
	f.ops = append(f.ops, "StartIOThread")
	return f.ioErr
}

// The GTID reads run on the source watch's goroutine, so they stay off ops.
func (f *fakeDatabase) GetGTIDExecuted(context.Context) (string, error) {
	f.gtidMu.Lock()
	defer f.gtidMu.Unlock()

	return f.gtid, f.gtidErr
}

func (f *fakeDatabase) GTIDSubtract(_ context.Context, _, _ string) (string, error) {
	f.gtidMu.Lock()
	defer f.gtidMu.Unlock()

	return f.gtidAhead, f.gtidErr
}

type jobFixture struct {
	src    sourceLayout
	relay  relayLayout
	fake   *fakeDatabase
	source *fakeSourceConn
	cfg    failoverConfig
}

func newJobFixture(t *testing.T) *jobFixture {
	t.Helper()

	src := newSourceLayout(t)
	relay := newRelayLayout(t)
	// The source stays dead unless a test brings it back, which is what every
	// case written before the stand-down existed assumes.
	source := &fakeSourceConn{}

	// run's pre-check reads the source host straight off the status map.
	status := applying("relay-bin.000002", 500, drainedState)
	status["Source_Host"] = "mysql-0.mysql"

	fake := &fakeDatabase{
		fakeStatuser: &fakeStatuser{
			statuses: []map[string]string{status},
		},
		positions: db.ReplicaPosition{
			SourceHost: "mysql-0.mysql",
			SourceUUID: testSourceUUID,
			SourceLog:  "binlog.000004",
			SourcePos:  src.position,
			RelayLog:   "relay-bin.000002",
			RelayPos:   13,
		},
		basename: relay.basename,
		index:    relay.index,
	}

	return &jobFixture{
		src:    src,
		relay:  relay,
		fake:   fake,
		source: source,
		cfg: failoverConfig{
			newDatabase:    func(context.Context) (database, error) { return fake, nil },
			newSourceDB:    source.connect,
			sourceURL:      func(string) string { return src.url },
			sourcePassword: func() (string, error) { return testSourcePassword, nil },
			source:         "mysql-1.mysql",
			wait:           true,
			stagingDir:     filepath.Join(t.TempDir(), "source-logs"),
			logDir:         t.TempDir(),
			lockPath:       filepath.Join(t.TempDir(), "failover.lock"),
			applyPoll:      time.Millisecond,
			stallTimeout:   testFetchTimeout,
			sourcePoll:     time.Millisecond,
			sourceTimeout:  time.Second,
			receiverWait:   50 * time.Millisecond,
		},
	}
}

func TestRun(t *testing.T) {
	// The statement order matters
	wantOps := []string{
		"StopReplication",
		"FlushRelayLogs",
		"GetSourceLogPos",
		"RelayLogPaths",
		"StartSQLThread",
	}

	t.Run("stops replication, splices the missing logs and waits for the applier", func(t *testing.T) {
		j := newJobFixture(t)
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		require.NoError(t, run(t.Context(), j.cfg))

		assert.Equal(t, wantOps, j.fake.ops)
		assert.Equal(t, 1, j.fake.closed, "the connection must be closed")
		assert.GreaterOrEqual(t, j.fake.calls, 2, "the applier must be polled to a stable position")

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, string(before)+string(rotateEvent("binlog.000004", j.src.position, sourceHeader{}))+binlogEvent("four-tail")+binlogEvent("whole-five")+binlogEvent("whole-six"), string(after))
		j.relay.assertUntouched(t)
		assert.NoDirExists(t, j.cfg.stagingDir, "the staged logs must be removed once applied")
	})

	t.Run("an instance with no replication channel is left alone", func(t *testing.T) {
		j := newJobFixture(t)
		j.fake.err = sql.ErrNoRows
		require.NoError(t, saveSpliceState(j.statePath(), spliceState{SourceHost: "mysql-0.mysql"}))
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		require.NoError(t, run(t.Context(), j.cfg))

		assert.Empty(t, j.fake.ops, "replication must not be touched")
		assert.NoFileExists(t, j.statePath(), "a record from before the instance lost its channel must not outlive it")

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		j.relay.assertUntouched(t)

		released, err := failover.Lock(j.cfg.lockPath)
		require.NoError(t, err, "the early exit must release the splice lock")
		t.Cleanup(func() { released.Close() }) //nolint:errcheck
	})

	t.Run("an unreadable status stops the splice", func(t *testing.T) {
		j := newJobFixture(t)
		j.fake.err = errors.New("connection lost")

		err := run(t.Context(), j.cfg)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "show replica status")
		assert.Empty(t, j.fake.ops, "replication must not be touched when the status is unreadable")
	})

	t.Run("-wait=false returns once the applier is started", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.wait = false
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		require.NoError(t, run(t.Context(), j.cfg))

		assert.Equal(t, wantOps, j.fake.ops)
		assert.Equal(t, 1, j.fake.calls, "only the pre-check reads the status; the applier must not be polled")

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, string(before)+string(rotateEvent("binlog.000004", j.src.position, sourceHeader{}))+binlogEvent("four-tail")+binlogEvent("whole-five")+binlogEvent("whole-six"), string(after),
			"the splice must land even when the job does not wait for it")
		assert.NoDirExists(t, j.cfg.stagingDir, "the staged logs are spliced and no longer needed")
	})

	t.Run("-wait=false returns as soon as the applier is started", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.wait = false

		require.NoError(t, run(t.Context(), j.cfg))
	})

	t.Run("a caught-up replica succeeds without touching the relay logs", func(t *testing.T) {
		j := newJobFixture(t)
		j.fake.positions.SourceLog = "binlog.000006"
		j.fake.positions.SourcePos = uint64(len(magic + binlogEvent("whole-six")))
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		require.NoError(t, run(t.Context(), j.cfg))

		assert.Equal(t, wantOps, j.fake.ops)
		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		j.relay.assertUntouched(t)
		assert.NoDirExists(t, j.cfg.stagingDir)
	})

	t.Run("a missing source host stops nothing", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.source = ""

		err := run(t.Context(), j.cfg)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "-source is not set")
		assert.Empty(t, j.fake.ops, "no statement may be issued without the input")
	})

	t.Run("a non-positive stall timeout stops nothing", func(t *testing.T) {
		for _, timeout := range []time.Duration{0, -time.Second} {
			j := newJobFixture(t)
			j.cfg.stallTimeout = timeout

			err := run(t.Context(), j.cfg)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "-stall-timeout must be positive")
			assert.Empty(t, j.fake.ops, "no statement may be issued without the input")
		}
	})

	t.Run("a missing staging dir stops nothing", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.stagingDir = "  "

		err := run(t.Context(), j.cfg)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "-staging-dir is not set")
		assert.Empty(t, j.fake.ops, "no statement may be issued without the input")
	})

	t.Run("a staging dir the job does not own stops nothing", func(t *testing.T) {
		j := newJobFixture(t)
		staging := t.TempDir()
		writeFile(t, staging, "ibdata1", []byte("DATA"))
		j.cfg.stagingDir = staging

		err := run(t.Context(), j.cfg)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "it is not a staging directory this job may wipe")
		assert.Empty(t, j.fake.ops, "no statement may be issued without the input")
		assert.FileExists(t, filepath.Join(staging, "ibdata1"), "nothing may be deleted")
	})

	t.Run("an unreadable operator password stops nothing", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.sourcePassword = func() (string, error) { return "", os.ErrNotExist }

		err := run(t.Context(), j.cfg)

		require.ErrorIs(t, err, os.ErrNotExist)
		assert.Contains(t, err.Error(), "get operator password")
		assert.Empty(t, j.fake.ops, "no statement may be issued without the input")
	})

	t.Run("connecting to the database fails", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.newDatabase = func(context.Context) (database, error) {
			return nil, errors.New("dial tcp: connection refused")
		}

		err := run(t.Context(), j.cfg)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "connect to database")
		assert.Empty(t, j.fake.ops)
	})

	failures := []struct {
		name    string
		breakIt func(t *testing.T, j *jobFixture)
		wantErr string
		wantOps []string
	}{
		{
			name:    "STOP REPLICA fails",
			breakIt: func(_ *testing.T, j *jobFixture) { j.fake.stopErr = errors.New("access denied") },
			wantErr: "stop replica",
			wantOps: []string{"StopReplication"},
		},
		{
			name:    "FLUSH RELAY LOGS fails",
			breakIt: func(_ *testing.T, j *jobFixture) { j.fake.flushErr = errors.New("access denied") },
			wantErr: "flush relay logs",
			wantOps: []string{"StopReplication", "FlushRelayLogs", "StartSQLThread"},
		},
		{
			name:    "the replica position is unreadable",
			breakIt: func(_ *testing.T, j *jobFixture) { j.fake.positionsErr = errors.New("not a replica") },
			wantErr: "get replica positions",
			wantOps: []string{"StopReplication", "FlushRelayLogs", "GetSourceLogPos", "StartSQLThread"},
		},
		{
			name:    "the relay log paths are unreadable",
			breakIt: func(_ *testing.T, j *jobFixture) { j.fake.pathsErr = errors.New("relay logging is off") },
			wantErr: "get relay log paths",
			wantOps: []string{"StopReplication", "FlushRelayLogs", "GetSourceLogPos", "RelayLogPaths", "StartSQLThread"},
		},
		{
			name: "the source refuses to stream",
			breakIt: func(_ *testing.T, j *jobFixture) {
				j.fake.positions.SourceLog = "binlog.000001" // purged from the source
			},
			wantErr: "fetch logs from source",
			wantOps: []string{"StopReplication", "FlushRelayLogs", "GetSourceLogPos", "RelayLogPaths", "StartSQLThread"},
		},
		{
			name: "the source rejects the password",
			breakIt: func(_ *testing.T, j *jobFixture) {
				j.cfg.sourcePassword = func() (string, error) { return "wrong", nil }
			},
			wantErr: "fetch logs from source",
			wantOps: []string{"StopReplication", "FlushRelayLogs", "GetSourceLogPos", "RelayLogPaths", "StartSQLThread"},
		},
		{
			name: "there is nowhere to splice",
			breakIt: func(t *testing.T, j *jobFixture) {
				writeIndex(t, j.relay.index, "./relay-bin.000003")
			},
			wantErr: "update relay logs",
			wantOps: []string{"StopReplication", "FlushRelayLogs", "GetSourceLogPos", "RelayLogPaths", "StartSQLThread"},
		},
	}

	for _, tt := range failures {
		t.Run(tt.name, func(t *testing.T) {
			j := newJobFixture(t)
			tt.breakIt(t, j)

			err := run(t.Context(), j.cfg)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, tt.wantOps, j.fake.ops, "the applier must be started again once replication was stopped")
			assert.Contains(t, jobLog(t, j.cfg.logDir), "ERROR: "+tt.wantErr, "the error must reach the log file")
		})
	}

	t.Run("a splice that carries a transaction gets no Rotate before it", func(t *testing.T) {
		j := newJobFixture(t)
		b := realBinlogs[1]
		content := b.read(t)
		gtidEnd := eventEnd(content, b.largeTxAt)
		j.useRealBinlog(t, content, gtidEnd)
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		require.NoError(t, run(t.Context(), j.cfg))

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, string(before)+content[gtidEnd:b.stopAt], string(after))
	})

	t.Run("records the splice", func(t *testing.T) {
		j := newJobFixture(t)

		require.NoError(t, run(t.Context(), j.cfg))

		assert.Equal(t, &spliceState{
			SourceHost: "mysql-0.mysql",
			SourceUUID: testSourceUUID,
			Start:      sourceCoord{File: "binlog.000004", Pos: j.src.position},
			End:        sourceCoord{File: "binlog.000006", Pos: uint64(len(magic + binlogEvent("whole-six")))},
			RelayLog:   "relay-bin.000002",
		}, j.state(t))
	})

	t.Run("a retry resumes after the recorded splice", func(t *testing.T) {
		j := newJobFixture(t)
		require.NoError(t, run(t.Context(), j.cfg))
		spliced, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		recorded, err := os.ReadFile(j.statePath())
		require.NoError(t, err)

		require.NoError(t, run(t.Context(), j.cfg))

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, spliced, after, "the recorded range must not be spliced again")
		assert.Contains(t, jobLog(t, j.cfg.logDir), "Resuming after the splice of an earlier attempt: binlog.000004:")
		got, err := os.ReadFile(j.statePath())
		require.NoError(t, err)
		assert.Equal(t, recorded, got)
	})

	t.Run("a retry fetches only what the source wrote since", func(t *testing.T) {
		j := newJobFixture(t)
		require.NoError(t, run(t.Context(), j.cfg))
		spliced, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		writeFile(t, j.src.dir, "binlog.000007", []byte(magic+binlogEvent("seven")))
		writeIndex(t, filepath.Join(j.src.dir, "binlog.index"),
			"./binlog.000004", "./binlog.000005", "./binlog.000006", "./binlog.000007")

		require.NoError(t, run(t.Context(), j.cfg))

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		// the fixtures carry no format description event, so no Rotate goes with them
		assert.Equal(t, string(spliced)+binlogEvent("seven"), string(after))
		assert.Equal(t, sourceCoord{File: "binlog.000007", Pos: uint64(len(magic + binlogEvent("seven")))}, j.state(t).End)
		assert.Equal(t, sourceCoord{File: "binlog.000004", Pos: j.src.position}, j.state(t).Start)
	})

	t.Run("a moved receiver drops the state", func(t *testing.T) {
		j := newJobFixture(t)
		require.NoError(t, saveSpliceState(j.statePath(), spliceState{
			SourceHost: "mysql-0.mysql",
			SourceUUID: testSourceUUID,
			Start:      sourceCoord{File: "binlog.000003", Pos: 4},
			End:        sourceCoord{File: "binlog.000006", Pos: 999},
			GTIDs:      "stale",
		}))
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		require.NoError(t, run(t.Context(), j.cfg))

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, string(before)+string(rotateEvent("binlog.000004", j.src.position, sourceHeader{}))+binlogEvent("four-tail")+binlogEvent("whole-five")+binlogEvent("whole-six"), string(after))
		assert.Equal(t, &spliceState{
			SourceHost: "mysql-0.mysql",
			SourceUUID: testSourceUUID,
			Start:      sourceCoord{File: "binlog.000004", Pos: j.src.position},
			End:        sourceCoord{File: "binlog.000006", Pos: uint64(len(magic + binlogEvent("whole-six")))},
			RelayLog:   "relay-bin.000002",
		}, j.state(t))
	})

	t.Run("a re-provisioned source at the recorded position drops the state", func(t *testing.T) {
		j := newJobFixture(t)
		require.NoError(t, run(t.Context(), j.cfg))
		spliced, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		j.fake.positions.SourceUUID = "ee61b2b7-c64f-11f1-b6f6-a8a159366a35"

		require.NoError(t, run(t.Context(), j.cfg))

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, string(spliced)+string(rotateEvent("binlog.000004", j.src.position, sourceHeader{}))+binlogEvent("four-tail")+binlogEvent("whole-five")+binlogEvent("whole-six"), string(after),
			"the range must be fetched again from the new source")
		assert.NotContains(t, jobLog(t, j.cfg.logDir), "Resuming after the splice")
		assert.Equal(t, "ee61b2b7-c64f-11f1-b6f6-a8a159366a35", j.state(t).SourceUUID)
	})

	t.Run("a moved receiver with nothing to splice leaves no state", func(t *testing.T) {
		j := newJobFixture(t)
		require.NoError(t, saveSpliceState(j.statePath(), spliceState{SourceHost: "mysql-0.mysql"}))
		j.fake.positions.SourceLog = "binlog.000006"
		j.fake.positions.SourcePos = uint64(len(magic + binlogEvent("whole-six")))

		require.NoError(t, run(t.Context(), j.cfg))

		assert.NoFileExists(t, j.statePath())
	})

	t.Run("a record whose splice is gone is dropped", func(t *testing.T) {
		j := newJobFixture(t)
		// relay log recovery threw the spliced relay log away and reset the
		// receiver to where the splice started
		require.NoError(t, saveSpliceState(j.statePath(), spliceState{
			SourceHost: "mysql-0.mysql",
			SourceUUID: testSourceUUID,
			Start:      sourceCoord{File: "binlog.000004", Pos: j.src.position},
			End:        sourceCoord{File: "binlog.000006", Pos: uint64(len(magic + binlogEvent("whole-six")))},
			GTIDs:      "ee61b2b7-c64f-11f1-b6f6-a8a159366a35:5-8",
			RelayLog:   "relay-bin.000001",
		}))
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		require.NoError(t, os.Remove(filepath.Join(j.relay.dir, "relay-bin.000001")))
		writeIndex(t, j.relay.index, "./relay-bin.000002", "./relay-bin.000003")

		require.NoError(t, run(t.Context(), j.cfg))

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, string(before)+string(rotateEvent("binlog.000004", j.src.position, sourceHeader{}))+binlogEvent("four-tail")+binlogEvent("whole-five")+binlogEvent("whole-six"), string(after))
		assert.NotContains(t, jobLog(t, j.cfg.logDir), "Resuming after the splice")
	})

	t.Run("a record that ends inside a transaction is dropped after failing once", func(t *testing.T) {
		j := newJobFixture(t)
		b := realBinlogs[1]
		content := b.read(t)
		gtidEnd := eventEnd(content, b.largeTxAt)
		j.useRealBinlog(t, content, b.largeTxAt)
		require.NoError(t, saveSpliceState(j.statePath(), spliceState{
			SourceHost: "mysql-0.mysql",
			SourceUUID: testSourceUUID,
			Start:      sourceCoord{File: "binlog.000004", Pos: uint64(b.largeTxAt)},
			End:        sourceCoord{File: "binlog.000004", Pos: uint64(gtidEnd)},
			RelayLog:   "relay-bin.000002",
		}))
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		require.ErrorIs(t, run(t.Context(), j.cfg), errOrphanTail)
		assert.NoFileExists(t, j.statePath(), "the next attempt must not resume from it again")

		require.NoError(t, run(t.Context(), j.cfg))
		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(after), string(before)))
		assert.True(t, strings.HasSuffix(string(after), content[b.largeTxAt:b.stopAt]), "the retry splices from the receiver position")
	})

	t.Run("a recorded end the source no longer has is dropped after failing once", func(t *testing.T) {
		j := newJobFixture(t)
		require.NoError(t, saveSpliceState(j.statePath(), spliceState{
			SourceHost: "mysql-0.mysql",
			SourceUUID: testSourceUUID,
			Start:      sourceCoord{File: "binlog.000004", Pos: j.src.position},
			End:        sourceCoord{File: "binlog.000003", Pos: 4},
			RelayLog:   "relay-bin.000002",
		}))

		require.ErrorIs(t, run(t.Context(), j.cfg), errFetchRefused)
		j.relay.assertUntouched(t)
		assert.NoFileExists(t, j.statePath(), "the next attempt must not resume from it again")

		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		require.NoError(t, run(t.Context(), j.cfg))
		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Greater(t, len(after), len(before), "the retry splices from the receiver position")
	})

	t.Run("a record survives fetched logs torn before their end", func(t *testing.T) {
		j := newJobFixture(t)
		require.NoError(t, os.WriteFile(filepath.Join(j.src.dir, "binlog.000005"),
			[]byte(magic+binlogEvent("whole-five")+tornEvent("half-five")), 0o644))
		state := spliceState{
			SourceHost: "mysql-0.mysql",
			SourceUUID: testSourceUUID,
			Start:      sourceCoord{File: "binlog.000004", Pos: j.src.position},
			End:        sourceCoord{File: "binlog.000004", Pos: j.src.position},
			RelayLog:   "relay-bin.000002",
		}
		require.NoError(t, saveSpliceState(j.statePath(), state))

		require.ErrorIs(t, run(t.Context(), j.cfg), errTornBinlog)

		assert.Equal(t, &state, j.state(t))
	})

	t.Run("a record survives a source that refuses the password", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.sourcePassword = func() (string, error) { return "wrong", nil }
		state := spliceState{
			SourceHost: "mysql-0.mysql",
			SourceUUID: testSourceUUID,
			Start:      sourceCoord{File: "binlog.000004", Pos: j.src.position},
			End:        sourceCoord{File: "binlog.000004", Pos: j.src.position},
			RelayLog:   "relay-bin.000002",
		}
		require.NoError(t, saveSpliceState(j.statePath(), state))

		require.ErrorContains(t, run(t.Context(), j.cfg), "401 Unauthorized")

		assert.Equal(t, &state, j.state(t))
	})

	t.Run("an unwritable state file only warns", func(t *testing.T) {
		j := newJobFixture(t)
		require.NoError(t, os.Mkdir(j.statePath(), 0o755))
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		require.NoError(t, run(t.Context(), j.cfg))

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.NotEqual(t, before, after)
		assert.Contains(t, jobLog(t, j.cfg.logDir), "WARNING: not recording the splice in "+j.statePath())
	})

	t.Run("a retry after a stand-down splices no orphan and refetches nothing", func(t *testing.T) {
		j := newJobFixture(t)
		b := realBinlogs[1]
		content := b.read(t)
		gtidEnd := eventEnd(content, b.largeTxAt)
		j.useRealBinlog(t, content, gtidEnd)
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		// attempt 1 carries the rest of the large transaction
		require.NoError(t, run(t.Context(), j.cfg))
		spliced, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		require.Equal(t, string(before)+content[gtidEnd:b.stopAt], string(spliced))
		assert.Equal(t, &spliceState{
			SourceHost: "mysql-0.mysql",
			SourceUUID: testSourceUUID,
			Start:      sourceCoord{File: "binlog.000004", Pos: uint64(gtidEnd)},
			End:        sourceCoord{File: "binlog.000004", Pos: uint64(b.stopAt)},
			GTIDs:      fromLargeTx(t, b),
			RelayLog:   "relay-bin.000002",
		}, j.state(t))

		// the receiver never reconnected, so attempt 2 reads the same stale position
		require.NoError(t, run(t.Context(), j.cfg))

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, spliced, after)
		assert.Contains(t, jobLog(t, j.cfg.logDir), "Resuming after the splice of an earlier attempt")
	})

	t.Run("a retry with no record splices no orphan", func(t *testing.T) {
		j := newJobFixture(t)
		b := realBinlogs[1]
		// the large transaction is the last one the splice relays
		content := b.read(t)[:b.largeTxAt+b.largeTxLen]
		gtidEnd := eventEnd(content, b.largeTxAt)
		j.useRealBinlog(t, content, gtidEnd)

		require.NoError(t, run(t.Context(), j.cfg))
		spliced, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		require.NoError(t, os.Remove(j.statePath()))

		// attempt 2's FLUSH RELAY LOGS closes relay-bin.000003, which becomes the splice target
		flushed := magic + relayRotate("relay-bin.000004")
		writeFile(t, j.relay.dir, "relay-bin.000003", []byte(flushed))
		writeFile(t, j.relay.dir, "relay-bin.000004", []byte(magic))
		writeIndex(t, j.relay.index, "./relay-bin.000001", "./relay-bin.000002", "./relay-bin.000003", "./relay-bin.000004")

		require.NoError(t, run(t.Context(), j.cfg))

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, string(spliced), string(after))
		three, err := os.ReadFile(filepath.Join(j.relay.dir, "relay-bin.000003"))
		require.NoError(t, err)
		assert.Equal(t, flushed, string(three))
	})

	t.Run("a retry with no record counts the dropped orphan in the recorded end", func(t *testing.T) {
		j := newJobFixture(t)
		b := realBinlogs[1]
		content := b.read(t)[:b.stopAt]
		gtidEnd := eventEnd(content, b.largeTxAt)
		j.useRealBinlog(t, content, gtidEnd)

		require.NoError(t, run(t.Context(), j.cfg))
		require.NoError(t, os.Remove(j.statePath()))

		writeFile(t, j.relay.dir, "relay-bin.000003", []byte(magic+relayRotate("relay-bin.000004")))
		writeFile(t, j.relay.dir, "relay-bin.000004", []byte(magic))
		writeIndex(t, j.relay.index, "./relay-bin.000001", "./relay-bin.000002", "./relay-bin.000003", "./relay-bin.000004")

		require.NoError(t, run(t.Context(), j.cfg))

		assert.Equal(t, sourceCoord{File: "binlog.000004", Pos: uint64(b.stopAt)}, j.state(t).End)
	})

	t.Run("a relay tail that cannot be read keeps an orphaned head out", func(t *testing.T) {
		j := newJobFixture(t)
		b := realBinlogs[1]
		content := b.read(t)
		gtidEnd := eventEnd(content, b.largeTxAt)
		j.useRealBinlog(t, content, gtidEnd)
		j.fake.positions.RelayLog = "relay-bin.000099"
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		err = run(t.Context(), j.cfg)

		require.ErrorIs(t, err, errOrphanTail)
		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, before, after, "the rest of a transaction whose start may be lost must not be spliced alone")
	})

	t.Run("a retry waits for what the recorded splice relayed", func(t *testing.T) {
		j := newJobFixture(t)
		b := realBinlogs[1]
		content := b.read(t)
		gtidEnd := eventEnd(content, b.largeTxAt)
		j.useRealBinlog(t, content, gtidEnd)
		require.NoError(t, run(t.Context(), j.cfg))
		recorded := j.state(t).GTIDs
		require.NotEmpty(t, recorded)

		j.fake.gtidAhead = recorded
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		err := run(ctx, j.cfg)

		require.ErrorIs(t, err, errRelayApplyTimeout, "the candidate has not executed the earlier splice yet")
		assert.Contains(t, jobLog(t, j.cfg.logDir), "Resuming after the splice of an earlier attempt")
	})

	// the receiver stays in binlog.000004 while the relay logs end with a
	// transaction from binlog.000005, so its position says nothing about that one
	t.Run("a retry with no record after a splice into the next source log", func(t *testing.T) {
		for _, tt := range []struct {
			name       string
			four, five realBinlog
		}{
			{name: "positions that would make the last transaction look incomplete", four: realBinlogs[3], five: realBinlogs[4]},
			{name: "positions that would complete it inside the orphan", four: realBinlogs[1], five: realBinlogs[0]},
		} {
			t.Run(tt.name, func(t *testing.T) {
				j := newJobFixture(t)
				four := tt.four.read(t)[:tt.four.largeTxAt+tt.four.largeTxLen]
				five := tt.five.read(t)[:tt.five.largeTxAt+tt.five.largeTxLen]
				gtidEnd := eventEnd(four, tt.four.largeTxAt)
				j.useRealBinlog(t, four, gtidEnd)
				writeFile(t, j.src.dir, "binlog.000005", []byte(five))
				writeIndex(t, filepath.Join(j.src.dir, "binlog.index"), "./binlog.000004", "./binlog.000005")

				require.NoError(t, run(t.Context(), j.cfg))
				spliced, err := os.ReadFile(j.relay.target)
				require.NoError(t, err)
				require.NoError(t, os.Remove(j.statePath()))

				require.NoError(t, run(t.Context(), j.cfg))

				after, err := os.ReadFile(j.relay.target)
				require.NoError(t, err)
				assert.False(t, strings.HasPrefix(string(after[len(spliced):]), four[gtidEnd:]),
					"the rest of the large transaction must not be spliced again")
			})
		}
	})

	t.Run("a retried attempt appends to the same log", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.sourcePassword = func() (string, error) { return "wrong", nil }

		require.ErrorContains(t, run(t.Context(), j.cfg), "fetch logs from source")
		require.ErrorContains(t, run(t.Context(), j.cfg), "fetch logs from source")

		got := jobLog(t, j.cfg.logDir)
		assert.Equal(t, 2, strings.Count(got, "=== Attempt started at "))
		assert.Equal(t, 2, strings.Count(got, "ERROR: fetch logs from source"))
	})

	t.Run("a partial event at the end of the newest log is dropped", func(t *testing.T) {
		j := newJobFixture(t)
		require.NoError(t, os.WriteFile(filepath.Join(j.src.dir, "binlog.000006"),
			[]byte(magic+binlogEvent("whole-six")+tornEvent("half-six")), 0o644))
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		require.NoError(t, run(t.Context(), j.cfg))

		assert.Equal(t, wantOps, j.fake.ops)

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, string(before)+string(rotateEvent("binlog.000004", j.src.position, sourceHeader{}))+binlogEvent("four-tail")+binlogEvent("whole-five")+binlogEvent("whole-six"),
			string(after), "everything up to the last whole event must still be spliced")
		j.relay.assertUntouched(t)
	})

	t.Run("a partial event in an earlier log stops the splice", func(t *testing.T) {
		j := newJobFixture(t)
		require.NoError(t, os.WriteFile(filepath.Join(j.src.dir, "binlog.000005"),
			[]byte(magic+binlogEvent("whole-five")+tornEvent("half-five")), 0o644))
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		err = run(t.Context(), j.cfg)

		require.ErrorIs(t, err, errTornBinlog)
		assert.Equal(t, []string{"StopReplication", "FlushRelayLogs", "GetSourceLogPos", "RelayLogPaths", "StartSQLThread"},
			j.fake.ops, "nothing reached the relay log, so the applier must be started again")

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, before, after, "a gap in the middle of the stream may not reach the relay log")
		j.relay.assertUntouched(t)
	})

	t.Run("a timed-out attempt still starts the applier again", func(t *testing.T) {
		j := newJobFixture(t)
		j.fake.positions.SourceLog = "binlog.000001" // purged from the source
		ctx, cancel := context.WithCancel(t.Context())
		j.fake.onStop = cancel

		require.ErrorContains(t, run(ctx, j.cfg), "fetch logs from source")

		assert.Equal(t, []string{"StopReplication", "FlushRelayLogs", "GetSourceLogPos", "RelayLogPaths", "StartSQLThread"}, j.fake.ops)
		assert.NoError(t, j.fake.startCtxErr, "the applier must be started on a context the attempt's deadline does not cancel")
	})

	t.Run("an applier that cannot be started again keeps the original error", func(t *testing.T) {
		j := newJobFixture(t)
		j.fake.flushErr = errors.New("access denied")
		j.fake.startErr = errors.New("boom")

		require.EqualError(t, run(t.Context(), j.cfg), "flush relay logs: access denied")

		assert.Equal(t, []string{"StopReplication", "FlushRelayLogs", "StartSQLThread"}, j.fake.ops)
		assert.Contains(t, jobLog(t, j.cfg.logDir), "WARNING: failed to start the SQL_THREAD this attempt stopped: boom")
	})

	t.Run("START REPLICA SQL_THREAD fails", func(t *testing.T) {
		j := newJobFixture(t)
		j.fake.startErr = errors.New("access denied")

		err := run(t.Context(), j.cfg)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "start SQL_THREAD")
		assert.Equal(t, wantOps, j.fake.ops)
		assert.Equal(t, 1, j.fake.calls, "only the pre-check; no point polling an applier that never started")
	})

	t.Run("an applier that never executes what it retrieved stops the promotion", func(t *testing.T) {
		j := newJobFixture(t)
		j.fake.statuses = []map[string]string{withGTIDs(applying("relay-bin.000002", 4, drainedState), "a:1", "")}
		// The fake answers the source watch and the drain alike; the source stays
		// down here, so only the drain asks.
		j.fake.gtidAhead = "a:1"
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		// The drain has no budget of its own: it runs until the job's deadline.
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		err = run(ctx, j.cfg)

		require.ErrorIs(t, err, errRelayApplyTimeout,
			"a candidate that never caught up must not be promoted")
		assert.Equal(t, wantOps, j.fake.ops)

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.NotEqual(t, before, after, "giving up on the wait must not undo the splice")
	})

	t.Run("a job torn down mid-wait does not report success", func(t *testing.T) {
		j := newJobFixture(t)
		j.fake.statuses = []map[string]string{applying("relay-bin.000002", 4, busyState)}

		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		// Call 1 is run's own pre-check, so cancel once the wait loop is polling.
		j.fake.onCall = func(calls int) {
			if calls >= 3 {
				cancel()
			}
		}

		err := run(ctx, j.cfg)

		require.Error(t, err, "a cancelled job must not exit 0")
		assert.Contains(t, err.Error(), "apply relay logs")
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("a splice already in progress stops this one", func(t *testing.T) {
		j := newJobFixture(t)
		held, err := failover.Lock(j.cfg.lockPath)
		require.NoError(t, err)
		t.Cleanup(func() { held.Close() }) //nolint:errcheck

		err = run(t.Context(), j.cfg)

		require.ErrorIs(t, err, failover.ErrLocked)
		assert.Empty(t, j.fake.ops, "replication must not be touched by a losing run")
		j.relay.assertUntouched(t)
	})

	t.Run("a source that is already back stops the failover before it starts", func(t *testing.T) {
		j := newJobFixture(t)
		j.source.up = []bool{true}
		j.fake.statuses[0]["Replica_IO_Running"] = "Yes"
		j.fake.statuses[0]["Replica_SQL_Running"] = "Yes"
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		err = run(t.Context(), j.cfg)

		require.ErrorIs(t, err, errSourceRecovered)
		assert.Empty(t, j.fake.ops, "replication must not be touched when there is nothing to fail over")
		assert.NoDirExists(t, j.cfg.stagingDir, "nothing was fetched")

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		j.relay.assertUntouched(t)

		released, err := failover.Lock(j.cfg.lockPath)
		require.NoError(t, err, "standing down must release the splice lock")
		t.Cleanup(func() { released.Close() }) //nolint:errcheck
	})

	t.Run("a source that bootstrapped as a replica is failed over past", func(t *testing.T) {
		j := newJobFixture(t)
		j.source.up = []bool{true}
		j.source.channel = map[string]string{"Source_Host": "mysql-1.mysql"}

		err := run(t.Context(), j.cfg)

		require.NoError(t, err)
		assert.Equal(t, wantOps, j.fake.ops, "the salvage must run as if the source were still dead")
	})

	t.Run("a probe stands down when the source is back", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.probe = true
		j.source.up = []bool{true}
		j.fake.statuses[0]["Replica_IO_Running"] = "Yes"
		j.fake.statuses[0]["Replica_SQL_Running"] = "Yes"

		err := run(t.Context(), j.cfg)

		require.ErrorIs(t, err, errSourceRecovered)
		assert.Empty(t, j.fake.ops)
	})

	t.Run("a probe touches nothing when the source is still dead", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.probe = true

		err := run(t.Context(), j.cfg)

		require.NoError(t, err)
		assert.Empty(t, j.fake.ops, "a probe must not stop replication")
		j.relay.assertUntouched(t)
	})

	t.Run("a probe after a completed splice hands the replica back", func(t *testing.T) {
		j := newJobFixture(t)
		j.cfg.probe = true
		j.source.up = []bool{true}
		// What a splice leaves behind: the applier drained, the receiver down.
		j.fake.statuses[0]["Replica_IO_Running"] = "No"
		j.fake.statuses[0]["Replica_SQL_Running"] = "Yes"

		err := run(t.Context(), j.cfg)

		require.ErrorIs(t, err, errSourceRecovered)
		assert.Equal(t, []string{"StartReplicaThreads"}, j.fake.ops,
			"the receiver the splice left down has to be started again")
		j.relay.assertUntouched(t)
	})

	t.Run("a replica a failed attempt left stopped is started again", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			io, sql string
		}{
			{name: "both threads down", io: "No", sql: "No"},
			{name: "applier down", io: "Yes", sql: "No"},
			{name: "receiver down", io: "No", sql: "Yes"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				j := newJobFixture(t)
				j.source.up = []bool{true}
				j.fake.statuses[0]["Replica_IO_Running"] = tt.io
				j.fake.statuses[0]["Replica_SQL_Running"] = tt.sql

				err := run(t.Context(), j.cfg)

				require.ErrorIs(t, err, errSourceRecovered)
				assert.Equal(t, []string{"StartReplicaThreads"}, j.fake.ops,
					"the replica may not be left stopped just because we are standing down")
			})
		}
	})

	t.Run("a source that comes back mid-drain gets the replica handed back", func(t *testing.T) {
		j := newJobFixture(t)
		// The pre-check dial finds it still dead; every dial after that answers.
		j.source.up = []bool{false, true}
		j.fake.statuses = []map[string]string{{
			"Replica_SQL_Running":       "Yes",
			"Replica_SQL_Running_State": busyState,
			"Relay_Log_File":            "relay-bin.000002",
			"Relay_Log_Pos":             "4",
			"Replica_IO_Running":        "Yes",
			"Source_Host":               "mysql-0.mysql",
		}}
		before, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)

		err = run(t.Context(), j.cfg)

		require.ErrorIs(t, err, errSourceRecovered, "an applier that never drained must not be promoted")
		assert.Equal(t, append(slices.Clone(wantOps), "StartReplicaThreads"), j.fake.ops,
			"the stand-down has to happen after the splice, not instead of it")

		after, err := os.ReadFile(j.relay.target)
		require.NoError(t, err)
		assert.NotEqual(t, before, after, "the splice stays for the applier to work through")
		assert.NoDirExists(t, j.cfg.stagingDir, "standing down must not leave the staged logs behind")
	})

	t.Run("a source missing transactions we hold is promoted past", func(t *testing.T) {
		j := newJobFixture(t)
		j.source.up = []bool{true}
		j.fake.gtidAhead = "b7b097e0-1111-1111-1111-111111111111:50147-123853"

		require.NoError(t, run(t.Context(), j.cfg),
			"only a promotion keeps transactions the source lost")

		assert.Equal(t, wantOps, j.fake.ops)

		dials, _ := j.source.count()
		assert.Positive(t, dials, "the source has to be probed for this to mean anything")
	})

	t.Run("the applier reports a failure", func(t *testing.T) {
		j := newJobFixture(t)
		j.fake.statuses = []map[string]string{{
			"Replica_SQL_Running": "Yes",
			"Last_SQL_Error":      "Error 1062: Duplicate entry",
		}}

		err := run(t.Context(), j.cfg)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "apply relay logs")
		assert.Contains(t, err.Error(), "Duplicate entry")
		assert.FileExists(t, filepath.Join(j.cfg.stagingDir, "binlog.000005"), "a failed apply keeps the staged logs to look into")
	})
}

func TestParseFlags(t *testing.T) {
	origFlags, origArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = origFlags, origArgs })

	flag.CommandLine = flag.NewFlagSet(origArgs[0], flag.ContinueOnError)
	os.Args = []string{"failover", "-source", "mysql-1.mysql"}

	f := parseFlags()

	assert.Equal(t, "mysql-1.mysql", f.source)
	assert.True(t, f.wait, "the job waits for the applier unless told not to")
	assert.False(t, f.probe, "the job fetches unless told only to look")
	assert.Equal(t, sourceLogsDir, f.stagingDir, "the staging dir defaults to the path in the container")
	assert.Equal(t, sourceStallTimeout, f.stallTimeout)
	assert.Equal(t, jobTimeout, f.timeout, "the job bounds the fetch and the drain together")
}

func TestProductionConfig(t *testing.T) {
	cfg := config(flags{source: "mysql-1.mysql", stagingDir: "/tmp/source-logs", wait: true, probe: true,
		stallTimeout: 2 * time.Minute, timeout: 5 * time.Minute})

	require.NotNil(t, cfg.newDatabase)
	require.NotNil(t, cfg.sourceURL)
	require.NotNil(t, cfg.sourcePassword)
	assert.Equal(t, sourceStreamURL("mysql-1.mysql"), cfg.sourceURL("mysql-1.mysql"))
	assert.Equal(t, "mysql-1.mysql", cfg.source)
	assert.Equal(t, "/tmp/source-logs", cfg.stagingDir)
	assert.Equal(t, mysql.DataMountPath, cfg.logDir)
	assert.Equal(t, failover.LockPath, cfg.lockPath)
	assert.True(t, cfg.wait)
	assert.True(t, cfg.probe)
	require.NotNil(t, cfg.newSourceDB)
	assert.Equal(t, sourceProbePoll, cfg.sourcePoll)
	assert.Equal(t, sourceProbeTimeout, cfg.sourceTimeout)
	assert.Equal(t, receiverWait, cfg.receiverWait)
	assert.Positive(t, cfg.sourcePoll)
	assert.Equal(t, relayLogApplyPoll, cfg.applyPoll)
	assert.Equal(t, 2*time.Minute, cfg.stallTimeout)
	assert.Positive(t, cfg.applyPoll)
}

// useRealBinlog makes content the source's only binary log and leaves the relay
// logs holding its first relayed bytes, the receiver having read that far
func (j *jobFixture) useRealBinlog(t *testing.T, content string, relayed int) {
	t.Helper()

	for _, name := range []string{"binlog.000005", "binlog.000006"} {
		require.NoError(t, os.Remove(filepath.Join(j.src.dir, name)))
	}
	writeFile(t, j.src.dir, "binlog.000004", []byte(content))
	writeIndex(t, filepath.Join(j.src.dir, "binlog.index"), "./binlog.000004")
	writeFile(t, j.relay.dir, "relay-bin.000002", []byte(content[:relayed]+relayRotate("relay-bin.000003")))
	j.fake.positions.SourcePos = uint64(relayed)
}

// jobLog returns the log file the runs in dir wrote.
func (j *jobFixture) statePath() string {
	return filepath.Join(j.cfg.logDir, spliceStateFile)
}

func (j *jobFixture) state(t *testing.T) *spliceState {
	t.Helper()

	s, err := loadSpliceState(j.statePath())
	require.NoError(t, err)

	return s
}

func jobLog(t *testing.T, dir string) string {
	t.Helper()

	logs, err := filepath.Glob(filepath.Join(dir, "failover*.log"))
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(dir, logFileName)}, logs)

	b, err := os.ReadFile(logs[0])
	require.NoError(t, err)

	return string(b)
}
