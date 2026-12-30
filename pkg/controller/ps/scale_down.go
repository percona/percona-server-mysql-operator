package ps

import (
	"context"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

const eventScaleDownWaiting = "ScaleDownWaiting"

// safeMySQLReplicas returns the replica count to render for the MySQL
// StatefulSet. A scale-down that would remove the primary's pod keeps the
// current count until the primary has moved to a pod the scale-down keeps.
func (r *PerconaServerMySQLReconciler) safeMySQLReplicas(ctx context.Context, cr *apiv1.PerconaServerMySQL, stsName string) (int32, error) {
	size := cr.MySQLSpec().Size
	if size < 1 {
		return size, nil
	}

	sts := new(appsv1.StatefulSet)
	if err := r.Get(ctx, types.NamespacedName{Name: stsName, Namespace: cr.Namespace}, sts); err != nil {
		if k8serrors.IsNotFound(err) {
			return size, nil
		}
		return 0, errors.Wrap(err, "get statefulset")
	}

	pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return 0, errors.Wrap(err, "get pods")
	}

	current := max(ptr.Deref(sts.Spec.Replicas, 0), podsInUse(pods, stsName))
	if current <= size {
		return size, nil
	}

	if err := r.switchOverBeforeScaleDown(ctx, cr, stsName, size, pods); err != nil {
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, eventScaleDownWaiting,
			"Keeping %d MySQL pods instead of %d: %s", current, size, err)
		return current, nil
	}
	return size, nil
}

func podsInUse(pods []corev1.Pod, stsName string) int32 {
	var n int32
	for _, p := range pods {
		if p.DeletionTimestamp != nil {
			continue
		}
		if ordinal, ok := podOrdinal(p.Name, stsName); ok {
			n = max(n, int32(ordinal)+1)
		}
	}
	return n
}

func (r *PerconaServerMySQLReconciler) switchOverBeforeScaleDown(ctx context.Context, cr *apiv1.PerconaServerMySQL, stsName string, size int32, pods []corev1.Pod) error {
	kept := make([]corev1.Pod, 0, size)
	for _, p := range pods {
		ordinal, ok := podOrdinal(p.Name, stsName)
		if !ok || ordinal >= int(size) {
			continue
		}
		if !k8s.IsPodReady(p) {
			return errors.Errorf("pod %s is not ready", p.Name)
		}
		kept = append(kept, p)
	}
	if len(kept) < int(size) {
		return errors.Errorf("%d of the %d pods to keep exist", len(kept), size)
	}

	primary, err := r.getPrimaryFromOrchestrator(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get primary")
	}
	primaryName, err := r.memberPodName(ctx, cr, primary.Key.Hostname)
	if err != nil {
		return errors.Wrap(err, "get primary pod name")
	}
	if !hasWritablePrimary(primary) || inTakeover(primary) {
		return errors.Errorf("primary %s cannot take writes", primaryName)
	}

	ordinal, ok := podOrdinal(primaryName, stsName)
	if !ok {
		return errors.Errorf("primary %s is not a pod of %s", primaryName, stsName)
	}
	if ordinal < int(size) {
		return nil
	}

	var primaryPod *corev1.Pod
	for i := range pods {
		if pods[i].Name == primaryName {
			primaryPod = &pods[i]
		}
	}
	if primaryPod == nil {
		return errors.Errorf("primary pod %s not found", primaryName)
	}

	if err := r.switchOverAndWait(ctx, cr, primaryPod, kept); err != nil {
		return errors.Wrap(err, "switchover")
	}

	logf.FromContext(ctx).Info("Moved the primary off a pod the scale-down removes", "from", primaryName, "size", size)
	return nil
}

func (r *PerconaServerMySQLReconciler) withServedMySQLSize(ctx context.Context, cr *apiv1.PerconaServerMySQL) (*apiv1.PerconaServerMySQL, error) {
	sts := new(appsv1.StatefulSet)
	if err := r.Get(ctx, mysql.NamespacedName(cr), sts); err != nil {
		if k8serrors.IsNotFound(err) {
			return cr, nil
		}
		return nil, errors.Wrap(err, "get statefulset")
	}

	pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return nil, errors.Wrap(err, "get pods")
	}

	replicas := max(ptr.Deref(sts.Spec.Replicas, 0), sts.Status.Replicas, podsInUse(pods, sts.Name))
	if replicas <= cr.MySQLSpec().Size {
		return cr, nil
	}

	served := cr.DeepCopy()
	served.Spec.MySQL.Size = replicas
	return served, nil
}

func podOrdinal(podName, stsName string) (int, bool) {
	suffix, ok := strings.CutPrefix(podName, stsName+"-")
	if !ok {
		return 0, false
	}

	ordinal, err := strconv.Atoi(suffix)
	if err != nil || ordinal < 0 || strconv.Itoa(ordinal) != suffix {
		return 0, false
	}
	return ordinal, true
}
