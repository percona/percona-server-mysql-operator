package ps

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func TestValidateBinlogPurgeRequest(t *testing.T) {
	to := naming.AnnotationPurgeBinlogsTo
	before := naming.AnnotationPurgeBinlogsBefore

	tests := map[string]struct {
		requested   map[naming.AnnotationKey]string
		modify      func(cr *apiv1.PerconaServerMySQL)
		expected    binlogPurgeRequest
		expectedErr string
	}{
		"to binlog": {
			requested: map[naming.AnnotationKey]string{to: "binlog.000003"},
			expected:  binlogPurgeRequest{to: "binlog.000003"},
		},
		"before timestamp": {
			requested: map[naming.AnnotationKey]string{before: "2026-09-09T13:00:00Z"},
			expected:  binlogPurgeRequest{before: "2026-09-09T13:00:00Z"},
		},
		"before mysql timestamp": {
			requested: map[naming.AnnotationKey]string{before: "2026-09-09 13:00:00"},
			expected:  binlogPurgeRequest{before: "2026-09-09 13:00:00"},
		},
		"both annotations": {
			requested:   map[naming.AnnotationKey]string{to: "binlog.000003", before: "2026-09-09T13:00:00Z"},
			expectedErr: "can't be used together",
		},
		"empty binlog name": {
			requested:   map[naming.AnnotationKey]string{to: ""},
			expectedErr: "must contain the name of a binary log",
		},
		"invalid binlog name": {
			requested:   map[naming.AnnotationKey]string{to: "../binlog.000003"},
			expectedErr: "invalid binary log name",
		},
		"empty timestamp": {
			requested:   map[naming.AnnotationKey]string{before: ""},
			expectedErr: "must contain a timestamp",
		},
		"invalid timestamp": {
			requested:   map[naming.AnnotationKey]string{before: "yesterday"},
			expectedErr: "invalid timestamp",
		},
		"old crVersion": {
			requested:   map[naming.AnnotationKey]string{before: "2026-09-09T13:00:00Z"},
			modify:      func(cr *apiv1.PerconaServerMySQL) { cr.Spec.CRVersion = "1.3.0" },
			expectedErr: "requires crVersion 1.4.0",
		},
		"binlog server is not configured": {
			requested:   map[naming.AnnotationKey]string{before: "2026-09-09T13:00:00Z"},
			modify:      func(cr *apiv1.PerconaServerMySQL) { cr.Spec.Backup.PiTR.BinlogServer = nil },
			expectedErr: "binlogServer is not configured",
		},
		"binlog server is not configured is reported before an invalid annotation": {
			requested:   map[naming.AnnotationKey]string{to: "../binlog.000003"},
			modify:      func(cr *apiv1.PerconaServerMySQL) { cr.Spec.Backup.PiTR.BinlogServer = nil },
			expectedErr: "binlogServer is not configured",
		},
		"binlog name doesn't require s3 storage": {
			requested: map[naming.AnnotationKey]string{to: "binlog.000003"},
			modify:    func(cr *apiv1.PerconaServerMySQL) { cr.Spec.Backup.PiTR.BinlogServer.Storage.S3 = nil },
			expected:  binlogPurgeRequest{to: "binlog.000003"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr, err := readDefaultCR("cluster", "ns")
			require.NoError(t, err)
			cr.Spec.CRVersion = "1.4.0"
			cr.Spec.Backup.PiTR.BinlogServer = &apiv1.BinlogServerSpec{
				Storage: apiv1.BinlogServerStorageSpec{
					S3: &apiv1.BackupStorageS3Spec{Bucket: "bucket", CredentialsSecret: "s3-secret"},
				},
			}
			if tt.modify != nil {
				tt.modify(cr)
			}

			req, err := validateBinlogPurgeRequest(cr, tt.requested)
			if tt.expectedErr != "" {
				require.ErrorContains(t, err, tt.expectedErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, req)
		})
	}
}

func TestBinlogPurgeAnnotations(t *testing.T) {
	cr, err := readDefaultCR("cluster", "ns")
	require.NoError(t, err)
	cr.SetAnnotations(map[string]string{
		naming.AnnotationPurgeBinlogsBefore.String(): " 2026-09-09T13:00:00Z ",
		"unrelated": "value",
	})

	assert.Equal(t, map[naming.AnnotationKey]string{
		naming.AnnotationPurgeBinlogsBefore: "2026-09-09T13:00:00Z",
	}, binlogPurgeAnnotations(cr))
}
