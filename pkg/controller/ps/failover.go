package ps

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

const (
	// forcePromoteAny is the annotation value that leaves the choice of which
	// replica to promote to the operator.
	forcePromoteAny = "true"
	// forcePromoteDowntime keeps orchestrator's own recoveries off the old
	// primary for as long as a forced takeover can take.
	forcePromoteDowntime = 5 * time.Minute

	reasonPrimaryWritable         = "PrimaryWritable"
	reasonOrchestratorUnavailable = "OrchestratorUnavailable"
	reasonSwitchover              = "Switchover"
	reasonRecovering              = "Recovering"
	reasonFailoverAborted         = "FailoverAborted"
)

// reconcileAsyncFailover keeps the cluster's failover state visible and serves
// the break-glass annotation.
func (r *PerconaServerMySQLReconciler) reconcileAsyncFailover(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.Spec.MySQL.IsAsync() || !cr.OrchestratorEnabled() || cr.Spec.Orchestrator.Size <= 0 {
		return r.updateFailoverConditions(ctx, cr, removeFailoverConditions)
	}

	_, forcePromote := cr.GetAnnotations()[naming.AnnotationForcePromote.String()]
	if cr.MySQLSpec().Size <= 1 && !forcePromote {
		return r.updateFailoverConditions(ctx, cr, removeFailoverConditions)
	}

	var obs failoverObservation

	orcPod, err := getReadyOrcPod(ctx, r.Client, cr)
	if err != nil {
		return r.reconcileFailoverConditions(ctx, cr, obs)
	}

	cluster, err := orchestrator.ResolveCluster(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		if forcePromote {
			return r.refuseForcePromote(ctx, cr, err)
		}

		return r.reconcileFailoverConditions(ctx, cr, obs)
	}

	r.reconcileStaleRecoveries(ctx, cr, orcPod)

	primary, err := orchestrator.ClusterPrimary(ctx, r.ClientCmd, orcPod, cluster)
	if err != nil {
		if forcePromote {
			return r.refuseForcePromote(ctx, cr, errors.Wrap(err, "orchestrator does not know the cluster's primary"))
		}

		return r.reconcileFailoverConditions(ctx, cr, obs)
	}

	if err := r.reconcileForcePromote(ctx, cr, orcPod, cluster, primary); err != nil {
		return err
	}

	obs.primary = primary
	if !hasWritablePrimary(primary) && !isSwitchover(primary) {
		obs.firstSeen, obs.seenKnown = r.failoverFirstSeen(ctx, cr, primary.Key.Hostname)
	}

	return r.reconcileFailoverConditions(ctx, cr, obs)
}

// hasWritablePrimary reports whether the cluster can take writes right now.
func hasWritablePrimary(primary *orchestrator.Instance) bool {
	return !primary.ReadOnly && primary.IsLastCheckValid
}

func isSwitchover(primary *orchestrator.Instance) bool {
	return primary.IsDowntimed && primary.DowntimeReason == orchestrator.DowntimeReasonSwitchover
}

// failoverObservation is what orchestrator and the pre-failover hook report
// about the cluster's primary.
type failoverObservation struct {
	// primary is nil when orchestrator could not tell it.
	primary *orchestrator.Instance
	// firstSeen is when the hook first saw the primary fail, zero when it is
	// not timing a failover of it.
	firstSeen time.Time
	// seenKnown is false when the hook's timing could not be read.
	seenKnown bool
}

// failoverFirstSeen returns when the hook first saw source fail. Only the raft
// leader runs the hook and a new leader restarts the clock, so the latest mark
// across the orchestrators is the one that counts.
func (r *PerconaServerMySQLReconciler) failoverFirstSeen(ctx context.Context, cr *apiv1.PerconaServerMySQL, source string) (time.Time, bool) {
	log := logf.FromContext(ctx).WithName("failoverFirstSeen")

	pods, err := k8s.PodsByLabels(ctx, r.Client, orchestrator.MatchLabels(cr), cr.Namespace)
	if err != nil {
		log.V(1).Info("Could not list the orchestrator pods", "error", err.Error())
		return time.Time{}, false
	}

	var latest time.Time
	for i := range pods {
		if pods[i].Status.Phase != corev1.PodRunning {
			continue
		}

		seen, err := orchestrator.Failovers(ctx, r.ClientCmd, &pods[i])
		if err != nil {
			log.V(1).Info("Could not read the failover timing", "pod", pods[i].Name, "error", err.Error())
			return time.Time{}, false
		}

		if first, ok := seen[source]; ok && first.After(latest) {
			latest = first
		}
	}

	return latest, true
}

func (r *PerconaServerMySQLReconciler) reconcileFailoverConditions(ctx context.Context, cr *apiv1.PerconaServerMySQL, obs failoverObservation) error {
	spec := cr.FailoverSpec()
	now := time.Now()

	return r.updateFailoverConditions(ctx, cr, func(conds *[]metav1.Condition) {
		setFailoverConditions(conds, cr.Generation, spec, obs, now)
	})
}

// updateFailoverConditions writes the status only when update changes the
// conditions.
func (r *PerconaServerMySQLReconciler) updateFailoverConditions(ctx context.Context, cr *apiv1.PerconaServerMySQL, update func(*[]metav1.Condition)) error {
	conds := slices.Clone(cr.Status.Conditions)
	update(&conds)
	if equality.Semantic.DeepEqual(conds, cr.Status.Conditions) {
		return nil
	}

	return writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), func(status *apiv1.PerconaServerMySQLStatus) error {
		update(&status.Conditions)
		return nil
	})
}

func removeFailoverConditions(conds *[]metav1.Condition) {
	meta.RemoveStatusCondition(conds, apiv1.ConditionAsyncFailoverBlocked)
	meta.RemoveStatusCondition(conds, apiv1.ConditionPrimaryWritable)
	meta.RemoveStatusCondition(conds, apiv1.ConditionFailoverInProgress)
}

// setFailoverConditions keeps PrimaryWritable up to date and sets
// FailoverInProgress only while the hook is still within its timeout.
func setFailoverConditions(conds *[]metav1.Condition, generation int64, spec *apiv1.FailoverSpec, obs failoverObservation, now time.Time) {
	meta.RemoveStatusCondition(conds, apiv1.ConditionAsyncFailoverBlocked)

	writable := metav1.Condition{
		Type:               apiv1.ConditionPrimaryWritable,
		ObservedGeneration: generation,
	}

	primary := obs.primary
	switch {
	case primary == nil || primary.Alias == "":
		writable.Status = metav1.ConditionUnknown
		writable.Reason = reasonOrchestratorUnavailable
		writable.Message = "Orchestrator could not tell the cluster's primary"
	case hasWritablePrimary(primary):
		writable.Status = metav1.ConditionTrue
		writable.Reason = reasonPrimaryWritable
		writable.Message = "The cluster has a writable primary"
	case isSwitchover(primary):
		writable.Status = metav1.ConditionFalse
		writable.Reason = reasonSwitchover
		writable.Message = "The primary is read-only while a replica catches up to take over from it"
	}

	if writable.Reason != "" {
		meta.SetStatusCondition(conds, writable)
		meta.RemoveStatusCondition(conds, apiv1.ConditionFailoverInProgress)
		return
	}

	deadline := obs.firstSeen.Add(spec.TimeoutDuration())

	var recovering bool
	switch {
	case !obs.seenKnown:
		// keep whatever the last reconcile saw rather than flip on a read error
		recovering = meta.FindStatusCondition(*conds, apiv1.ConditionFailoverInProgress) != nil
	case obs.firstSeen.IsZero():
		recovering = false
	case spec.OnTimeout == apiv1.FailoverPolicyForce:
		// the timeout ends in a promotion, not an abort
		recovering = true
	default:
		recovering = now.Before(deadline)
	}

	writable.Status = metav1.ConditionFalse

	if !recovering {
		writable.Reason = reasonFailoverAborted
		writable.Message = "The cluster has no writable primary and no failover is running. A failover may have aborted" +
			" because the transactions stranded on the old primary could not be recovered; see the cluster's events." +
			" Annotating the cluster with " + naming.AnnotationForcePromote.String() + " promotes a replica anyway."
		meta.SetStatusCondition(conds, writable)
		meta.RemoveStatusCondition(conds, apiv1.ConditionFailoverInProgress)
		return
	}

	writable.Reason = reasonRecovering
	writable.Message = "A failover is running, see the " + apiv1.ConditionFailoverInProgress + " condition"
	meta.SetStatusCondition(conds, writable)

	if !obs.seenKnown {
		return
	}

	meta.SetStatusCondition(conds, metav1.Condition{
		Type:               apiv1.ConditionFailoverInProgress,
		Status:             metav1.ConditionTrue,
		Reason:             reasonRecovering,
		ObservedGeneration: generation,
		Message: fmt.Sprintf("Recovering the transactions stranded on %s before a replica is promoted."+
			" The cluster has no writable primary until that is done or until %s, when the %s policy applies.",
			primary.Key.Hostname, deadline.UTC().Format(time.RFC3339), spec.OnTimeout),
	})
}

// reconcileForcePromote serves percona.com/force-promote-with-possible-data-loss.
func (r *PerconaServerMySQLReconciler) reconcileForcePromote(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	orcPod *corev1.Pod,
	cluster string,
	primary *orchestrator.Instance,
) error {
	value, ok := cr.GetAnnotations()[naming.AnnotationForcePromote.String()]
	if !ok {
		return nil
	}

	log := logf.FromContext(ctx).WithName("forcePromote")

	// A forced takeover neither fences nor re-points the old primary. With
	// one that still takes writes, the promoted replica misses them and the
	// old primary is left running on its own.
	if hasWritablePrimary(primary) {
		return r.refuseWritablePrimary(ctx, cr, primary.Alias)
	}

	if primary.Key.Hostname == "" {
		return r.refuseForcePromote(ctx, cr, errors.New("orchestrator does not know the cluster's primary"))
	}

	instances, err := orchestrator.Cluster(ctx, r.ClientCmd, orcPod, cluster)
	if err != nil {
		return errors.Wrap(err, "get cluster instances")
	}

	candidate, err := forcePromoteCandidate(instances, value)
	if err != nil {
		r.Recorder.Event(cr, corev1.EventTypeWarning, naming.EventFailoverForced, err.Error())
		return r.consumeForcePromote(ctx, cr)
	}

	if primary.Alias == candidate {
		log.Info("Requested candidate is already the primary, nothing to promote", "candidate", candidate)
		return r.consumeForcePromote(ctx, cr)
	}

	host, port := primary.Key.Hostname, int(primary.Key.Port)

	// someone else's downtime
	if primary.IsDowntimed && primary.DowntimeReason != orchestrator.DowntimeReasonForcePromote {
		return errors.Errorf("%s is downtimed by %s (%s)", host, primary.DowntimeOwner, primary.DowntimeReason)
	}

	if err := orchestrator.BeginDowntime(ctx, r.ClientCmd, orcPod, host, port,
		orchestrator.DowntimeOwner, orchestrator.DowntimeReasonForcePromote, int(forcePromoteDowntime.Seconds())); err != nil {
		return errors.Wrapf(err, "begin downtime on %s", host)
	}
	takenOver := false
	defer func() {
		if takenOver {
			return
		}
		if err := orchestrator.EndDowntime(context.WithoutCancel(ctx), r.ClientCmd, orcPod, host, port); err != nil {
			log.Error(err, "failed to end the downtime", "instance", host)
		}
	}()

	fresh, err := orchestrator.RefreshInstance(ctx, r.ClientCmd, orcPod, host, port)
	// retry if last check is not valid
	toleratedUnreachable := errors.Is(err, orchestrator.ErrInstanceUnreachable) && !primary.IsLastCheckValid
	switch {
	case err != nil && !toleratedUnreachable:
		return errors.Wrapf(err, "refresh %s", host)
	case err != nil:
		log.Info("Old primary is unreachable, taking over", "primary", host)
	case hasWritablePrimary(fresh):
		return r.refuseWritablePrimary(ctx, cr, primary.Alias)
	default:
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, naming.EventFailoverForced,
			"Refusing to force a promotion: %s is back read-only. Orchestrator makes it writable only once"+
				" a replica of it is replicating, with its IO and SQL threads running; check the replicas'"+
				" replication status.", primary.Alias)
		return r.consumeForcePromote(ctx, cr)
	}

	if err := orchestrator.RegisterCandidate(ctx, r.ClientCmd, orcPod, candidate, mysql.DefaultPort, orchestrator.PromotionRulePrefer); err != nil {
		return errors.Wrapf(err, "register %s as promotion candidate", candidate)
	}

	log.Info("Forcing promotion", "candidate", candidate)

	err = orchestrator.ForceMasterTakeover(ctx, r.ClientCmd, orcPod, cluster, candidate, mysql.DefaultPort)
	if errors.Is(err, orchestrator.ErrRecoveryNotAttempted) {
		// After an aborted failover orchestrator retries the dead primary's
		// recovery every second, and the takeover lost the race to one of them.
		return errors.Wrapf(err, "force the promotion of %s", candidate)
	}

	defer func() {
		if err := r.consumeForcePromote(ctx, cr); err != nil {
			log.Error(err, "failed to remove the annotation", "annotation", naming.AnnotationForcePromote)
		}
	}()

	if err != nil {
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, naming.EventFailoverForced,
			"Could not force the promotion of %s: %v", candidate, err)
		return nil
	}
	takenOver = true

	r.Recorder.Eventf(cr, corev1.EventTypeWarning, naming.EventFailoverForced,
		"Forced the promotion of %s on request. Transactions the old primary committed and never"+
			" delivered are lost.", candidate)

	return nil
}

func (r *PerconaServerMySQLReconciler) refuseWritablePrimary(ctx context.Context, cr *apiv1.PerconaServerMySQL, alias string) error {
	r.Recorder.Eventf(cr, corev1.EventTypeWarning, naming.EventFailoverForced,
		"Refusing to force a promotion: %s is a writable primary. Forcing one is only for a cluster"+
			" left without a writable primary.", alias)
	return r.consumeForcePromote(ctx, cr)
}

// refuseForcePromote answers the annotation when orchestrator cannot say which
// instance is the primary, or which cluster is this one. A forced takeover
// demotes the primary, so without one there is nothing orchestrator can do,
// and leaving the annotation in place would only hide that.
func (r *PerconaServerMySQLReconciler) refuseForcePromote(ctx context.Context, cr *apiv1.PerconaServerMySQL, cause error) error {
	r.Recorder.Eventf(cr, corev1.EventTypeWarning, naming.EventFailoverForced,
		"Could not force a promotion: %v", cause)

	return r.consumeForcePromote(ctx, cr)
}

func (r *PerconaServerMySQLReconciler) consumeForcePromote(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	return k8s.DeannotateObject(ctx, r.Client, cr, naming.AnnotationForcePromote)
}

// forcePromoteCandidate resolves the annotation's value to a pod that can be
// promoted. "true" leaves the choice to the operator, which ranks the replicas
// the same way the failover hook does.
func forcePromoteCandidate(instances []*orchestrator.Instance, value string) (string, error) {
	if value != forcePromoteAny {
		for _, instance := range instances {
			if instance.Alias == value {
				return value, nil
			}
		}

		return "", errors.Errorf("%s is not an instance of this cluster, refusing to promote it", value)
	}

	candidate, ok := orchestrator.BestCandidate(instances)
	if !ok {
		return "", errors.New("the cluster has no replica to promote")
	}

	return candidate.Hostname, nil
}

// staleRecoveryComment is what orchestrator's audit shows for the
// acknowledgements the operator makes.
const staleRecoveryComment = "percona-server-mysql-operator: recovery left active with nothing to end it"

// reconcileStaleRecoveries acknowledges the recoveries orchestrator still
// holds in their active period although nothing is left to end them. They are
// looked up by alias: a recovery keeps the cluster name it started with, which
// the promotion it made replaced.
func (r *PerconaServerMySQLReconciler) reconcileStaleRecoveries(ctx context.Context, cr *apiv1.PerconaServerMySQL, orcPod *corev1.Pod) {
	log := logf.FromContext(ctx).WithName("staleRecoveries")

	recs, err := orchestrator.UnacknowledgedRecoveries(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		log.V(1).Info("Could not read the unacknowledged recoveries", "error", err.Error())
		return
	}

	live, claimsKnown := r.liveRecoveryClaims(ctx, cr, recs)

	for _, rec := range staleRecoveries(recs, live, claimsKnown, time.Now()) {
		if err := orchestrator.AckRecovery(ctx, r.ClientCmd, orcPod, rec.UID, staleRecoveryComment); err != nil {
			log.Error(err, "failed to acknowledge the recovery", "uid", rec.UID, "failed", rec.Analysis.FailedKey.Hostname)
			continue
		}

		log.Info("Acknowledged a recovery orchestrator left active",
			"uid", rec.UID, "analysis", rec.Analysis.Analysis, "failed", rec.Analysis.FailedKey.Hostname, "ended", rec.Ended())
	}
}

// liveRecoveryClaims collects the recoveries whose pre-failover hook is still
// in flight on any orchestrator.
func (r *PerconaServerMySQLReconciler) liveRecoveryClaims(ctx context.Context, cr *apiv1.PerconaServerMySQL, recs []orchestrator.Recovery) (map[string]bool, bool) {
	live := make(map[string]bool)

	needed := false
	for _, rec := range recs {
		if rec.IsActive && !rec.Ended() {
			needed = true
			break
		}
	}
	if !needed {
		return live, false
	}

	pods, err := k8s.PodsByLabels(ctx, r.Client, orchestrator.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return live, false
	}

	for i := range pods {
		// A hook dies with its orchestrator, so a pod that is not running holds
		// no claim that matters.
		if pods[i].Status.Phase != corev1.PodRunning {
			continue
		}

		uids, err := orchestrator.LiveClaims(ctx, r.ClientCmd, &pods[i])
		if err != nil {
			return live, false
		}
		for _, uid := range uids {
			live[uid] = true
		}
	}

	return live, true
}

// staleRecoveries picks the active recoveries nothing is left to end.
func staleRecoveries(recs []orchestrator.Recovery, live map[string]bool, claimsKnown bool, now time.Time) []orchestrator.Recovery {
	var stale []orchestrator.Recovery

	for _, rec := range recs {
		if !rec.IsActive {
			continue
		}

		if rec.Ended() {
			stale = append(stale, rec)
			continue
		}

		if !claimsKnown || live[rec.UID] {
			continue
		}

		started, ok := rec.Started()
		if !ok || now.Sub(started) < orchestrator.RecoveryClaimIdle {
			continue
		}

		stale = append(stale, rec)
	}

	return stale
}
