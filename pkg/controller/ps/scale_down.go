package ps

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/db"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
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
		r.scaleDownChecks.Delete(client.ObjectKeyFromObject(cr))
		return size, nil
	}

	primary, switched, err := r.switchOverBeforeScaleDown(ctx, cr, stsName, size, pods)
	if err != nil {
		r.scaleDownChecks.Delete(client.ObjectKeyFromObject(cr))
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, eventScaleDownWaiting,
			"Keeping %d MySQL pods instead of %d: %s", current, size, err)
		return current, nil
	}
	if switched {
		r.scaleDownChecks.Delete(client.ObjectKeyFromObject(cr))
		return current, nil
	}

	settled, err := r.primarySettled(ctx, cr, primary, size)
	if err != nil {
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, eventScaleDownWaiting,
			"Keeping %d MySQL pods instead of %d: %s", current, size, err)
		return current, nil
	}
	if !settled {
		return current, nil
	}

	r.scaleDownChecks.Delete(client.ObjectKeyFromObject(cr))
	return size, nil
}

const scaleDownSettle = 10 * time.Second

type scaleDownCheck struct {
	primary string
	size    int32
	since   time.Time
}

func (r *PerconaServerMySQLReconciler) primarySettled(ctx context.Context, cr *apiv1.PerconaServerMySQL, primary *corev1.Pod, size int32) (bool, error) {
	key := client.ObjectKeyFromObject(cr)
	now := time.Now()

	seen, ok := r.scaleDownChecks.Load(key)
	check, _ := seen.(scaleDownCheck)
	if !ok || check.primary != primary.Name || check.size != size {
		r.scaleDownChecks.Store(key, scaleDownCheck{primary: primary.Name, size: size, since: now})
		logf.FromContext(ctx).Info("Waiting for the primary to stay writable before scaling down",
			"primary", primary.Name, "size", size, "wait", scaleDownSettle)
		return false, nil
	}
	if now.Sub(check.since) < scaleDownSettle {
		return false, nil
	}

	pass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return false, errors.Wrap(err, "get operator password")
	}
	mgr := db.NewReplicationManager(primary, r.ClientCmd, apiv1.UserOperator, pass, mysql.PodFQDN(cr, primary))
	_, _, writable, err := mgr.GTIDState(ctx)
	if err != nil {
		r.scaleDownChecks.Delete(key)
		return false, errors.Wrapf(err, "check primary %s", primary.Name)
	}
	if !writable {
		r.scaleDownChecks.Delete(key)
		return false, errors.Errorf("primary %s is read-only", primary.Name)
	}
	return true, nil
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

func (r *PerconaServerMySQLReconciler) switchOverBeforeScaleDown(ctx context.Context, cr *apiv1.PerconaServerMySQL, stsName string, size int32, pods []corev1.Pod) (*corev1.Pod, bool, error) {
	kept := make([]corev1.Pod, 0, size)
	for _, p := range pods {
		ordinal, ok := podOrdinal(p.Name, stsName)
		if !ok || ordinal >= int(size) {
			continue
		}
		if !k8s.IsPodReady(p) {
			return nil, false, errors.Errorf("pod %s is not ready", p.Name)
		}
		kept = append(kept, p)
	}
	if len(kept) < int(size) {
		return nil, false, errors.Errorf("%d of the %d pods to keep exist", len(kept), size)
	}

	primary, err := r.getPrimaryFromOrchestrator(ctx, cr)
	if err != nil {
		return nil, false, errors.Wrap(err, "get primary")
	}
	primaryName, err := r.memberPodName(ctx, cr, primary.Key.Hostname)
	if err != nil {
		return nil, false, errors.Wrap(err, "get primary pod name")
	}
	if !hasWritablePrimary(primary) || inTakeover(primary) {
		return nil, false, errors.Errorf("primary %s cannot take writes", primaryName)
	}

	ordinal, ok := podOrdinal(primaryName, stsName)
	if !ok {
		return nil, false, errors.Errorf("primary %s is not a pod of %s", primaryName, stsName)
	}

	idx := slices.IndexFunc(pods, func(p corev1.Pod) bool { return p.Name == primaryName })
	if idx < 0 {
		return nil, false, errors.Errorf("primary pod %s not found", primaryName)
	}
	primaryPod := &pods[idx]

	if ordinal < int(size) {
		if err := r.keptReplicaCaughtUp(ctx, cr, stsName, size, primaryName); err != nil {
			return nil, false, err
		}
		return primaryPod, false, nil
	}

	if err := r.switchOverAndWait(ctx, cr, primaryPod, kept); err != nil {
		return nil, false, errors.Wrap(err, "switchover")
	}

	logf.FromContext(ctx).Info("Moved the primary off a pod the scale-down removes", "from", primaryName, "size", size)
	return nil, true, nil
}

func (r *PerconaServerMySQLReconciler) keptReplicaCaughtUp(ctx context.Context, cr *apiv1.PerconaServerMySQL, stsName string, size int32, primaryName string) error {
	if size < 2 {
		return nil
	}

	orcPod, err := getReadyOrcPod(ctx, r.Client, cr)
	if err != nil {
		return errors.Wrap(err, "get orchestrator pod")
	}
	cluster, err := orchestrator.ResolveCluster(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		return errors.Wrap(err, "resolve cluster")
	}
	instances, err := orchestrator.Cluster(ctx, r.ClientCmd, orcPod, cluster)
	if err != nil {
		return errors.Wrap(err, "get cluster instances")
	}
	catchUp, err := orchestrator.SwitchoverCatchUp(cr)
	if err != nil {
		return errors.Wrap(err, "switchover catch-up")
	}

	return caughtUpReplicaKept(instances, stsName, size, primaryName, catchUp)
}

func caughtUpReplicaKept(instances []*orchestrator.Instance, stsName string, size int32, primaryName string, maxLag time.Duration) error {
	var removedFit []string
	var keptReasons []string
	for _, inst := range instances {
		if inst.Alias == primaryName {
			continue
		}
		ordinal, ok := podOrdinal(inst.Alias, stsName)
		if !ok {
			continue
		}
		reason := inst.SwitchoverUnfitReason(maxLag)
		switch {
		case ordinal < int(size) && reason == "":
			return nil
		case ordinal < int(size):
			keptReasons = append(keptReasons, inst.Alias+": "+reason)
		case reason == "":
			removedFit = append(removedFit, inst.Alias)
		}
	}
	if len(removedFit) == 0 {
		return nil
	}

	slices.Sort(removedFit)
	if len(keptReasons) == 0 {
		return errors.Errorf("only %s, which the scale-down removes, is caught up with the primary; orchestrator knows no replica the scale-down keeps",
			strings.Join(removedFit, ", "))
	}
	slices.Sort(keptReasons)
	return errors.Errorf("only %s, which the scale-down removes, is caught up with the primary; %s",
		strings.Join(removedFit, ", "), strings.Join(keptReasons, "; "))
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
