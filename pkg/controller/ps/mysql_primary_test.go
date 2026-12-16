package ps

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func TestEnsurePrimaryLabel(t *testing.T) {
	pod := func(name string, primary bool) *corev1.Pod {
		p := &corev1.Pod{Name: name, Namespace: "ns", Labels: map[string]string{}}
		if primary {
			p.Labels[naming.LabelMySQLPrimary] = "true"
		}
		return p
	}

	isPrimary := func(t *testing.T, cl client.Client, name string) bool {
		t.Helper()
		p := &corev1.Pod{}
		require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: name, Namespace: "ns"}, p))
		return p.Labels[naming.LabelMySQLPrimary] == "true"
	}

	t.Run("moves the label from a stale pod to an unlabelled primary", func(t *testing.T) {
		pods := []corev1.Pod{*pod("mysql-0", false), *pod("mysql-1", true), *pod("mysql-2", false)}
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(&pods[0], &pods[1], &pods[2]).Build()
		r := &PerconaServerMySQLReconciler{Client: cl}

		require.NoError(t, r.ensurePrimaryLabel(t.Context(), pods, "mysql-0"))
		assert.True(t, isPrimary(t, cl, "mysql-0"))
		assert.False(t, isPrimary(t, cl, "mysql-1"))
		assert.False(t, isPrimary(t, cl, "mysql-2"))
	})

	t.Run("removes the label from a replica when both are labelled", func(t *testing.T) {
		pods := []corev1.Pod{*pod("mysql-0", true), *pod("mysql-1", true)}
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(&pods[0], &pods[1]).Build()
		r := &PerconaServerMySQLReconciler{Client: cl}

		require.NoError(t, r.ensurePrimaryLabel(t.Context(), pods, "mysql-0"))
		assert.True(t, isPrimary(t, cl, "mysql-0"))
		assert.False(t, isPrimary(t, cl, "mysql-1"))
	})

	t.Run("does not update an already labelled primary", func(t *testing.T) {
		pods := []corev1.Pod{*pod("mysql-0", true)}
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(&pods[0]).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					return errors.New("unexpected update")
				},
			}).Build()
		r := &PerconaServerMySQLReconciler{Client: cl}

		require.NoError(t, r.ensurePrimaryLabel(t.Context(), pods, "mysql-0"))
	})

	t.Run("leaves the labels alone for a primary without a pod", func(t *testing.T) {
		pods := []corev1.Pod{*pod("mysql-1", true), *pod("mysql-2", false)}
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(&pods[0], &pods[1]).Build()
		r := &PerconaServerMySQLReconciler{Client: cl}

		require.NoError(t, r.ensurePrimaryLabel(t.Context(), pods, "mysql-0"))
		assert.True(t, isPrimary(t, cl, "mysql-1"))
		assert.False(t, isPrimary(t, cl, "mysql-2"))
	})

	t.Run("a failed label is retried on the next call", func(t *testing.T) {
		pods := []corev1.Pod{*pod("mysql-0", false)}
		failed := false
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(&pods[0]).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if !failed {
						failed = true
						return errors.New("api unavailable")
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
		r := &PerconaServerMySQLReconciler{Client: cl}

		err := r.ensurePrimaryLabel(t.Context(), pods, "mysql-0")
		require.EqualError(t, err, "update pod to assign primary label: api unavailable")
		assert.False(t, isPrimary(t, cl, "mysql-0"))

		require.NoError(t, r.ensurePrimaryLabel(t.Context(), pods, "mysql-0"))
		assert.True(t, isPrimary(t, cl, "mysql-0"))
	})
}
