package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFailovers(t *testing.T) {
	t.Run("nothing timed yet", func(t *testing.T) {
		g := testGate(t)

		got, err := g.failovers()

		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("lists when each source was first seen", func(t *testing.T) {
		g := testGate(t)
		first, _, err := g.markSeen(source)
		require.NoError(t, err)
		_, _, err = g.markSeen(source)
		require.NoError(t, err)

		got, err := g.failovers()

		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.True(t, first.Equal(got[source]), "want %s, got %s", first, got[source])
	})

	t.Run("leaves out a mark gone idle", func(t *testing.T) {
		g := testGate(t)
		g.idle = time.Millisecond
		_, _, err := g.markSeen(source)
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
		_, _, err := g.markSeen(source)
		require.NoError(t, err)
		require.NoError(t, g.clearSeen(source))

		got, err := g.failovers()

		require.NoError(t, err)
		assert.Empty(t, got)
	})
}
