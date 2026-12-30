package ps

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func TestRemoveBinlogPurgeAnnotations(t *testing.T) {
	toKey := naming.AnnotationPurgeBinlogsTo.String()
	requested := map[naming.AnnotationKey]string{naming.AnnotationPurgeBinlogsTo: "binlog.000003"}

	newReconciler := func(t *testing.T, cr *apiv1.PerconaServerMySQL, funcs interceptor.Funcs) (*PerconaServerMySQLReconciler, client.Client) {
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(cr).WithStatusSubresource(cr).WithInterceptorFuncs(funcs).Build()
		return &PerconaServerMySQLReconciler{Client: cl, APIReader: cl, Scheme: cl.Scheme(), Recorder: record.NewFakeRecorder(10)}, cl
	}

	t.Run("removes unchanged annotation", func(t *testing.T) {
		cr := binlogPurgeTestCluster(t)
		cr.Annotations = map[string]string{toKey: "binlog.000003", "other": "value"}
		r, cl := newReconciler(t, cr, interceptor.Funcs{})

		require.NoError(t, r.removeBinlogPurgeAnnotations(t.Context(), cr, requested))

		_, annotations := purgeCondition(t, cl, cr)
		assert.NotContains(t, annotations, toKey)
		assert.Equal(t, "value", annotations["other"])
		assert.NotContains(t, cr.GetAnnotations(), toKey)
	})

	t.Run("keeps annotation changed concurrently", func(t *testing.T) {
		cr := binlogPurgeTestCluster(t)
		cr.Annotations = map[string]string{toKey: "binlog.000003"}

		changed := false
		r, cl := newReconciler(t, cr, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if !changed {
					// The user sets a new purge request between the check and the patch.
					changed = true
					current := new(apiv1.PerconaServerMySQL)
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), current))
					current.Annotations[toKey] = "binlog.000005"
					require.NoError(t, c.Update(ctx, current))
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})

		err := r.removeBinlogPurgeAnnotations(t.Context(), cr, requested)
		require.Error(t, err)
		assert.True(t, k8serrors.IsConflict(err))

		assert.True(t, changed)
		_, annotations := purgeCondition(t, cl, cr)
		assert.Equal(t, "binlog.000005", annotations[toKey])
		assert.Equal(t, "binlog.000003", cr.GetAnnotations()[toKey])
	})
}
