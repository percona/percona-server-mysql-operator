package mysql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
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
