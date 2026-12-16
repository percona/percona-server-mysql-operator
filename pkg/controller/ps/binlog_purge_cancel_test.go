package ps

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
)

func TestReconcileBinlogPurgeCanceling(t *testing.T) {
	t.Run("job not deleted before the purge started is kept", func(t *testing.T) {
		// Canceling was persisted, but deleting the Job failed and the purge
		// started in the meantime: the started purge must not be interrupted.
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonCanceling)
		cr.SetAnnotations(nil)
		r, cl := newPurgeReconciler(t, cr, purgeJob(cr), runningPurgePod(cr, "purge-1"))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		assert.True(t, purgeJobExists(t, cl, cr), "the job of a started purge must not be deleted")
		cond, _ := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
		assert.Contains(t, cond.Message, "a running purge is not interrupted")
	})

	t.Run("job not deleted before the purge started is deleted if the purge hasn't started", func(t *testing.T) {
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonCanceling)
		cr.SetAnnotations(nil)
		r, cl := newPurgeReconciler(t, cr, purgeJob(cr), unschedulablePurgePod(cr, "purge-1"))

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		assert.False(t, purgeJobExists(t, cl, cr))
		cond, _ := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, apiv1.BinlogPurgeReasonCanceling, cond.Reason)
	})
}
