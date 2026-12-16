package binlogserver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPurgeJobTerminationGracePeriod(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		cr := newTestCR("cluster", "ns")
		job := PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "binlog.000003", "")

		gp := job.Spec.Template.Spec.TerminationGracePeriodSeconds
		require.NotNil(t, gp)
		assert.Equal(t, PurgeTerminationGracePeriodSeconds, *gp)
	})

	t.Run("shorter configured period is extended", func(t *testing.T) {
		cr := newTestCR("cluster", "ns")
		cr.Spec.Backup.PiTR.BinlogServer.TerminationGracePeriodSeconds = new(int64(30))
		job := PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "binlog.000003", "")

		gp := job.Spec.Template.Spec.TerminationGracePeriodSeconds
		require.NotNil(t, gp)
		assert.Equal(t, PurgeTerminationGracePeriodSeconds, *gp)
	})

	t.Run("longer configured period is kept", func(t *testing.T) {
		cr := newTestCR("cluster", "ns")
		cr.Spec.Backup.PiTR.BinlogServer.TerminationGracePeriodSeconds = new(int64(7200))
		job := PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "binlog.000003", "")

		gp := job.Spec.Template.Spec.TerminationGracePeriodSeconds
		require.NotNil(t, gp)
		assert.Equal(t, int64(7200), *gp)
	})
}
