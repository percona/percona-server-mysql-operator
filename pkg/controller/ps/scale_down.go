package ps

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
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

	sts := new(appsv1.StatefulSet)
	if err := r.Get(ctx, types.NamespacedName{Name: stsName, Namespace: cr.Namespace}, sts); err != nil {
		if k8serrors.IsNotFound(err) {
			return size, nil
		}
		return 0, errors.Wrap(err, "get statefulset")
	}

	if sts.Spec.Replicas == nil || *sts.Spec.Replicas <= size || size < 1 {
		return size, nil
	}
	current := *sts.Spec.Replicas

	if err := r.switchOverBeforeScaleDown(ctx, cr, stsName, size); err != nil {
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, eventScaleDownWaiting,
			"Keeping %d MySQL pods instead of %d: %s", current, size, err)
		return current, nil
	}
	return size, nil
}

func (r *PerconaServerMySQLReconciler) switchOverBeforeScaleDown(ctx context.Context, cr *apiv1.PerconaServerMySQL, stsName string, size int32) error {
	primary, err := r.mysqlPrimaryPod(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get primary pod")
	}

	ordinal, ok := podOrdinal(primary.Name, stsName)
	if !ok || ordinal < int(size) {
		return nil
	}

	pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return errors.Wrap(err, "get pods")
	}

	kept := slices.DeleteFunc(pods, func(p corev1.Pod) bool {
		ordinal, ok := podOrdinal(p.Name, stsName)
		return !ok || ordinal >= int(size)
	})

	if err := r.switchOverAndWait(ctx, cr, primary, kept); err != nil {
		return errors.Wrap(err, "switchover")
	}

	logf.FromContext(ctx).Info("Moved the primary off a pod the scale-down removes", "from", primary.Name, "size", size)
	return nil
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
