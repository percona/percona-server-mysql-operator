package ps

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func TestEnsurePrimaryLabel(t *testing.T) {
	pod := func(name string, primary bool) corev1.Pod {
		p := corev1.Pod{Name: name, Namespace: "ns", Labels: map[string]string{}}
		if primary {
			p.Labels[naming.LabelMySQLPrimary] = "true"
		}
		return p
	}

	type updateFunc = func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error

	failFirstUpdate := func() updateFunc {
		failed := false
		return func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if !failed {
				failed = true
				return errors.New("api unavailable")
			}
			return c.Update(ctx, obj, opts...)
		}
	}

	tests := map[string]struct {
		pods    []corev1.Pod
		primary string
		update  updateFunc
		// wantErrs has the expected error of each call, empty for none
		wantErrs     []string
		wantLabelled []string
	}{
		"moves the label from a stale pod to an unlabelled primary": {
			pods:         []corev1.Pod{pod("mysql-0", false), pod("mysql-1", true), pod("mysql-2", false)},
			primary:      "mysql-0",
			wantErrs:     []string{""},
			wantLabelled: []string{"mysql-0"},
		},
		"removes the label from a replica when both are labelled": {
			pods:         []corev1.Pod{pod("mysql-0", true), pod("mysql-1", true)},
			primary:      "mysql-0",
			wantErrs:     []string{""},
			wantLabelled: []string{"mysql-0"},
		},
		"does not update an already labelled primary": {
			pods:    []corev1.Pod{pod("mysql-0", true)},
			primary: "mysql-0",
			update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				return errors.New("unexpected update")
			},
			wantErrs:     []string{""},
			wantLabelled: []string{"mysql-0"},
		},
		"leaves the labels alone for a primary without a pod": {
			pods:         []corev1.Pod{pod("mysql-1", true), pod("mysql-2", false)},
			primary:      "mysql-0",
			wantErrs:     []string{""},
			wantLabelled: []string{"mysql-1"},
		},
		"reports a failed label": {
			pods:     []corev1.Pod{pod("mysql-0", false)},
			primary:  "mysql-0",
			update:   failFirstUpdate(),
			wantErrs: []string{"update pod to assign primary label: api unavailable"},
		},
		"retries a failed label on the next call": {
			pods:         []corev1.Pod{pod("mysql-0", false)},
			primary:      "mysql-0",
			update:       failFirstUpdate(),
			wantErrs:     []string{"update pod to assign primary label: api unavailable", ""},
			wantLabelled: []string{"mysql-0"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(newScheme(t)).
				WithLists(&corev1.PodList{Items: tt.pods}).
				WithInterceptorFuncs(interceptor.Funcs{Update: tt.update}).
				Build()
			r := &PerconaServerMySQLReconciler{Client: cl}

			for _, wantErr := range tt.wantErrs {
				err := r.ensurePrimaryLabel(t.Context(), tt.pods, tt.primary)
				if wantErr == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, wantErr)
				}
			}

			podList := &corev1.PodList{}
			require.NoError(t, cl.List(t.Context(), podList, client.MatchingLabels{naming.LabelMySQLPrimary: "true"}))
			var labelled []string
			for _, p := range podList.Items {
				labelled = append(labelled, p.Name)
			}
			assert.ElementsMatch(t, tt.wantLabelled, labelled)
		})
	}
}
