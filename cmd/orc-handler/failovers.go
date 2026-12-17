package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/pkg/errors"
)

// runFailovers prints every source whose failover the hook is still timing,
// one per line, with the moment its failure was first seen, the timeout and
// policy the failover runs under and, once an attempt picked one, the replica
// it promotes. the operator reads it to tell a failover that is still within
// its timeout from one that gave up
func runFailovers(_ context.Context, _ []string) error {
	timed, err := newGate().failovers()
	if err != nil {
		return err
	}

	for _, source := range slices.Sorted(maps.Keys(timed)) {
		line := source + " " + timed[source].mark.String()
		if timed[source].candidate != "" {
			line += " " + timed[source].candidate
		}
		fmt.Println(line)
	}

	return nil
}

// timedFailover is what the hook keeps about a source it is timing
type timedFailover struct {
	mark      seen
	candidate string
}

// failovers returns every source being timed. It runs beside the hook, so it
// leaves stale marks for the hook to clear.
func (g *gate) failovers() (map[string]timedFailover, error) {
	dir := filepath.Join(g.dir, seenDir)

	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Wrapf(err, "read %s", dir)
	}

	timed := make(map[string]timedFailover, len(entries))
	for _, e := range entries {
		mark, ok, _, err := g.readSeen(e.Name())
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}

		candidate, err := g.candidate(e.Name())
		if err != nil {
			return nil, err
		}
		timed[e.Name()] = timedFailover{mark: mark, candidate: candidate}
	}

	return timed, nil
}
