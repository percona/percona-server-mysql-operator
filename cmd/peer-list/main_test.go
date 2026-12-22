package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestKeepMissing(t *testing.T) {
	all := sets.New("a", "b", "c")
	short := sets.New("a", "b")

	t.Run("no limit removes at once", func(t *testing.T) {
		assert.Equal(t, short, keepMissing(all, short, map[string]int{}, 0))
	})

	t.Run("removed after more than limit misses in a row", func(t *testing.T) {
		missed := map[string]int{}
		assert.Equal(t, all, keepMissing(all, short, missed, 2))
		assert.Equal(t, all, keepMissing(all, short, missed, 2))
		assert.Equal(t, short, keepMissing(all, short, missed, 2))
	})

	t.Run("a full answer resets the count", func(t *testing.T) {
		missed := map[string]int{}
		for range 10 {
			assert.Equal(t, all, keepMissing(all, short, missed, 1))
			assert.Equal(t, all, keepMissing(all, all, missed, 1))
		}
	})

	t.Run("new peers are reported at once", func(t *testing.T) {
		assert.Equal(t, all, keepMissing(short, sets.New("a", "c"), map[string]int{}, 1))
	})

	t.Run("empty answer keeps peers up to the limit", func(t *testing.T) {
		missed := map[string]int{}
		assert.Equal(t, all, keepMissing(all, sets.New[string](), missed, 1))
		assert.Empty(t, keepMissing(all, sets.New[string](), missed, 1))
	})
}

func TestKnownPeers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peers")

	peers, err := readKnownPeers(path)
	require.NoError(t, err)
	assert.Empty(t, peers)

	all := sets.New("a", "b", "c")
	require.NoError(t, writeKnownPeers(path, all))

	peers, err = readKnownPeers(path)
	require.NoError(t, err)
	assert.Equal(t, all, peers)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "a\nb\nc\n", string(data))
}
