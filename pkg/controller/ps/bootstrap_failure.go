package ps

import (
	corev1 "k8s.io/api/core/v1"

	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

func mysqlBootstrapFailure(pods []corev1.Pod) (string, *mysql.BootstrapFailure) {
	var podName string
	var failure *mysql.BootstrapFailure
	for _, pod := range pods {
		if failure != nil && pod.Name > podName {
			continue
		}
		if f, ok := podBootstrapFailure(&pod); ok {
			podName, failure = pod.Name, f
		}
	}
	return podName, failure
}

func podBootstrapFailure(pod *corev1.Pod) (*mysql.BootstrapFailure, bool) {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != mysql.AppName || (cs.Started != nil && *cs.Started) {
			continue
		}

		terminated := cs.State.Terminated
		if terminated == nil {
			terminated = cs.LastTerminationState.Terminated
		}
		if terminated == nil {
			return nil, false
		}
		return mysql.ParseBootstrapFailure(terminated.Message)
	}
	return nil, false
}
