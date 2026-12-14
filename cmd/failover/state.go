package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"

	"github.com/percona/percona-server-mysql-operator/pkg/mysql/gtid"
)

const spliceStateFile = "failover-splice.json"

// spliceState records the last splice, so a retry whose receiver never moved
// since does not fetch and splice the same range again
type spliceState struct {
	SourceHost string `json:"source_host"`
	// SourceUUID tells a re-provisioned source apart from the one the range came from
	SourceUUID string `json:"source_uuid"`
	// Start is the receiver position the fetch was cut at
	Start sourceCoord `json:"start"`
	// End is where the spliced range ended, a transaction boundary
	End   sourceCoord `json:"end"`
	GTIDs string      `json:"gtids"`
	// RelayLog is the relay log the range was spliced into
	RelayLog string `json:"relay_log"`
}

func loadSpliceState(path string) (*spliceState, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	var s spliceState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	return &s, nil
}

func saveSpliceState(path string, s spliceState) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck

	if _, err := tmp.Write(b); err != nil {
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
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}

	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close() //nolint:errcheck

	return d.Sync()
}

func removeSpliceState(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("WARNING: remove %s: %v", path, err)
	}
}

// resumes reports whether the receiver is still where it was when s was recorded
func (s *spliceState) resumes(host, uuid string, at sourceCoord) bool {
	return s != nil && s.SourceHost == host && s.SourceUUID == uuid && s.Start == at
}

// spliceEnd is where the spliced logs end in the source's binary logs; first is
// where the first of them starts
func spliceEnd(sourceLogs []string, first sourceCoord) (sourceCoord, error) {
	last := sourceLogs[len(sourceLogs)-1]
	fi, err := os.Stat(last)
	if err != nil {
		return sourceCoord{}, err
	}

	if len(sourceLogs) == 1 {
		return sourceCoord{File: first.File, Pos: first.Pos + uint64(fi.Size())}, nil
	}

	return sourceCoord{File: filepath.Base(last), Pos: uint64(fi.Size())}, nil
}

// delivered reports whether the recorded range is still in the relay logs or
// already applied: relay log recovery throws spliced relay logs away and puts
// the receiver back where the splice started
func (s *spliceState) delivered(relayLogs relayIndex, executed string) bool {
	if relayLogs.place(s.RelayLog) >= 0 {
		return true
	}

	recorded, err := gtid.Parse(s.GTIDs)
	if err != nil {
		return false
	}
	done, err := gtid.Parse(executed)
	if err != nil {
		return false
	}

	return recorded.Subtract(done).IsEmpty()
}
