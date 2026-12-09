package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/pkg/errors"
)

// runFailovers prints every source whose failover the hook is still timing,
// one per line, with the moment its failure was first seen and, once an
// attempt picked one, the replica it promotes. The operator reads it to tell a
// failover that is still within its timeout from one that gave up.
func runFailovers(_ context.Context, _ []string) error {
	seen, err := newGate().failovers()
	if err != nil {
		return err
	}

	for _, source := range slices.Sorted(maps.Keys(seen)) {
		line := source + " " + seen[source].first.Format(time.RFC3339Nano)
		if seen[source].candidate != "" {
			line += " " + seen[source].candidate
		}
		fmt.Println(line)
	}

	return nil
}

// failovers returns the mark of each source being timed. It runs beside the
// hook, so it leaves stale marks for the hook to clear.
func (g *gate) failovers() (map[string]seenMark, error) {
	dir := filepath.Join(g.dir, seenDir)

	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Wrapf(err, "read %s", dir)
	}

	seen := make(map[string]seenMark, len(entries))
	for _, e := range entries {
		mark, ok, _, err := g.readSeen(e.Name())
		if err != nil {
			return nil, err
		}
		if ok {
			seen[e.Name()] = mark
		}
	}

	return seen, nil
}
