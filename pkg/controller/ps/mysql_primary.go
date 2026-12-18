package ps

import (
	"context"
	"fmt"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	k8sretry "k8s.io/client-go/util/retry"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/topology"
)

// reconcileGRMySQLPrimaryLabel when cluster type is group replication, it reconciles
// the primary pod based on the mysql cluster state by adding to it the respective label.
func (r *PerconaServerMySQLReconciler) reconcileGRMySQLPrimaryLabel(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	logger := logf.FromContext(ctx)

	if !cr.AppliedIsGR() {
		return nil
	}

	operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		// the internal secret for the password might not be available immediately
		if k8serrors.IsNotFound(errors.Cause(err)) {
			return nil
		}
		return errors.Wrap(err, "get operator password")
	}
	top, err := topology.GroupReplication(ctx, r.Client, r.ClientCmd, cr, operatorPass)
	if err != nil {
		if errors.Is(err, topology.ErrNoPrimary) {
			logger.Error(err, "failed to get topology")
			return nil
		}
		return errors.Wrap(err, "get topology")
	}

	if top.Primary == "" {
		return nil
	}

	advertised, err := r.advertisedAddresses(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get advertised addresses")
	}

	primaryPodName, ok := mysql.PodNameFromMemberAddress(cr, top.Primary, advertised)
	if !ok {
		logger.Error(errors.Errorf("no pod matches address %q", top.Primary), "get primary pod name")
		return nil
	}

	pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return errors.Wrap(err, "get pods")
	}

	var currentPrimaryPod *corev1.Pod
	var correctPrimaryPod *corev1.Pod

	for i, pod := range pods {
		if pod.Labels[naming.LabelMySQLPrimary] == "true" {
			currentPrimaryPod = &pods[i]
		}
		if pod.Name == primaryPodName {
			correctPrimaryPod = &pods[i]
		}
	}

	if currentPrimaryPod != nil && correctPrimaryPod != nil && currentPrimaryPod.Name == correctPrimaryPod.Name {
		return nil
	}

	if currentPrimaryPod != nil && (correctPrimaryPod == nil || currentPrimaryPod.Name != correctPrimaryPod.Name) {
		logger.Info(fmt.Sprintf("Removing primary label from pod %s", currentPrimaryPod.Name))
		if err := r.removePrimaryLabel(ctx, currentPrimaryPod); err != nil {
			return errors.Wrap(err, "remove primary label from wrong pod")
		}
	}

	if correctPrimaryPod != nil {
		logger.Info(fmt.Sprintf("Assigning primary label to pod %s", correctPrimaryPod.Name))
		if err := r.assignPrimaryLabel(ctx, correctPrimaryPod); err != nil {
			return errors.Wrap(err, "assign primary label to correct pod")
		}
	}

	return nil
}

// removePrimaryLabel removes the primary label from a pod
func (r *PerconaServerMySQLReconciler) removePrimaryLabel(ctx context.Context, pod *corev1.Pod) error {
	return k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		p := &corev1.Pod{}
		if err := r.Get(ctx, types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, p); err != nil {
			return errors.Wrap(err, "get pod")
		}

		if p.Labels == nil {
			return nil
		}

		if _, exists := p.Labels[naming.LabelMySQLPrimary]; !exists {
			return nil
		}

		delete(p.Labels, naming.LabelMySQLPrimary)

		if err := r.Update(ctx, p); err != nil {
			return errors.Wrap(err, "update pod to remove primary label")
		}

		return nil
	})
}

// ensurePrimaryLabel makes the pod named primary the only one with the primary
// label. A hook that failed half-way can leave the label on the old primary.
func (r *PerconaServerMySQLReconciler) ensurePrimaryLabel(ctx context.Context, pods []corev1.Pod, primary string) error {
	log := logf.FromContext(ctx)

	var primaryPod *corev1.Pod
	for i := range pods {
		if pods[i].Name == primary {
			primaryPod = &pods[i]
			break
		}
	}
	if primaryPod == nil {
		return nil
	}

	for i := range pods {
		if pods[i].Name == primary || pods[i].Labels[naming.LabelMySQLPrimary] != "true" {
			continue
		}

		log.Info("Removing primary label", "pod", pods[i].Name, "primary", primary)
		if err := r.removePrimaryLabel(ctx, &pods[i]); err != nil {
			return errors.Wrapf(err, "remove primary label from %s", pods[i].Name)
		}
	}

	if primaryPod.Labels[naming.LabelMySQLPrimary] == "true" {
		return nil
	}

	log.Info("Labelling primary pod", "primary", primary)
	return r.assignPrimaryLabel(ctx, primaryPod)
}

// assignPrimaryLabel assigns the primary label to a pod
func (r *PerconaServerMySQLReconciler) assignPrimaryLabel(ctx context.Context, pod *corev1.Pod) error {
	return k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		p := &corev1.Pod{}
		if err := r.Get(ctx, types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, p); err != nil {
			return errors.Wrap(err, "get pod")
		}

		if p.Labels == nil {
			p.Labels = make(map[string]string)
		}

		p.Labels[naming.LabelMySQLPrimary] = "true"

		if err := r.Update(ctx, p); err != nil {
			return errors.Wrap(err, "update pod to assign primary label")
		}

		return nil
	})
}
