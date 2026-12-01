package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpliceState(t *testing.T) {
	saved := spliceState{
		SourceHost: "mysql-0.mysql",
		SourceUUID: testSourceUUID,
		Start:      sourceCoord{File: "binlog.000004", Pos: 1234},
		End:        sourceCoord{File: "binlog.000006", Pos: 5678},
		GTIDs:      "ee61b2b7-c64f-11f1-b6f6-a8a159366a35:5-8",
	}

	t.Run("round-trips", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), spliceStateFile)

		require.NoError(t, saveSpliceState(path, saved))
		got, err := loadSpliceState(path)

		require.NoError(t, err)
		assert.Equal(t, &saved, got)
	})

	t.Run("a save replaces the last one", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), spliceStateFile)
		require.NoError(t, saveSpliceState(path, spliceState{SourceHost: "other"}))

		require.NoError(t, saveSpliceState(path, saved))
		got, err := loadSpliceState(path)

		require.NoError(t, err)
		assert.Equal(t, &saved, got)
		entries, err := os.ReadDir(filepath.Dir(path))
		require.NoError(t, err)
		assert.Len(t, entries, 1, "no temp file may stay behind")
	})

	t.Run("a missing file is no state", func(t *testing.T) {
		got, err := loadSpliceState(filepath.Join(t.TempDir(), spliceStateFile))

		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("a garbled file is an error naming it", func(t *testing.T) {
		path := writeFile(t, t.TempDir(), spliceStateFile, []byte("{not json"))

		_, err := loadSpliceState(path)

		require.ErrorContains(t, err, "parse "+path+": ")
	})

	t.Run("a save into a missing dir fails", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "absent", spliceStateFile)

		require.ErrorContains(t, saveSpliceState(path, saved), "no such file or directory")
	})

	t.Run("remove", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), spliceStateFile)
		require.NoError(t, saveSpliceState(path, saved))

		removeSpliceState(path)
		assert.NoFileExists(t, path)

		removeSpliceState(path)
	})

	at := sourceCoord{File: "binlog.000004", Pos: 1234}
	tests := map[string]struct {
		state *spliceState
		host  string
		uuid  string
		at    sourceCoord
		want  bool
	}{
		"same source and start":    {&saved, "mysql-0.mysql", testSourceUUID, at, true},
		"other host":               {&saved, "mysql-1.mysql", testSourceUUID, at, false},
		"re-provisioned source":    {&saved, "mysql-0.mysql", "ee61b2b7-c64f-11f1-b6f6-a8a159366a35", at, false},
		"source uuid not reported": {&saved, "mysql-0.mysql", "", at, false},
		"other file":               {&saved, "mysql-0.mysql", testSourceUUID, sourceCoord{File: "binlog.000005", Pos: 1234}, false},
		"other pos":                {&saved, "mysql-0.mysql", testSourceUUID, sourceCoord{File: "binlog.000004", Pos: 1235}, false},
		"no state":                 {nil, "mysql-0.mysql", testSourceUUID, at, false},
	}
	for name, tt := range tests {
		t.Run("resumes: "+name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.state.resumes(tt.host, tt.uuid, tt.at))
		})
	}
}

func TestSpliceEnd(t *testing.T) {
	first := sourceCoord{File: "binlog.000004", Pos: 1234}

	t.Run("one log ends inside the file it started in", func(t *testing.T) {
		logs := stagedLogs(t, binlogEvent("four-tail"))

		got, err := spliceEnd(logs, first)

		require.NoError(t, err)
		assert.Equal(t, sourceCoord{File: "binlog.000004", Pos: 1234 + uint64(len(binlogEvent("four-tail")))}, got)
	})

	t.Run("several logs end at the size of the last", func(t *testing.T) {
		logs := stagedLogs(t, binlogEvent("four-tail"), binlogEvent("whole-five"), binlogEvent("whole-six"))

		got, err := spliceEnd(logs, first)

		require.NoError(t, err)
		assert.Equal(t, sourceCoord{File: "binlog.000006", Pos: uint64(len(magic + binlogEvent("whole-six")))}, got)
	})

	t.Run("a missing log", func(t *testing.T) {
		_, err := spliceEnd([]string{filepath.Join(t.TempDir(), "binlog.000004")}, first)

		require.ErrorContains(t, err, "no such file or directory")
	})
}

func TestSpliceStateDelivered(t *testing.T) {
	relayLogs := relayIndex{"/var/lib/mysql/relay-bin.000002", "/var/lib/mysql/relay-bin.000003"}
	const recorded = "ee61b2b7-c64f-11f1-b6f6-a8a159366a35:5-8"

	tests := map[string]struct {
		relayLog string
		executed string
		want     bool
	}{
		"its relay log is still there":          {"relay-bin.000002", "", true},
		"its relay log was purged once applied": {"relay-bin.000001", "ee61b2b7-c64f-11f1-b6f6-a8a159366a35:1-9", true},
		"its relay log is gone, not applied":    {"relay-bin.000001", "ee61b2b7-c64f-11f1-b6f6-a8a159366a35:1-6", false},
		"unparsable executed set":               {"relay-bin.000001", "garbage", false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &spliceState{RelayLog: tt.relayLog, GTIDs: recorded}

			assert.Equal(t, tt.want, s.delivered(relayLogs, tt.executed))
		})
	}
}
