package mysql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
)

func TestAdvertisedAddressFromService(t *testing.T) {
	svcWithIngress := func(ingress ...corev1.LoadBalancerIngress) *corev1.Service {
		svc := &corev1.Service{}
		svc.Status.LoadBalancer.Ingress = ingress
		return svc
	}

	tests := map[string]struct {
		svc      *corev1.Service
		expected string
	}{
		"ip": {
			svc:      svcWithIngress(corev1.LoadBalancerIngress{IP: "34.14.1.2"}),
			expected: "34.14.1.2",
		},
		"hostname only": {
			svc:      svcWithIngress(corev1.LoadBalancerIngress{Hostname: "a1.elb.amazonaws.com"}),
			expected: "a1.elb.amazonaws.com",
		},
		"ip and hostname": {
			svc:      svcWithIngress(corev1.LoadBalancerIngress{IP: "34.14.1.2", Hostname: "a1.elb.amazonaws.com"}),
			expected: "34.14.1.2",
		},
		"no ingress": {
			svc:      svcWithIngress(),
			expected: "",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.expected, AdvertisedAddressFromService(tt.svc))
		})
	}
}

func TestPodNameFromMemberAddress(t *testing.T) {
	cr := &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: "ns"}
	advertised := map[string]string{
		"cluster1-mysql-1": "34.14.1.2",
		"cluster1-mysql-2": "2001:db8::1",
	}

	tests := map[string]struct {
		address string
		pod     string
		ok      bool
	}{
		"internal name with port":            {address: "cluster1-mysql-0.cluster1-mysql.ns:3306", pod: "cluster1-mysql-0", ok: true},
		"internal name without port":         {address: "cluster1-mysql-0.cluster1-mysql.ns", pod: "cluster1-mysql-0", ok: true},
		"advertised ip with port":            {address: "34.14.1.2:3306", pod: "cluster1-mysql-1", ok: true},
		"advertised ip without port":         {address: "34.14.1.2", pod: "cluster1-mysql-1", ok: true},
		"advertised ipv6 with port":          {address: "[2001:db8::1]:3306", pod: "cluster1-mysql-2", ok: true},
		"unknown ip":                         {address: "10.9.9.9:3306", ok: false},
		"internal name of another service":   {address: "cluster1-mysql-0.other-svc.ns:3306", ok: false},
		"internal name in another namespace": {address: "cluster1-mysql-0.cluster1-mysql.other:3306", ok: false},
		"empty":                              {address: "", ok: false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			pod, ok := PodNameFromMemberAddress(cr, tt.address, advertised)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.pod, pod)
		})
	}

	t.Run("nil map still matches internal names", func(t *testing.T) {
		pod, ok := PodNameFromMemberAddress(cr, "cluster1-mysql-0.cluster1-mysql.ns:3306", nil)
		assert.True(t, ok)
		assert.Equal(t, "cluster1-mysql-0", pod)
	})
}

func TestMemberAddressCandidates(t *testing.T) {
	cr := &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: "ns"}
	advertised := map[string]string{"cluster1-mysql-1": "34.14.1.2"}

	assert.Equal(t,
		[]string{"34.14.1.2", "cluster1-mysql-1.cluster1-mysql.ns"},
		MemberAddressCandidates(cr, &corev1.Pod{Name: "cluster1-mysql-1"}, advertised))
	assert.Equal(t,
		[]string{"cluster1-mysql-0.cluster1-mysql.ns"},
		MemberAddressCandidates(cr, &corev1.Pod{Name: "cluster1-mysql-0"}, advertised))
}
