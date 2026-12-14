package scripts

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// splitParams separates the params line that NewCreateReplica puts in front of
// the embedded script and decodes it.
func splitParams(t *testing.T, cmd string) (map[string]string, string) {
	t.Helper()

	firstLine, script, ok := strings.Cut(cmd, "\n")
	require.True(t, ok)
	require.True(t, strings.HasPrefix(firstLine, "var params = "), firstLine)
	require.True(t, strings.HasSuffix(firstLine, ";"), firstLine)

	var params map[string]string
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(firstLine, "var params = "), ";")), &params))
	return params, script
}

func TestNewCreateReplica(t *testing.T) {
	cmd := NewCreateReplica("34.93.71.0:3306", "clusterset:p%40ss@34.93.71.0:3306", "o'brien", "clone")

	params, script := splitParams(t, cmd)
	assert.Equal(t, map[string]string{
		"target":         "34.93.71.0:3306",
		"targetURI":      "clusterset:p%40ss@34.93.71.0:3306",
		"clusterName":    "o'brien",
		"recoveryMethod": "clone",
	}, params)

	assert.Equal(t, createReplicaClusterScript, script)
	for _, want := range []string{
		"var target = mysql.getClassicSession(params.targetURI);",
		"var advertises = advertisesExternalAddress(target);",
		"var primaryAdvertises = advertisesExternalAddress(session);",
		"if (advertises || primaryAdvertises) {\n\tshell.options['dba.connectivityChecks'] = false;\n}",
		"var opts = {recoveryMethod: params.recoveryMethod, manualStartOnBoot: true};",
		"dba.getCluster().getClusterSet().createReplicaCluster(params.target, params.clusterName, opts);",
	} {
		assert.Contains(t, script, want)
	}

	// The check must stay on unless one side advertises, so it is never
	// disabled unconditionally.
	assert.NotContains(t, script, "\nshell.options['dba.connectivityChecks'] = false;")
}
