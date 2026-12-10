package main

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

func TestBinlogPurgeTimeout(t *testing.T) {
	t.Setenv("WATCH_NAMESPACE", "")
	t.Setenv("OPERATOR_NAMESPACE", "operator-ns")

	tests := map[string]struct {
		value     *string
		expected  time.Duration
		wantError string
	}{
		"default":        {expected: time.Hour},
		"custom":         {value: new("3h30m"), expected: 3*time.Hour + 30*time.Minute},
		"one second":     {value: new("1s"), expected: time.Second},
		"zero":           {value: new("0s"), wantError: "PSO_BINLOG_PURGE_TIMEOUT must be at least 1s"},
		"sub-second":     {value: new("500ms"), wantError: "PSO_BINLOG_PURGE_TIMEOUT must be at least 1s"},
		"negative":       {value: new("-1h"), wantError: "PSO_BINLOG_PURGE_TIMEOUT must be at least 1s"},
		"not a duration": {value: new("1 hour"), wantError: "PSO_BINLOG_PURGE_TIMEOUT"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if tt.value != nil {
				t.Setenv("PSO_BINLOG_PURGE_TIMEOUT", *tt.value)
			} else {
				unsetEnv(t, "PSO_BINLOG_PURGE_TIMEOUT")
			}

			_, env, err := configureOptions(":9090", ":9091", false)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, env.BinlogPurgeTimeout)
		})
	}
}

func TestValidateBinlogPurgeTimeout(t *testing.T) {
	o := operatorOptions{env: util.EnvConfig{BinlogPurgeTimeout: 0}}
	require.ErrorContains(t, o.validateBinlogPurgeTimeout(), "at least 1s")

	o.env.BinlogPurgeTimeout = 2 * time.Hour
	require.NoError(t, o.validateBinlogPurgeTimeout())
}

// unsetEnv unsets the variable for the test and restores it afterwards.
func unsetEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	require.NoError(t, os.Unsetenv(name))
}
