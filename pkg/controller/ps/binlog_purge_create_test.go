package ps

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/secret"
)

var jobsResource = schema.GroupResource{Group: "batch", Resource: "jobs"}

func TestIsJobCreateRejected(t *testing.T) {
	rejected := map[string]error{
		"invalid":     k8serrors.NewInvalid(schema.GroupKind{Group: "batch", Kind: "Job"}, "job", nil),
		"forbidden":   k8serrors.NewForbidden(jobsResource, "job", assert.AnError),
		"bad request": k8serrors.NewBadRequest("bad"),
		"not found":   k8serrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "ns"),
	}
	for name, err := range rejected {
		assert.True(t, isJobCreateRejected(err), name)
	}

	ambiguous := map[string]error{
		"timeout":        k8serrors.NewTimeoutError("timeout", 1),
		"server timeout": k8serrors.NewServerTimeout(jobsResource, "create", 1),
		"internal":       k8serrors.NewInternalError(assert.AnError),
		"unavailable":    k8serrors.NewServiceUnavailable("unavailable"),
		"too many":       k8serrors.NewTooManyRequests("slow down", 1),
		"context":        context.DeadlineExceeded,
		"connection":     assert.AnError,
	}
	for name, err := range ambiguous {
		assert.False(t, isJobCreateRejected(err), name)
	}
}

func TestReconcileBinlogPurgeJobCreateError(t *testing.T) {
	toKey := naming.AnnotationPurgeBinlogsTo.String()

	// setup returns a reconciler whose Job creation fails with createErr.
	// If persisted is true, the Job is created anyway, as if the response was lost.
	setup := func(t *testing.T, createErr error, persisted bool) (*PerconaServerMySQLReconciler, client.Client, *apiv1.PerconaServerMySQL) {
		t.Helper()
		cr := purgeClusterWithCondition(t, apiv1.BinlogPurgeReasonRunning)
		cr.Spec.Backup.PiTR.BinlogServer.Image = "binlog-server-image"
		cr.Spec.InitContainer.Image = "init-image"

		s3Secret := &corev1.Secret{
			Name:      "s3-secret",
			Namespace: cr.Namespace,
			Data: map[string][]byte{
				secret.CredentialsAWSAccessKey: []byte("access"),
				secret.CredentialsAWSSecretKey: []byte("secret"),
			},
		}
		internalSecret := &corev1.Secret{
			Name:      cr.InternalSecretName(),
			Namespace: cr.Namespace,
			Data:      map[string][]byte{string(apiv1.UserReplication): []byte("password")},
		}

		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(cr, s3Secret, internalSecret).WithStatusSubresource(cr).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*batchv1.Job); !ok {
						return c.Create(ctx, obj, opts...)
					}
					if persisted {
						if err := c.Create(ctx, obj, opts...); err != nil {
							return err
						}
					}
					return createErr
				},
			}).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, APIReader: cl, Scheme: cl.Scheme(), Recorder: record.NewFakeRecorder(10)}
		return r, cl, cr
	}

	t.Run("ambiguous error keeps the purge in progress", func(t *testing.T) {
		r, cl, cr := setup(t, k8serrors.NewTimeoutError("timeout", 1), true)

		require.Error(t, r.reconcileBinlogPurge(t.Context(), cr))

		cond, annotations := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
		assert.Contains(t, annotations, toKey)
		assert.True(t, cr.BinlogPurgeInProgress(), "binlog server must stay stopped")

		// The config secret is kept for the Job that may be running.
		require.NoError(t, cl.Get(t.Context(),
			client.ObjectKey{Name: binlogserver.PurgeConfigSecretName(cr), Namespace: cr.Namespace}, new(corev1.Secret)))

		// The next reconcile finds the Job and tracks it.
		require.True(t, purgeJobExists(t, cl, cr))
		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))
		cond, _ = purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonPending, cond.Reason)
	})

	t.Run("ambiguous error without a persisted job retries the creation", func(t *testing.T) {
		r, cl, cr := setup(t, k8serrors.NewInternalError(assert.AnError), false)

		require.Error(t, r.reconcileBinlogPurge(t.Context(), cr))

		cond, annotations := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonRunning, cond.Reason)
		assert.Contains(t, annotations, toKey)
		assert.False(t, purgeJobExists(t, cl, cr))
	})

	t.Run("rejected creation finishes the purge", func(t *testing.T) {
		r, cl, cr := setup(t, k8serrors.NewForbidden(jobsResource, "job", assert.AnError), false)

		require.NoError(t, r.reconcileBinlogPurge(t.Context(), cr))

		cond, annotations := purgeCondition(t, cl, cr)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, apiv1.BinlogPurgeReasonFailed, cond.Reason)
		assert.Contains(t, cond.Message, "Failed to create purge job")
		assert.NotContains(t, annotations, toKey)
		assert.False(t, purgeJobExists(t, cl, cr))
	})
}
