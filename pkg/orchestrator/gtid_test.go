package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCountGTIDs(t *testing.T) {
	tests := map[string]struct {
		set        string
		want       uint64
		wantErrMsg string
	}{
		"empty":             {set: "", want: 0},
		"single interval":   {set: "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-160", want: 160},
		"single gtid":       {set: "3e11fa47-71ca-11e1-9e33-c80aa9429562:7", want: 1},
		"several intervals": {set: "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5:7-9", want: 8},
		"several sources with newline": {
			set:  "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5,\n4e11fa47-71ca-11e1-9e33-c80aa9429562:1-3",
			want: 8,
		},
		"tagged gtids": {set: "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5:mytag:1-2", want: 7},
		"no intervals": {set: "3e11fa47-71ca-11e1-9e33-c80aa9429562", wantErrMsg: "invalid GTID set"},
		"bad end":      {set: "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-x", wantErrMsg: "parse GTID interval"},
		"bad single":   {set: "3e11fa47-71ca-11e1-9e33-c80aa9429562:7x", wantErrMsg: "parse GTID interval"},
		"reversed":     {set: "3e11fa47-71ca-11e1-9e33-c80aa9429562:9-1", wantErrMsg: "invalid GTID interval"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := countGTIDs(tt.set)
			if tt.wantErrMsg != "" {
				require.ErrorContains(t, err, tt.wantErrMsg)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestInstanceGTIDCount(t *testing.T) {
	tests := map[string]struct {
		set  string
		want uint64
	}{
		"valid":     {set: "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-160", want: 160},
		"empty":     {set: "", want: 0},
		"malformed": {set: "garbage", want: 0},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, (&Instance{ExecutedGtidSet: tt.set}).gtidCount())
		})
	}
}
