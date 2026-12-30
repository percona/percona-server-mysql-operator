package gr

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/percona/percona-server-mysql-operator/pkg/innodbcluster"
)

func TestAddInstanceCmd(t *testing.T) {
	const uri = "operator:pass@cluster1-mysql-1.cluster1-mysql.ns"

	t.Run("8.4 shell without localAddress is unchanged", func(t *testing.T) {
		got := addInstanceCmd("cluster1", uri, innodbcluster.RecoveryClone, true, "")
		assert.Equal(t,
			"dba.getCluster('cluster1').addInstance('"+uri+"', {'recoveryMethod': 'clone', 'recoveryProgress': 1})",
			got)
	})

	t.Run("8.4 shell with localAddress", func(t *testing.T) {
		got := addInstanceCmd("cluster1", uri, innodbcluster.RecoveryClone, true, "h:3306")
		assert.Equal(t,
			"dba.getCluster('cluster1').addInstance('"+uri+"', {'recoveryMethod': 'clone', 'recoveryProgress': 1, 'localAddress': 'h:3306'})",
			got)
	})

	t.Run("older shell", func(t *testing.T) {
		got := addInstanceCmd("cluster1", uri, innodbcluster.RecoveryIncremental, false, "")
		assert.Equal(t,
			"dba.getCluster('cluster1').addInstance('"+uri+"', {'recoveryMethod': 'incremental', 'waitRecovery': 2})",
			got)
	})
}

func TestFindLocalMember(t *testing.T) {
	const (
		advertised = "34.14.1.2"
		fqdn       = "cluster1-mysql-0.cluster1-mysql.ns"
	)

	t.Run("found under advertised address", func(t *testing.T) {
		topology := map[string]innodbcluster.Member{
			"34.14.1.2:3306": {Address: "34.14.1.2:3306", MemberState: innodbcluster.MemberStateOnline},
		}
		member, ok := findLocalMember(topology, advertised, fqdn)
		assert.True(t, ok)
		assert.Equal(t, "34.14.1.2:3306", member.Address)
		assert.Equal(t, innodbcluster.MemberStateOnline, member.MemberState)
	})

	t.Run("found under internal name", func(t *testing.T) {
		topology := map[string]innodbcluster.Member{
			fqdn + ":3306": {Address: fqdn + ":3306", MemberState: innodbcluster.MemberStateMissing},
		}
		member, ok := findLocalMember(topology, advertised, fqdn)
		assert.True(t, ok)
		assert.Equal(t, fqdn+":3306", member.Address)
		assert.Equal(t, innodbcluster.MemberStateMissing, member.MemberState)
	})

	t.Run("not found", func(t *testing.T) {
		topology := map[string]innodbcluster.Member{
			"other:3306": {Address: "other:3306"},
		}
		_, ok := findLocalMember(topology, advertised, fqdn)
		assert.False(t, ok)
	})
}

func TestInstanceLabelQuery(t *testing.T) {
	q, err := instanceLabelQuery("3e11fa47-71ca-11e1-9e33-c80aa9429562")
	assert.NoError(t, err)
	assert.Equal(t, "SELECT instance_name FROM mysql_innodb_cluster_metadata.instances WHERE mysql_server_uuid = '3e11fa47-71ca-11e1-9e33-c80aa9429562'", q)

	_, err = instanceLabelQuery("x' OR '1'='1")
	assert.Error(t, err)

	_, err = instanceLabelQuery("")
	assert.Error(t, err)
}

func TestPersistLocalAddressQuery(t *testing.T) {
	q, err := persistLocalAddressQuery("ps-cluster2-mysql-0.ps-cluster2-mysql.default:3306")
	assert.NoError(t, err)
	assert.Equal(t, "SET PERSIST group_replication_local_address = 'ps-cluster2-mysql-0.ps-cluster2-mysql.default:3306'", q)

	_, err = persistLocalAddressQuery("x' OR '1'='1")
	assert.Error(t, err)

	_, err = persistLocalAddressQuery("ps-cluster2-mysql-0")
	assert.Error(t, err)

	_, err = persistLocalAddressQuery("")
	assert.Error(t, err)
}
