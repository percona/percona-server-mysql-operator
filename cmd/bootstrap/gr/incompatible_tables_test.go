package gr

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		"only missing primary keys, without color codes": {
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

func TestIncompatibleTablesFailureFitsTerminationMessage(t *testing.T) {
	tables := func(format string, n int) []string {
		names := make([]string, 0, n)
		for i := range n {
			names = append(names, fmt.Sprintf(format, i+1))
		}
		return names
	}
	stderr := func(unsupportedEngine, missingPrimaryKey []string) string {
		var b strings.Builder
		if len(unsupportedEngine) > 0 {
			b.WriteString("\x1b[31mERROR: \x1b[0mThe following tables use a storage engine that are not supported by Group Replication:\n")
			b.WriteString(strings.Join(unsupportedEngine, ", ") + "\n\n")
		}
		if len(missingPrimaryKey) > 0 {
			b.WriteString("\x1b[31mERROR: \x1b[0mThe following tables do not have a Primary Key or equivalent column: \n")
			b.WriteString(strings.Join(missingPrimaryKey, "\n") + "\n\n")
		}
		b.WriteString("Instance check failed (RuntimeError)\n")
		return b.String()
	}

	tests := map[string]struct {
		unsupportedEngine []string
		missingPrimaryKey []string
		wantAllShown      bool
		wantHiddenPK      bool
	}{
		"150 unsupported engine tables on one line": {
			unsupportedEngine: tables("legacyDB.customer_orders_archive_%03d", 150),
		},
		"all unsupported engine tables fit, primary key tables are cut": {
			unsupportedEngine: tables("app.myisam_%d", 5),
			missingPrimaryKey: tables("app.no_pk_table_%03d", 200),
		},
		"unsupported engine tables fill the budget, primary key tables are only counted": {
			unsupportedEngine: tables("legacyDB.customer_orders_archive_%03d", 200),
			missingPrimaryKey: tables("app.no_pk_%d", 5),
			wantHiddenPK:      true,
		},
		"table name longer than the budget": {
			unsupportedEngine: []string{"app." + strings.Repeat("x", 2000)},
		},
		"tables that fit are all listed": {
			unsupportedEngine: tables("app.t%d", 10),
			missingPrimaryKey: tables("app.u%d", 10),
			wantAllShown:      true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := incompatibleTablesFailure(stderr(tc.unsupportedEngine, tc.missingPrimaryKey))
			require.NotNil(t, got)
			assert.LessOrEqual(t, len(got.Message), mysql.BootstrapFailureMessageMaxBytes)

			total := len(tc.unsupportedEngine) + len(tc.missingPrimaryKey)
			shown := -1
			for n := range total + 1 {
				if incompatibleTablesMessage(tc.unsupportedEngine, tc.missingPrimaryKey, n) == got.Message {
					shown = n
					break
				}
			}
			require.GreaterOrEqual(t, shown, 0, "message does not list a prefix of the tables: %s", got.Message)

			if tc.wantAllShown {
				assert.Equal(t, total, shown)
				assert.NotContains(t, got.Message, "more tables listed in bootstrap.log")
			} else {
				assert.Less(t, shown, total)
				assert.Greater(t, len(incompatibleTablesMessage(tc.unsupportedEngine, tc.missingPrimaryKey, shown+1)), mysql.BootstrapFailureMessageMaxBytes)
				assert.True(t, strings.HasSuffix(got.Message, fmt.Sprintf("; %d more tables listed in bootstrap.log", total-shown)), got.Message)
			}
			if tc.wantHiddenPK {
				assert.NotContains(t, got.Message, "tables without a primary key")
			}

			marker, err := got.TerminationMessage()
			require.NoError(t, err)
			parsed, ok := mysql.ParseBootstrapFailure(string(marker))
			require.True(t, ok)
			assert.Equal(t, got, parsed)
		})
	}
}
