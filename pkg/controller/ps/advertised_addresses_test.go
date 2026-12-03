package ps

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

func TestReconcileAdvertisedAddresses(t *testing.T) {
	const ns = "advertise-ns"

	newCR := func(svcType corev1.ServiceType, advertise bool) *apiv1.PerconaServerMySQL {
		cr := &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: ns}
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
		cr.Spec.MySQL.Size = 3
		cr.Spec.MySQL.Expose.Enabled = true
		cr.Spec.MySQL.Expose.Type = svcType
		cr.Spec.MySQL.Expose.AdvertiseExternalAddress = advertise
		return cr
	}

	podService := func(name, ip string) *corev1.Service {
		svc := &corev1.Service{Name: name, Namespace: ns}
		if ip != "" {
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ip}}
		}
		return svc
	}

	tests := map[string]struct {
		cr       *apiv1.PerconaServerMySQL
		services []client.Object
		wantCM   bool
		wantData map[string]string
	}{
		"all assigned": {
			cr: newCR(corev1.ServiceTypeLoadBalancer, true),
			services: []client.Object{
				podService("cluster1-mysql-0", "10.0.0.1"),
				podService("cluster1-mysql-1", "10.0.0.2"),
				podService("cluster1-mysql-2", "10.0.0.3"),
			},
			wantCM: true,
			wantData: map[string]string{
				"cluster1-mysql-0": "10.0.0.1",
				"cluster1-mysql-1": "10.0.0.2",
				"cluster1-mysql-2": "10.0.0.3",
			},
		},
		"pending ingress": {
			cr: newCR(corev1.ServiceTypeLoadBalancer, true),
			services: []client.Object{
				podService("cluster1-mysql-0", "10.0.0.1"),
				podService("cluster1-mysql-1", "10.0.0.2"),
				podService("cluster1-mysql-2", ""),
			},
			wantCM: true,
			wantData: map[string]string{
				"cluster1-mysql-0": "10.0.0.1",
				"cluster1-mysql-1": "10.0.0.2",
			},
		},
		"expose not loadbalancer": {
			cr: newCR(corev1.ServiceTypeClusterIP, false),
			services: []client.Object{
				podService("cluster1-mysql-0", ""),
			},
			wantCM: false,
		},
		"flag off but loadbalancer": {
			cr: newCR(corev1.ServiceTypeLoadBalancer, false),
			services: []client.Object{
				podService("cluster1-mysql-0", "10.0.0.1"),
			},
			wantCM: true,
			wantData: map[string]string{
				"cluster1-mysql-0": "10.0.0.1",
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			scheme := newScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.cr).WithObjects(tt.services...).Build()
			r := &PerconaServerMySQLReconciler{Client: cl, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}

			require.NoError(t, r.reconcileAdvertisedAddresses(t.Context(), tt.cr))

			cm := new(corev1.ConfigMap)
			err := cl.Get(t.Context(), types.NamespacedName{Name: mysql.AdvertisedAddressesConfigMapName(tt.cr), Namespace: ns}, cm)
			if !tt.wantCM {
				assert.True(t, k8serrors.IsNotFound(err), "expected no ConfigMap, got err=%v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "cluster1-mysql-advertised-addresses", cm.Name)
			assert.Equal(t, tt.wantData, cm.Data)
		})
	}
}

func TestAdvertisedAddresses(t *testing.T) {
	const ns = "advertise-ns"
	cr := &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: ns}

	t.Run("configmap present", func(t *testing.T) {
		scheme := newScheme(t)
		cm := &corev1.ConfigMap{
			Name:      "cluster1-mysql-advertised-addresses",
			Namespace: ns,
			Data:      map[string]string{"cluster1-mysql-0": "10.0.0.1"},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, cm).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, Scheme: scheme}

		got, err := r.advertisedAddresses(t.Context(), cr)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"cluster1-mysql-0": "10.0.0.1"}, got)
	})

	t.Run("no configmap", func(t *testing.T) {
		scheme := newScheme(t)
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, Scheme: scheme}

		got, err := r.advertisedAddresses(t.Context(), cr)
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.NotNil(t, got)
	})
}
