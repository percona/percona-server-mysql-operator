package util

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTruncate(t *testing.T) {
	tests := map[string]struct {
		s        string
		maxBytes int
		want     string
	}{
		"shorter than the limit": {s: "app.t1", maxBytes: 10, want: "app.t1"},
		"exactly the limit":      {s: "app.t1", maxBytes: 6, want: "app.t1"},
		"longer than the limit":  {s: "app.t1, app.t2", maxBytes: 6, want: "app.t1..."},
		"cut inside a rune":      {s: "αβγ", maxBytes: 3, want: "α..."},
		"empty":                  {s: "", maxBytes: 0, want: ""},
		"long ascii":             {s: strings.Repeat("x", 10000), maxBytes: 3072, want: strings.Repeat("x", 3072) + "..."},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, Truncate(tc.s, tc.maxBytes))
		})
	}
}
