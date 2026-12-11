package mysqlsh

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCreateReplicaClusterCmd(t *testing.T) {
	cmd := createReplicaClusterCmd("clusterset:p%40ss@cluster1-host", "34.93.71.0", 3306, "pscluster2", "clone")

	for _, want := range []string{
		"shell.options['dba.connectivityChecks'] = false;",
		"var target = mysql.getClassicSession('clusterset:p%40ss@34.93.71.0:3306');",
		"throw new Error('34.93.71.0:3306 advertises ' + reportHost + ' but has not set group_replication_local_address yet');",
		"var opts = {recoveryMethod: 'clone', manualStartOnBoot: true};",
		"dba.getCluster().getClusterSet().createReplicaCluster('34.93.71.0:3306', 'pscluster2', opts);",
	} {
		assert.Contains(t, cmd, want)
	}
	assert.NotContains(t, cmd, "%!", "fmt verb mismatch in script template")
}
