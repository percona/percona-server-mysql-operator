package scripts

import (
	_ "embed"
	"encoding/json"
)

// createReplicaClusterScript is the mysqlsh JavaScript that adds an instance
// to the ClusterSet as a new replica cluster. It reads its arguments from a
// params object that NewCreateReplica defines in front of it.
//
//go:embed create_replica.js
var createReplicaClusterScript string

// NewCreateReplica returns the mysqlsh script that adds the instance at target
// to the ClusterSet as a new replica cluster. The arguments are passed as a
// JSON object on the first line, so they are quoted safely whatever characters
// they contain.
func NewCreateReplica(
	target,
	targetURI,
	clusterName,
	recoveryMethod string,
) string {
	params := map[string]string{
		"target":         target,
		"targetURI":      targetURI,
		"clusterName":    clusterName,
		"recoveryMethod": recoveryMethod,
	}
	paramsJSON, _ := json.Marshal(params) //nolint:errcheck
	return "var params = " + string(paramsJSON) + ";\n" + createReplicaClusterScript
}
