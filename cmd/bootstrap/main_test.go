package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

func TestReportBootstrapFailure(t *testing.T) {
	incompatible := &mysql.BootstrapFailure{Reason: mysql.BootstrapFailureIncompatibleTables, Message: "app.t1"}

	tests := map[string]struct {
		path        func(t *testing.T) string
		err         error
		wantWritten *mysql.BootstrapFailure
		wantErr     error
	}{
		"bootstrap failure is written": {
			path:        func(t *testing.T) string { return filepath.Join(t.TempDir(), "termination-log") },
			err:         incompatible,
			wantWritten: incompatible,
		},
		"wrapped bootstrap failure is written": {
			path:        func(t *testing.T) string { return filepath.Join(t.TempDir(), "termination-log") },
			err:         errors.Wrap(errors.Wrap(incompatible, "create cluster"), "bootstrap"),
			wantWritten: incompatible,
		},
		"existing termination log is overwritten": {
			path: func(t *testing.T) string {
				p := filepath.Join(t.TempDir(), "termination-log")
				require.NoError(t, os.WriteFile(p, []byte(strings.Repeat("stale ", 100)), 0o644))
				return p
			},
			err:         incompatible,
			wantWritten: incompatible,
		},
		"other errors are not written": {
			path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "termination-log") },
			err:  errors.New("connect to the cluster: connection refused"),
		},
		"failure that cannot be encoded": {
			path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "termination-log") },
			err: &mysql.BootstrapFailure{
				Reason:  strings.Repeat("A", 5000),
				Message: "app.t1",
			},
			wantErr: mysql.ErrBootstrapFailureTooLong,
		},
		"termination log cannot be written": {
			path:    func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing", "termination-log") },
			err:     incompatible,
			wantErr: fs.ErrNotExist,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			path := tc.path(t)

			err := reportBootstrapFailure(path, tc.err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			b, err := os.ReadFile(path)
			if tc.wantWritten == nil {
				require.ErrorIs(t, err, fs.ErrNotExist)
				return
			}
			require.NoError(t, err)
			got, ok := mysql.ParseBootstrapFailure(string(b))
			require.True(t, ok, "termination log does not hold a bootstrap failure: %s", b)
			assert.Equal(t, tc.wantWritten, got)
		})
	}
}
