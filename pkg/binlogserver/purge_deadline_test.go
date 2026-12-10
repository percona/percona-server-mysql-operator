package binlogserver

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPurgeJobDeadline(t *testing.T) {
	tests := map[string]struct {
		deadline time.Duration
		expected time.Duration
	}{
		"default if not set":   {deadline: 0, expected: DefaultPurgeJobActiveDeadline},
		"default if too small": {deadline: 500 * time.Millisecond, expected: DefaultPurgeJobActiveDeadline},
		"custom":               {deadline: 3 * time.Hour, expected: 3 * time.Hour},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newTestCR("cluster", "ns")
			job := PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "binlog.000003", "", tt.deadline)

			require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
			assert.Equal(t, int64(tt.expected.Seconds()), *job.Spec.ActiveDeadlineSeconds)
			assert.Equal(t, tt.expected, PurgeJobDeadline(job))
		})
	}

	t.Run("not set on the job", func(t *testing.T) {
		cr := newTestCR("cluster", "ns")
		job := PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "binlog.000003", "", 0)
		job.Spec.ActiveDeadlineSeconds = nil
		assert.Zero(t, PurgeJobDeadline(job))
	})
}
