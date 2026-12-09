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
// one per line, with the moment its failure was first seen. The operator
// reads it to tell a failover that is still within its timeout from one that
// gave up.
func runFailovers(_ context.Context, _ []string) error {
	seen, err := newGate().failovers()
	if err != nil {
		return err
	}

	for _, source := range slices.Sorted(maps.Keys(seen)) {
		fmt.Println(source, seen[source].Format(time.RFC3339Nano))
	}

	return nil
}

// failovers returns when the failure of each source was first seen. It runs
// beside the hook, so it leaves stale marks for the hook to clear.
func (g *gate) failovers() (map[string]time.Time, error) {
	dir := filepath.Join(g.dir, seenDir)

	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Wrapf(err, "read %s", dir)
	}

	seen := make(map[string]time.Time, len(entries))
	for _, e := range entries {
		first, ok, _, err := g.readSeen(e.Name())
		if err != nil {
			return nil, err
		}
		if ok {
			seen[e.Name()] = first
		}
	}

	return seen, nil
}
