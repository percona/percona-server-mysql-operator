package gr

import (
	"fmt"
	"regexp"
	"sort"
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
			for table := range strings.SplitSeq(line, ",") {
				if table = strings.TrimSpace(table); table != "" {
					*section = append(*section, table)
				}
			}
		}
	}

	if len(unsupportedEngine) == 0 && len(missingPrimaryKey) == 0 {
		return nil
	}

	total := len(unsupportedEngine) + len(missingPrimaryKey)
	shown := total
	if len(incompatibleTablesMessage(unsupportedEngine, missingPrimaryKey, total)) > mysql.BootstrapFailureMessageMaxBytes {
		shown = sort.Search(total, func(n int) bool {
			return len(incompatibleTablesMessage(unsupportedEngine, missingPrimaryKey, n+1)) > mysql.BootstrapFailureMessageMaxBytes
		})
	}

	return &mysql.BootstrapFailure{
		Reason:  mysql.BootstrapFailureIncompatibleTables,
		Message: incompatibleTablesMessage(unsupportedEngine, missingPrimaryKey, shown),
	}
}

func incompatibleTablesMessage(unsupportedEngine, missingPrimaryKey []string, shown int) string {
	var parts []string
	if n := min(shown, len(unsupportedEngine)); n > 0 {
		parts = append(parts, "tables with a storage engine Group Replication does not support: "+strings.Join(unsupportedEngine[:n], ", "))
	}
	if n := min(max(shown-len(unsupportedEngine), 0), len(missingPrimaryKey)); n > 0 {
		parts = append(parts, "tables without a primary key or equivalent: "+strings.Join(missingPrimaryKey[:n], ", "))
	}
	if hidden := len(unsupportedEngine) + len(missingPrimaryKey) - shown; hidden > 0 {
		parts = append(parts, fmt.Sprintf("%d more tables listed in bootstrap.log", hidden))
	}

	return "dba.createCluster() rejected the data, Group Replication requires InnoDB tables with a PRIMARY KEY or equivalent; " + strings.Join(parts, "; ")
}
