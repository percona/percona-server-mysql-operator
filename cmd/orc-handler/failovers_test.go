package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

func TestFailoverLineIsReadByTheOperator(t *testing.T) {
	const uuid = "fcc71086-fadd-11f1-98b4-a8a159366a35"

	for name, candidate := range map[string]string{
		"no candidate yet":   "",
		"a candidate picked": "cluster1-mysql-2",
	} {
		t.Run(name, func(t *testing.T) {
			g := testGate(t)
			mark, _, err := g.markSeen(source, testTimeout, testPolicy, uuid)
			require.NoError(t, err)
			if candidate != "" {
				_, err = g.recordCandidate(source, candidate)
				require.NoError(t, err)
			}
			timed, err := g.failovers()
			require.NoError(t, err)

			got, err := orchestrator.ParseFailovers(failoverLine(source, timed[source]))

			require.NoError(t, err)
			require.Contains(t, got, source)
			assert.True(t, mark.first.Equal(got[source].FirstSeen))
			assert.Equal(t, testTimeout, got[source].Timeout)
			assert.Equal(t, testPolicy, got[source].Policy)
			assert.Equal(t, candidate, got[source].Candidate)
		})
	}
}

func TestFailovers(t *testing.T) {
	t.Run("nothing timed yet", func(t *testing.T) {
		g := testGate(t)

		got, err := g.failovers()

		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("lists when each source was first seen", func(t *testing.T) {
		g := testGate(t)
		first, _, err := g.markSeen(source, testTimeout, testPolicy, "")
		require.NoError(t, err)
		_, _, err = g.markSeen(source, testTimeout, testPolicy, "")
		require.NoError(t, err)

		got, err := g.failovers()

		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.True(t, first.first.Equal(got[source].mark.first), "want %s, got %s", first, got[source].mark)
		assert.Equal(t, testTimeout, got[source].mark.timeout)
		assert.Equal(t, testPolicy, got[source].mark.policy)
		assert.Empty(t, got[source].candidate)
	})

	t.Run("lists the candidate once an attempt picked one", func(t *testing.T) {
		g := testGate(t)
		first, _, err := g.markSeen(source, testTimeout, testPolicy, "")
		require.NoError(t, err)
		_, err = g.recordCandidate(source, "cluster1-mysql-2")
		require.NoError(t, err)

		got, err := g.failovers()

		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.True(t, first.first.Equal(got[source].mark.first), "want %s, got %s", first, got[source].mark)
		assert.Equal(t, "cluster1-mysql-2", got[source].candidate)
	})

	t.Run("leaves out a mark gone idle", func(t *testing.T) {
		g := testGate(t)
		g.idle = time.Millisecond
		_, _, err := g.markSeen(source, testTimeout, testPolicy, "")
		require.NoError(t, err)

		time.Sleep(10 * time.Millisecond)

		got, err := g.failovers()

		require.NoError(t, err)
		assert.Empty(t, got)
		_, err = os.Stat(filepath.Join(g.dir, seenDir, source))
		assert.NoError(t, err, "only the hook clears marks")
	})

	t.Run("leaves out a mark it cannot read", func(t *testing.T) {
		g := testGate(t)
		require.NoError(t, g.write(seenDir, source, []byte("garbage")))

		got, err := g.failovers()

		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("leaves out a cleared mark", func(t *testing.T) {
		g := testGate(t)
		_, _, err := g.markSeen(source, testTimeout, testPolicy, "")
		require.NoError(t, err)
		require.NoError(t, g.clearSeen(source))

		got, err := g.failovers()

		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

func TestRecordCandidate(t *testing.T) {
	t.Run("reports the first and a changed candidate", func(t *testing.T) {
		g := testGate(t)
		first, _, err := g.markSeen(source, testTimeout, testPolicy, "")
		require.NoError(t, err)

		for _, step := range []struct {
			candidate string
			changed   bool
		}{
			{"cluster1-mysql-1", true},
			{"cluster1-mysql-1", false},
			{"cluster1-mysql-2", true},
		} {
			changed, err := g.recordCandidate(source, step.candidate)
			require.NoError(t, err)
			assert.Equal(t, step.changed, changed, "candidate %s", step.candidate)
		}

		at, ok, err := g.firstSeen(source)
		require.NoError(t, err)
		require.True(t, ok)
		assert.True(t, first.first.Equal(at.first), "the candidate must not move the clock: want %s, got %s", first, at)
	})

	t.Run("does not report a candidate it failed to store", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes to read-only directories")
		}
		g := testGate(t)
		markSeen(t, g, source)
		dir := filepath.Join(g.dir, candidateDir)
		require.NoError(t, os.MkdirAll(dir, 0o555))
		t.Cleanup(func() { os.Chmod(dir, 0o755) }) //nolint:errcheck

		changed, err := g.recordCandidate(source, "cluster1-mysql-1")

		require.ErrorContains(t, err, "permission denied")
		assert.False(t, changed)
	})

	t.Run("never touches the clock", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		require.NoError(t, g.clearSeen(source))

		_, err := g.recordCandidate(source, "cluster1-mysql-1")

		require.NoError(t, err)
		_, err = os.Stat(filepath.Join(g.dir, seenDir, source))
		assert.True(t, os.IsNotExist(err), "want no mark, got %v", err)
	})

	t.Run("a new clock starts without a candidate", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		_, err := g.recordCandidate(source, "cluster1-mysql-1")
		require.NoError(t, err)
		require.NoError(t, g.clearSeen(source))

		markSeen(t, g, source)

		got, err := g.candidate(source)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("clearing the clock clears the candidate", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		_, err := g.recordCandidate(source, "cluster1-mysql-1")
		require.NoError(t, err)

		require.NoError(t, g.clearSeen(source))

		got, err := g.candidate(source)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("a new clock drops a candidate left without one", func(t *testing.T) {
		g := testGate(t)
		_, err := g.recordCandidate(source, "cluster1-mysql-1")
		require.NoError(t, err)

		markSeen(t, g, source)

		got, err := g.candidate(source)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("clearing every mark clears the candidates", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		_, err := g.recordCandidate(source, "cluster1-mysql-1")
		require.NoError(t, err)

		require.NoError(t, g.clearAllSeen())

		got, err := g.candidate(source)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("leaves no temporary files behind", func(t *testing.T) {
		g := testGate(t)
		markSeen(t, g, source)
		_, err := g.recordCandidate(source, "cluster1-mysql-1")
		require.NoError(t, err)

		entries, err := os.ReadDir(g.dir)
		require.NoError(t, err)
		for _, e := range entries {
			assert.False(t, strings.HasPrefix(e.Name(), ".mark-"), "left behind %s", e.Name())
		}
	})
}
