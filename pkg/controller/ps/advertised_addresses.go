package ps

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

// reconcile the ConfigMap that maintains the mapping of MySQL pods -> per-pod LB addresses.
func (r *PerconaServerMySQLReconciler) reconcileAdvertisedAddresses(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.MySQLPerPodLoadBalancer() {
		return nil
	}

	exposer := mysql.Exposer(*cr)
	podNames := make([]string, 0, cr.Spec.MySQL.Size)
	current := make(map[string]string, cr.Spec.MySQL.Size)
	for i := range int(cr.Spec.MySQL.Size) {
		podName := mysql.PodName(cr, i)
		podNames = append(podNames, podName)

		svc := new(corev1.Service)
		nn := types.NamespacedName{Name: exposer.Name(strconv.Itoa(i)), Namespace: cr.Namespace}
		if err := r.Get(ctx, nn, svc); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return errors.Wrapf(err, "get service %s", nn.Name)
		}

		if addr := mysql.AdvertisedAddressFromService(svc); addr != "" {
			current[podName] = addr
		}
	}

	previous, err := r.advertisedAddresses(ctx, cr)
	if err != nil {
		return err
	}
	next := mergeAdvertisedAddresses(previous, current, podNames)

	// Mark pods before writing the ConfigMap: once it holds the new value the
	// change can no longer be detected, so a failure here must stop the write.
	if cr.AdvertisesExternalAddress() {
		log := logf.FromContext(ctx)
		for _, podName := range staleAdvertisedAddressPods(previous, next) {
			pod := &corev1.Pod{Name: podName, Namespace: cr.Namespace}
			err := k8s.AnnotateObject(ctx, r.Client, pod, map[naming.AnnotationKey]string{
				naming.AnnotationStaleAdvertisedAddress: "true",
			})
			if err != nil {
				if k8serrors.IsNotFound(err) {
					continue
				}
				return errors.Wrapf(err, "mark pod %s as having a stale advertised address", podName)
			}
			log.Info("Advertised address changed, pod will be restarted",
				"pod", podName, "old", previous[podName], "new", next[podName])
		}
	}

	cm := mysql.AdvertisedAddressesConfigMap(cr, next)
	if err := k8s.EnsureObjectWithHash(ctx, r.Client, cr, cm, r.Scheme); err != nil {
		return errors.Wrap(err, "ensure advertised addresses configmap")
	}

	return nil
}

// memberPodName maps a primary/member host, as reported by Group Replication
// (MEMBER_HOST) or Orchestrator, to a MySQL pod name. In group replication the
// host may be the pod's advertised LoadBalancer address, so the name cannot be
// parsed out of it. Orchestrator reports internal names, sometimes just the pod
// name.
func (r *PerconaServerMySQLReconciler) memberPodName(ctx context.Context, cr *apiv1.PerconaServerMySQL, host string) (string, error) {
	if !cr.AppliedIsGR() {
		return strings.SplitN(host, ".", 2)[0], nil
	}

	advertised, err := r.advertisedAddresses(ctx, cr)
	if err != nil {
		return "", err
	}
	name, ok := mysql.PodNameFromMemberAddress(cr, host, advertised)
	if !ok {
		return "", errors.Errorf("no MySQL pod matches member host %q", host)
	}
	return name, nil
}

// mergeAdvertisedAddresses builds the next ConfigMap data for podNames: the
// Service's current address when non-empty, else the previous value, so a
// recreated Service still waiting for an IP is seen as a change once the new IP
// arrives. Pods with neither are absent; pods not in podNames are dropped.
func mergeAdvertisedAddresses(previous, current map[string]string, podNames []string) map[string]string {
	next := make(map[string]string, len(podNames))
	for _, name := range podNames {
		if addr := current[name]; addr != "" {
			next[name] = addr
		} else if addr := previous[name]; addr != "" {
			next[name] = addr
		}
	}
	return next
}

// staleAdvertisedAddressPods returns, sorted, the pods whose address changed.
// A new entry or an entry dropped by a scale-down is not a change.
func staleAdvertisedAddressPods(previous, next map[string]string) []string {
	var stale []string
	for name, old := range previous {
		if addr, ok := next[name]; ok && old != "" && addr != old {
			stale = append(stale, name)
		}
	}
	slices.Sort(stale)
	return stale
}

func podToRestartForStaleAddress(pods []corev1.Pod) *corev1.Pod {
	sorted := slices.Clone(pods)
	slices.SortFunc(sorted, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })

	var primary *corev1.Pod
	for i := range sorted {
		pod := &sorted[i]
		if pod.Annotations[naming.AnnotationStaleAdvertisedAddress.String()] != "true" {
			continue
		}
		if pod.Labels[naming.LabelMySQLPrimary] == "true" {
			primary = pod
			continue
		}
		return pod
	}
	return primary
}

// reconcileStaleAdvertisedAddresses restarts one pod marked with
// AnnotationStaleAdvertisedAddress per reconcile, only while all pods are ready
// and no backup is running. The recreated pod reads its new address and carries
// no annotation.
func (r *PerconaServerMySQLReconciler) reconcileStaleAdvertisedAddresses(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.AdvertisesExternalAddress() {
		return nil
	}

	pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return errors.Wrap(err, "get pods")
	}
	if len(pods) != int(cr.Spec.MySQL.Size) {
		return nil
	}
	for _, pod := range pods {
		if !k8s.IsPodReady(pod) {
			return nil
		}
	}

	pod := podToRestartForStaleAddress(pods)
	if pod == nil {
		return nil
	}

	running, err := r.isBackupRunning(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "check running backups")
	}
	if running {
		return nil
	}

	// Move the primary away first, like SmartUpdate, so running transactions
	// finish and writes don't wait for an election. The primary is restarted
	// last, so every secondary already reports its current address and the
	// switchover can confirm the target as the new primary.
	if pod.Labels[naming.LabelMySQLPrimary] == "true" {
		secondaries := slices.DeleteFunc(slices.Clone(pods), func(p corev1.Pod) bool {
			return p.Name == pod.Name
		})
		target, err := selectPrimaryCandidate(secondaries)
		if err != nil {
			return errors.Wrap(err, "select primary candidate")
		}
		if err := r.switchOverAndWait(ctx, cr, pod, target); err != nil {
			return errors.Wrap(err, "switchover")
		}
	}

	logf.FromContext(ctx).Info("Restarting pod to update report_host", "pod", pod.Name)
	if err := r.Delete(ctx, pod); client.IgnoreNotFound(err) != nil {
		return errors.Wrapf(err, "delete pod %s", pod.Name)
	}
	return nil
}

// advertisedAddresses returns the pod name → advertised address map. A missing
// ConfigMap yields an empty map.
func (r *PerconaServerMySQLReconciler) advertisedAddresses(ctx context.Context, cr *apiv1.PerconaServerMySQL) (map[string]string, error) {
	cm := new(corev1.ConfigMap)
	nn := types.NamespacedName{Name: mysql.AdvertisedAddressesConfigMapName(cr), Namespace: cr.Namespace}
	if err := r.Get(ctx, nn, cm); err != nil {
		if k8serrors.IsNotFound(err) {
			return map[string]string{}, nil
		}
		return nil, errors.Wrap(err, "get advertised addresses configmap")
	}

	if cm.Data == nil {
		return map[string]string{}, nil
	}
	return cm.Data, nil
}
