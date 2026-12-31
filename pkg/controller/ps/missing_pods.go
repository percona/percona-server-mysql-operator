package ps

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

// reconcileMissingMySQLPods creates the mysql pods that the StatefulSet holds
// back. Its OrderedReady policy doesn't recreate a deleted pod until every
// lower ordinal is ready, but a lower ordinal may need that very pod: an async
// replica isn't ready while its source is gone.
func (r *PerconaServerMySQLReconciler) reconcileMissingMySQLPods(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if cr.CompareVersion("1.4.0") < 0 {
		return nil
	}

	sts := new(appsv1.StatefulSet)
	if err := r.Get(ctx, mysql.NamespacedName(cr), sts); err != nil {
		return errors.Wrap(client.IgnoreNotFound(err), "get statefulset")
	}
	if !sts.DeletionTimestamp.IsZero() {
		return nil
	}

	started, err := r.reconcileStartedMySQLPods(ctx, cr, sts)
	if err != nil {
		return errors.Wrap(err, "reconcile started mysql pods")
	}

	// a pod labeled with an outdated revision would be restarted again
	if started == 0 || !statefulSetObserved(sts) || sts.Status.UpdateRevision == "" {
		return nil
	}

	heldBack := false
	for ordinal := range int(started) {
		name := fmt.Sprintf("%s-%d", sts.Name, ordinal)

		pod := new(corev1.Pod)
		err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: sts.Namespace}, pod)
		if client.IgnoreNotFound(err) != nil {
			return errors.Wrapf(err, "get pod %s", name)
		}
		missing := k8serrors.IsNotFound(err)
		if !missing {
			r.failedPodCreates.Delete(client.ObjectKeyFromObject(pod))
		}

		if heldBack {
			if missing {
				err = r.createHeldBackPod(ctx, cr, sts, ordinal)
			} else {
				err = r.deleteFinishedPod(ctx, cr, pod)
			}
			if err != nil {
				return err
			}
		}

		heldBack = heldBack || missing || !k8s.IsPodReady(*pod)
	}

	return nil
}

// reconcileStartedMySQLPods keeps status.startedMySQLPods up to date and returns
// it. PVCs can't tell a lost pod from one waiting its turn: they outlive a
// pause, so after an unpause every pod would look lost.
func (r *PerconaServerMySQLReconciler) reconcileStartedMySQLPods(ctx context.Context, cr *apiv1.PerconaServerMySQL, sts *appsv1.StatefulSet) (int32, error) {
	started := cr.Status.StartedMySQLPods
	replicas := ptr.Deref(sts.Spec.Replicas, 0)
	if cr.Spec.Pause {
		replicas = 0
	}

	if started < replicas {
		ready, err := r.allMySQLPodsReady(ctx, sts)
		if err != nil || !ready {
			return started, err
		}
	}

	return replicas, r.setStartedMySQLPods(ctx, cr, replicas)
}

func (r *PerconaServerMySQLReconciler) setStartedMySQLPods(ctx context.Context, cr *apiv1.PerconaServerMySQL, started int32) error {
	if cr.Status.StartedMySQLPods == started {
		return nil
	}

	if err := writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), func(status *apiv1.PerconaServerMySQLStatus) error {
		status.StartedMySQLPods = started
		return nil
	}); err != nil {
		return errors.Wrap(err, "write started mysql pods")
	}

	cr.Status.StartedMySQLPods = started
	return nil
}

func (r *PerconaServerMySQLReconciler) allMySQLPodsReady(ctx context.Context, sts *appsv1.StatefulSet) (bool, error) {
	if !statefulSetObserved(sts) || sts.Status.ReadyReplicas != *sts.Spec.Replicas {
		return false, nil
	}

	// ready replicas include terminating pods, which are about to start over
	for ordinal := range int(*sts.Spec.Replicas) {
		name := fmt.Sprintf("%s-%d", sts.Name, ordinal)

		pod := new(corev1.Pod)
		if err := r.APIReader.Get(ctx, types.NamespacedName{Name: name, Namespace: sts.Namespace}, pod); err != nil {
			return false, errors.Wrapf(client.IgnoreNotFound(err), "get pod %s", name)
		}
		if !pod.DeletionTimestamp.IsZero() || !k8s.IsPodReady(*pod) {
			return false, nil
		}
	}

	return true, nil
}

func statefulSetObserved(sts *appsv1.StatefulSet) bool {
	return sts.Status.ObservedGeneration == sts.Generation
}

func (r *PerconaServerMySQLReconciler) createHeldBackPod(ctx context.Context, cr *apiv1.PerconaServerMySQL, sts *appsv1.StatefulSet, ordinal int) error {
	pod := podFromStatefulSet(sts, ordinal)

	ok, err := r.hasMySQLClaims(ctx, sts, pod.Name)
	if err != nil || !ok {
		return err
	}

	if err := r.Create(ctx, pod); err != nil {
		if k8serrors.IsAlreadyExists(err) {
			return nil
		}
		// events are rate limited per cluster: one on every pass would use up
		// the limit and hide the failover events
		if _, reported := r.failedPodCreates.LoadOrStore(client.ObjectKeyFromObject(pod), true); !reported {
			r.Recorder.Eventf(cr, corev1.EventTypeWarning, naming.EventPodCreateFailed,
				"Could not create %s, which the StatefulSet holds back until lower ordinals are ready: %v", pod.Name, err)
		}
		return errors.Wrapf(err, "create pod %s", pod.Name)
	}

	logf.FromContext(ctx).Info("Created a pod the StatefulSet holds back", "pod", pod.Name)
	r.Recorder.Eventf(cr, corev1.EventTypeNormal, naming.EventPodCreated,
		"Created %s, which the StatefulSet holds back until lower ordinals are ready", pod.Name)
	return nil
}

// hasMySQLClaims reports whether every claim of the pod exists. A pod without
// them has never run, and new pods have to start in order.
func (r *PerconaServerMySQLReconciler) hasMySQLClaims(ctx context.Context, sts *appsv1.StatefulSet, podName string) (bool, error) {
	for _, template := range sts.Spec.VolumeClaimTemplates {
		name := claimName(template.Name, podName)

		pvc := new(corev1.PersistentVolumeClaim)
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: sts.Namespace}, pvc); err != nil {
			return false, errors.Wrapf(client.IgnoreNotFound(err), "get claim %s", name)
		}
		if !pvc.DeletionTimestamp.IsZero() {
			return false, nil
		}
	}

	return len(sts.Spec.VolumeClaimTemplates) > 0, nil
}

// deleteFinishedPod deletes a failed or completed pod so that it can be
// created again. The StatefulSet doesn't reach it behind the lower ordinal.
func (r *PerconaServerMySQLReconciler) deleteFinishedPod(ctx context.Context, cr *apiv1.PerconaServerMySQL, pod *corev1.Pod) error {
	finished := pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
	if !finished || !pod.DeletionTimestamp.IsZero() {
		return nil
	}

	if err := r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); err != nil {
		return errors.Wrapf(client.IgnoreNotFound(err), "delete pod %s", pod.Name)
	}

	logf.FromContext(ctx).Info("Deleted a finished pod", "pod", pod.Name, "phase", pod.Status.Phase, "reason", pod.Status.Reason)
	r.Recorder.Eventf(cr, corev1.EventTypeNormal, naming.EventFinishedPodDeleted,
		"Deleted %s pod %s to recreate it", pod.Status.Phase, pod.Name)
	return nil
}

// podFromStatefulSet builds the pod the StatefulSet controller would create
// for ordinal.
func podFromStatefulSet(sts *appsv1.StatefulSet, ordinal int) *corev1.Pod {
	template := sts.Spec.Template.DeepCopy()
	name := fmt.Sprintf("%s-%d", sts.Name, ordinal)

	pod := &corev1.Pod{ObjectMeta: template.ObjectMeta, Spec: template.Spec}
	pod.Name = name
	pod.Namespace = sts.Namespace
	// blockOwnerDeletion is left out: OpenShift allows it only with access to
	// statefulsets/finalizers, which the operator doesn't have
	pod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: appsv1.SchemeGroupVersion.String(),
		Kind:       "StatefulSet",
		Name:       sts.Name,
		UID:        sts.UID,
		Controller: new(true),
	}}

	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	pod.Labels[appsv1.StatefulSetPodNameLabel] = name
	pod.Labels[appsv1.PodIndexLabel] = strconv.Itoa(ordinal)
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision

	pod.Spec.Hostname = name
	pod.Spec.Subdomain = sts.Spec.ServiceName

	for _, claim := range sts.Spec.VolumeClaimTemplates {
		pod.Spec.Volumes = slices.DeleteFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
			return v.Name == claim.Name
		})
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: claim.Name,
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: claimName(claim.Name, name),
			},
		})
	}

	return pod
}

func claimName(template, podName string) string {
	return template + "-" + podName
}
