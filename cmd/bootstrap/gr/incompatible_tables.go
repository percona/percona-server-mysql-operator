package gr

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

const (
	unsupportedEngineHeader = "ERROR: The following tables use a storage engine that are not supported by Group Replication:"
	missingPrimaryKeyHeader = "ERROR: The following tables do not have a Primary Key or equivalent column:"
)

var ansiEscapeRegexp = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func incompatibleTablesFailure(stderr string) *mysql.BootstrapFailure {
	var unsupportedEngine, missingPrimaryKey []string
	var section *[]string

	for line := range strings.Lines(ansiEscapeRegexp.ReplaceAllString(stderr, "")) {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, unsupportedEngineHeader):
			section = &unsupportedEngine
		case strings.HasPrefix(line, missingPrimaryKeyHeader):
			section = &missingPrimaryKey
		case line == "" || strings.HasPrefix(line, "ERROR:"):
			section = nil
		case section != nil:
			*section = append(*section, line)
		}
	}

	if len(unsupportedEngine) == 0 && len(missingPrimaryKey) == 0 {
		return nil
	}

	var parts []string
	if len(unsupportedEngine) > 0 {
		parts = append(parts, fmt.Sprintf("tables with a storage engine Group Replication does not support: %s", strings.Join(unsupportedEngine, ", ")))
	}
	if len(missingPrimaryKey) > 0 {
		parts = append(parts, fmt.Sprintf("tables without a primary key or equivalent: %s", strings.Join(missingPrimaryKey, ", ")))
	}

	return &mysql.BootstrapFailure{
		Reason: mysql.BootstrapFailureIncompatibleTables,
		Message: fmt.Sprintf(
			"dba.createCluster() rejected the data, Group Replication requires InnoDB tables with a PRIMARY KEY or equivalent; %s",
			strings.Join(parts, "; "),
		),
	}
}
