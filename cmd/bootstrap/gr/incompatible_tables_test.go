package gr

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

func TestIncompatibleTablesFailure(t *testing.T) {
	const messagePrefix = "dba.createCluster() rejected the data, Group Replication requires InnoDB tables with a PRIMARY KEY or equivalent; "

	tests := map[string]struct {
		stderr string
		want   *mysql.BootstrapFailure
	}{
		"mysql-shell 8.4 output with both kinds of tables": {
			stderr: "\x1b[33mWARNING: \x1b[0mUsing a password on the command line interface can be insecure.\n" +
				"A new InnoDB Cluster will be created on instance '9cc4fea5fe44:3306'.\n" +
				"\n" +
				"Validating instance configuration at 127.0.0.1:3306...\n" +
				"\n" +
				"This instance reports its own address as \x1b[1m9cc4fea5fe44:3306\x1b[0m\n" +
				"\x1b[31mERROR: \x1b[0mThe following tables use a storage engine that are not supported by Group Replication:\n" +
				"app.t1\n" +
				"\n" +
				"\x1b[31mERROR: \x1b[0mThe following tables do not have a Primary Key or equivalent column: \n" +
				"app.t2\n" +
				"\n" +
				"Group Replication requires tables to use InnoDB and have a PRIMARY KEY or PRIMARY KEY Equivalent (non-null unique key). Tables that do not follow these requirements will be readable but not updateable when used with Group Replication. If your applications make updates (INSERT, UPDATE or DELETE) to these tables, ensure they use the InnoDB storage engine and have a PRIMARY KEY or PRIMARY KEY Equivalent.\n" +
				"If you can't change the tables structure to include an extra visible key to be used as PRIMARY KEY, you can make use of the INVISIBLE COLUMN feature available since 8.0.23: https://dev.mysql.com/doc/refman/en/invisible-columns.html\n" +
				"\n" +
				"\x1b[31mERROR: \x1b[0mInstance must be configured and validated with dba.checkInstanceConfiguration() and dba.configureInstance() before it can be used in an InnoDB cluster.\n" +
				"Instance check failed (RuntimeError)\n" +
				" at (command line):1\n",
			want: &mysql.BootstrapFailure{
				Reason: mysql.BootstrapFailureIncompatibleTables,
				Message: messagePrefix +
					"tables with a storage engine Group Replication does not support: app.t1; " +
					"tables without a primary key or equivalent: app.t2",
			},
		},
		"only unsupported storage engines, several tables": {
			stderr: "Validating instance configuration at 127.0.0.1:3306...\n" +
				"\x1b[31mERROR: \x1b[0mThe following tables use a storage engine that are not supported by Group Replication:\n" +
				"app.t1, app.t3\n" +
				"shop.orders\n" +
				"\n" +
				"\x1b[31mERROR: \x1b[0mInstance must be configured and validated with dba.checkInstanceConfiguration() and dba.configureInstance() before it can be used in an InnoDB cluster.\n" +
				"Instance check failed (RuntimeError)\n",
			want: &mysql.BootstrapFailure{
				Reason:  mysql.BootstrapFailureIncompatibleTables,
				Message: messagePrefix + "tables with a storage engine Group Replication does not support: app.t1, app.t3, shop.orders",
			},
		},
		"only missing primary keys, without colour codes": {
			stderr: "ERROR: The following tables do not have a Primary Key or equivalent column: \n" +
				"app.t2\n" +
				"\n" +
				"Group Replication requires tables to use InnoDB and have a PRIMARY KEY or PRIMARY KEY Equivalent (non-null unique key).\n" +
				"ERROR: Instance must be configured and validated with dba.checkInstanceConfiguration() and dba.configureInstance() before it can be used in an InnoDB cluster.\n" +
				"Instance check failed (RuntimeError)\n",
			want: &mysql.BootstrapFailure{
				Reason:  mysql.BootstrapFailureIncompatibleTables,
				Message: messagePrefix + "tables without a primary key or equivalent: app.t2",
			},
		},
		"table list ends at the next error without a blank line": {
			stderr: "ERROR: The following tables use a storage engine that are not supported by Group Replication:\n" +
				"app.t1\n" +
				"ERROR: Instance must be configured and validated with dba.checkInstanceConfiguration() and dba.configureInstance() before it can be used in an InnoDB cluster.\n" +
				"Instance check failed (RuntimeError)\n",
			want: &mysql.BootstrapFailure{
				Reason:  mysql.BootstrapFailureIncompatibleTables,
				Message: messagePrefix + "tables with a storage engine Group Replication does not support: app.t1",
			},
		},
		"cluster needs a reboot from complete outage": {
			stderr: "Dba.createCluster: dba.createCluster: Unable to create cluster. The instance 'ps-cluster1-mysql-0:3306' has a populated Metadata schema and belongs to that Metadata. Use either dba.dropMetadataSchema() to drop the schema, or dba.rebootClusterFromCompleteOutage() to reboot the cluster from complete outage. (RuntimeError)\n",
		},
		"connection failure": {
			stderr: "MySQL Error 2003 (HY000): Can't connect to MySQL server on 'ps-cluster1-mysql-0:3306' (111)\n",
		},
		"headers without any tables": {
			stderr: "ERROR: The following tables use a storage engine that are not supported by Group Replication:\n\n",
		},
		"empty stderr": {},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, incompatibleTablesFailure(tc.stderr))
		})
	}
}
