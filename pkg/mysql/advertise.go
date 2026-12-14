package mysql

import (
	"net"
	"strings"

	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

// AdvertisedAddressesMountPath is where MySQL pods find the ConfigMap that maps
// each pod name to the address it announces as report_host.
const AdvertisedAddressesMountPath = "/etc/mysql/advertised-addresses"

const advertisedAddressesVolumeName = "advertised-addresses"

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

func advertisedAddressesVolume(cr *apiv1.PerconaServerMySQL) corev1.Volume {
	return corev1.Volume{
		Name: advertisedAddressesVolumeName,
		ConfigMap: &corev1.ConfigMapVolumeSource{
			Name: AdvertisedAddressesConfigMapName(cr),
			// The ConfigMap may not exist yet; the entrypoint waits for the pod's entry.
			Optional: new(true),
		},
	}
}

func advertisedAddressesVolumeMount() corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      advertisedAddressesVolumeName,
		MountPath: AdvertisedAddressesMountPath,
		ReadOnly:  true,
	}
}

func advertisedAddressesEnv() corev1.EnvVar {
	return corev1.EnvVar{
		Name:  naming.EnvMySQLAdvertisedAddressDir,
		Value: AdvertisedAddressesMountPath,
	}
}

// PodNameFromMemberAddress maps a Group Replication member address, "host" or
// "host:port" (IPv6 in brackets), to the pod it belongs to. host is either the
// pod's internal name "<pod>.<ServiceFQDN(cr)>" or the pod's value in
// advertised. Both forms exist while a cluster switches between them.
func PodNameFromMemberAddress(
	cr *apiv1.PerconaServerMySQL,
	address string,
	advertised map[string]string,
) (string, bool) {
	host := address
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}
	if host == "" {
		return "", false
	}

	if pod, ok := strings.CutSuffix(host, "."+ServiceFQDN(cr)); ok && pod != "" && !strings.Contains(pod, ".") {
		return pod, true
	}

	for pod, addr := range advertised {
		if addr == host {
			return pod, true
		}
	}

	return "", false
}

// MemberAddressCandidates returns the addresses pod may be registered under in
// Group Replication: its advertised address (if any), then its internal name.
func MemberAddressCandidates(cr *apiv1.PerconaServerMySQL, pod *corev1.Pod, advertised map[string]string) []string {
	candidates := make([]string, 0, 2)
	if addr := advertised[pod.Name]; addr != "" {
		candidates = append(candidates, addr)
	}
	return append(candidates, PodFQDN(cr, pod))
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
