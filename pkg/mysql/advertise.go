package mysql

import (
	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
)

// AdvertisedAddressesMountPath is where MySQL pods find the ConfigMap that maps
// each pod name to the address it announces as report_host.
const AdvertisedAddressesMountPath = "/etc/mysql/advertised-addresses"

func AdvertisedAddressesConfigMapName(cr *apiv1.PerconaServerMySQL) string {
	return Name(cr) + "-advertised-addresses"
}

// AdvertisedAddressFromService returns the address a LoadBalancer Service is
// reachable at: the first ingress IP, else its hostname, else "".
func AdvertisedAddressFromService(svc *corev1.Service) string {
	ingress := svc.Status.LoadBalancer.Ingress
	if len(ingress) == 0 {
		return ""
	}
	if ingress[0].IP != "" {
		return ingress[0].IP
	}
	return ingress[0].Hostname
}

func AdvertisedAddressesConfigMap(cr *apiv1.PerconaServerMySQL, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		Name:        AdvertisedAddressesConfigMapName(cr),
		Namespace:   cr.Namespace,
		Labels:      Labels(cr),
		Annotations: cr.GlobalAnnotations(),
		Data:        data,
	}
}
