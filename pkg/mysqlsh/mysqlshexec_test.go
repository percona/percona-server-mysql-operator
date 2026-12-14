package mysqlsh

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateReplicaClusterCmd(t *testing.T) {
	tests := map[string]struct {
		uri           string
		wantTargetURI string
	}{
		"credentials from the session URI": {
			uri:           "clusterset:p%40ss@cluster1-host",
			wantTargetURI: "clusterset:p%40ss@34.93.71.0:3306",
		},
		"an @ in the password is percent-encoded, so the last @ splits off the host": {
			uri:           "clusterset:a%40b%40c@cluster1-host:3306",
			wantTargetURI: "clusterset:a%40b%40c@34.93.71.0:3306",
		},
		"URI without credentials": {
			uri:           "cluster1-host",
			wantTargetURI: "34.93.71.0:3306",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cmd := createReplicaClusterCmd(tt.uri, "34.93.71.0", 3306, "pscluster2", "clone")

			firstLine, _, ok := strings.Cut(cmd, "\n")
			require.True(t, ok)
			var params map[string]string
			require.NoError(t, json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(firstLine, "var params = "), ";")), &params))

			assert.Equal(t, map[string]string{
				"target":         "34.93.71.0:3306",
				"targetURI":      tt.wantTargetURI,
				"clusterName":    "pscluster2",
				"recoveryMethod": "clone",
			}, params)
		})
	}
}
