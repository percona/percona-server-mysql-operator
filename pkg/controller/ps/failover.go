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
	"github.com/percona/percona-server-mysql-operator/pkg/mysql/gtid"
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
	reasonNoWritablePrimary       = "NoWritablePrimary"
	reasonOrchestratorUnavailable = "OrchestratorUnavailable"
	reasonSwitchover              = "Switchover"
	reasonRecovering              = "Recovering"
	reasonFailoverAborted         = "FailoverAborted"
	reasonFailoverUnknown         = "FailoverUnknown"
	reasonAutoRecoveryDisabled    = "AutoRecoveryDisabled"
)

// reconcileAsyncFailover clears stale recoveries and serves the break-glass
// annotation. The conditions are kept by reconcileFailoverConditions.
func (r *PerconaServerMySQLReconciler) reconcileAsyncFailover(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.Spec.MySQL.IsAsync() || !cr.OrchestratorEnabled() || cr.Spec.Orchestrator.Size <= 0 {
		return nil
	}

	_, forcePromote := cr.GetAnnotations()[naming.AnnotationForcePromote.String()]
	if cr.MySQLSpec().Size <= 1 && !forcePromote {
		return nil
	}

	orcPod, err := getReadyOrcPod(ctx, r.Client, cr)
	if err != nil {
		return nil
	}

	cluster, err := orchestrator.ResolveCluster(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		if forcePromote {
			return r.refuseForcePromote(ctx, cr, err)
		}
		return nil
	}

	r.reconcileStaleRecoveries(ctx, cr, orcPod)

	if !forcePromote {
		return nil
	}

	primary, err := orchestrator.ClusterPrimary(ctx, r.ClientCmd, orcPod, cluster)
	if err != nil {
		return r.refuseForcePromote(ctx, cr, errors.Wrap(err, "orchestrator does not know the cluster's primary"))
	}

	return r.reconcileForcePromote(ctx, cr, orcPod, cluster, primary)
}

// reconcileFailoverConditions keeps the cluster's failover state visible. It
// only reads orchestrator, so it runs before replication can fail on it.
func (r *PerconaServerMySQLReconciler) reconcileFailoverConditions(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.Spec.MySQL.IsAsync() || !cr.OrchestratorEnabled() || cr.Spec.Orchestrator.Size <= 0 || cr.MySQLSpec().Size <= 1 {
		return r.removeFailoverConditions(ctx, cr)
	}

	return r.writeFailoverConditions(ctx, cr, r.observeFailover(ctx, cr))
}

// observeFailoverTimeout bounds the look at orchestrator, so a stalled one
// shows up as Unknown conditions instead of holding the reconcile
const observeFailoverTimeout = 30 * time.Second

func (r *PerconaServerMySQLReconciler) observeFailover(ctx context.Context, cr *apiv1.PerconaServerMySQL) failoverObservation {
	var obs failoverObservation

	ctx, cancel := context.WithTimeout(ctx, observeFailoverTimeout)
	defer cancel()

	orcPod, err := getReadyOrcPod(ctx, r.Client, cr)
	if err != nil {
		return obs
	}

	cluster, err := orchestrator.ResolveCluster(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		return obs
	}

	primary, err := orchestrator.ClusterPrimary(ctx, r.ClientCmd, orcPod, cluster)
	if err != nil {
		return obs
	}

	obs.primary = primary
	obs.autoRecoveryOff = orchestrator.AutoRecoveryOff(cr)
	if cr.CompareVersion("1.4.0") >= 0 && !obs.autoRecoveryOff && primary.Alias != "" &&
		!hasWritablePrimary(primary) && !isSwitchover(primary) {
		obs.failover, obs.seenKnown = r.failoverOf(ctx, cr, primary.Key.Hostname)
	}

	return obs
}

// hasWritablePrimary reports whether the cluster can take writes right now.
func hasWritablePrimary(primary *orchestrator.Instance) bool {
	return !primary.ReadOnly && primary.IsLastCheckValid
}

// primaryNeedsWriteable reports whether the operator has to clear a live
// primary's read-only itself. Orchestrator's RecoverNonWriteableMaster does it
// for a primary with replicas, whatever the recovery filters say, but not for a
// single pod. A primary downtimed for a takeover must stay read-only; other
// downtimes, such as a backup's, don't matter.
func primaryNeedsWriteable(cr *apiv1.PerconaServerMySQL, primary *orchestrator.Instance) bool {
	if !primary.ReadOnly || !primary.IsLastCheckValid || inTakeover(primary) {
		return false
	}

	return cr.MySQLSpec().Size == 1
}

func inTakeover(primary *orchestrator.Instance) bool {
	if !primary.IsDowntimed {
		return false
	}

	return primary.DowntimeReason == orchestrator.DowntimeReasonSwitchover ||
		primary.DowntimeReason == orchestrator.DowntimeReasonForcePromote
}

// frozenByFailedTakeover reports whether a failed takeover left the primary
// read-only with nothing to make it writable again.
//
// Example: a takeover mysql-2 -> mysql-0 sets mysql-2 read-only and waits for
// mysql-0 to catch up. mysql-0 stops on a duplicate key error, the wait times
// out, and mysql-2 stays read-only. Orchestrator fixes a read-only primary only
// while one of its replicas replicates, and an operator restarted during the
// takeover never learns it failed, so we decide from the current state.
//
// We hold back while the primary is downtimed for a takeover, a forced
// promotion or an aborted failover, while any instance is writable,
// unreachable, or has a transaction the primary lacks, and while a started pod
// is missing from orchestrator, because we can't check what it holds. A
// takeover started outside the operator sets no downtime, so we can act before
// it gives up.
func frozenByFailedTakeover(primaryKey orchestrator.InstanceKey, instances []*orchestrator.Instance, pods []corev1.Pod) bool {
	known := make(map[string]struct{}, len(instances))
	var primary *orchestrator.Instance
	for _, inst := range instances {
		known[inst.Alias] = struct{}{}
		if inst.Key == primaryKey {
			primary = inst
			continue
		}
		if !inst.ReadOnly || !inst.IsLastCheckValid {
			return false
		}
	}

	if primary == nil || !primary.ReadOnly || !primary.IsLastCheckValid || primary.MasterKey.Hostname != "" {
		return false
	}
	for _, p := range pods {
		if _, ok := known[p.Name]; !ok && bootstrapped(p) {
			return false
		}
	}
	if inTakeover(primary) || (primary.IsDowntimed && primary.DowntimeReason == orchestrator.DowntimeReasonLostInRecovery) {
		return false
	}

	replicas := orchestrator.ReplicasOf(instances, primary.Key.Hostname)
	if len(replicas) == 0 {
		return false
	}
	for _, replica := range replicas {
		if replica.ReplicationIOThreadRunning && replica.ReplicationSQLThreadRunning {
			return false
		}
	}

	primarySet, err := gtid.Parse(primary.ExecutedGtidSet)
	if err != nil {
		return false
	}
	for _, inst := range instances {
		if inst == primary {
			continue
		}
		set, err := gtid.Parse(inst.ExecutedGtidSet)
		if err != nil || !set.IsSubsetOf(primarySet) {
			return false
		}
	}

	return true
}

// stillPrimary reports whether instances, read after primary, still have it as
// the writable primary. A takeover that ran in between gives it a new source, or
// leaves it out because the cluster was renamed. A failover can leave the dead
// primary in place, but not writable.
func stillPrimary(primary *orchestrator.Instance, instances []*orchestrator.Instance) bool {
	for _, instance := range instances {
		if instance.Key == primary.Key {
			return instance.MasterKey == primary.MasterKey && hasWritablePrimary(instance) && !inTakeover(instance)
		}
	}
	return false
}

func isSwitchover(primary *orchestrator.Instance) bool {
	return primary.IsDowntimed && primary.DowntimeReason == orchestrator.DowntimeReasonSwitchover
}

// failoverObservation is what orchestrator and the pre-failover hook report
// about the cluster's primary.
type failoverObservation struct {
	// primary is nil when orchestrator could not tell it.
	primary *orchestrator.Instance
	// failover is what the hook reports about the primary's failover; its
	// FirstSeen is zero when the hook is not timing one.
	failover orchestrator.Failover
	// seenKnown is false when the hook's timing could not be read.
	seenKnown bool
	// autoRecoveryOff means orchestrator starts no failover, so the hook
	// times none and is not asked
	autoRecoveryOff bool
}

// failoverOf returns what the hook reports about the failover of source. Only
// the raft leader runs the hook, and its mark is the clock the hook goes by.
func (r *PerconaServerMySQLReconciler) failoverOf(ctx context.Context, cr *apiv1.PerconaServerMySQL, source string) (orchestrator.Failover, bool) {
	log := logf.FromContext(ctx).WithName("failoverOf")

	leader, err := getOrcLeaderPod(ctx, r.Client, r.ClientCmd, cr)
	if err != nil {
		log.V(1).Info("Could not find the orchestrator raft leader", "error", err.Error())
		return orchestrator.Failover{}, false
	}

	failovers, err := orchestrator.Failovers(ctx, r.ClientCmd, leader)
	if err != nil {
		log.V(1).Info("Could not read the failover timing", "pod", leader.Name, "error", err.Error())
		return orchestrator.Failover{}, false
	}

	return failovers[source], true
}

func (r *PerconaServerMySQLReconciler) writeFailoverConditions(ctx context.Context, cr *apiv1.PerconaServerMySQL, obs failoverObservation) error {
	// older orc-handlers can't tell whether a failover is running
	if cr.CompareVersion("1.4.0") < 0 {
		return r.reconcileAsyncFailoverBlocked(ctx, cr, obs.primary)
	}

	now := time.Now()

	return r.updateFailoverConditions(ctx, cr, func(conds *[]metav1.Condition) {
		// left behind by crVersion < 1.4.0, drop once it's unsupported
		meta.RemoveStatusCondition(conds, apiv1.ConditionAsyncFailoverBlocked) //nolint:staticcheck

		setFailoverConditions(conds, cr.Generation, obs, now)
	})
}

// updateFailoverConditions writes the status only when update changes the
// conditions. update runs again on the status writeStatus reads, so a write
// keeps the conditions others changed meanwhile; it must not depend on the
// time it runs at.
func (r *PerconaServerMySQLReconciler) updateFailoverConditions(ctx context.Context, cr *apiv1.PerconaServerMySQL, update func(*[]metav1.Condition)) error {
	conds := slices.Clone(cr.Status.Conditions)
	update(&conds)
	if equality.Semantic.DeepEqual(conds, cr.Status.Conditions) {
		return nil
	}

	err := writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), func(status *apiv1.PerconaServerMySQLStatus) error {
		update(&status.Conditions)
		return nil
	})
	if err != nil {
		return err
	}

	// a later update in the same reconcile compares against these
	cr.Status.Conditions = conds
	return nil
}

// markSwitchover reports the primary read-only for a switchover the operator
// starts. The reconcile waits for the switchover, so the observer never runs
// while it does.
func (r *PerconaServerMySQLReconciler) markSwitchover(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if cr.CompareVersion("1.4.0") < 0 {
		return nil
	}

	now := time.Now()

	return r.updateFailoverConditions(ctx, cr, func(conds *[]metav1.Condition) {
		setSwitchoverCondition(conds, cr.Generation, now)
	})
}

func setSwitchoverCondition(conds *[]metav1.Condition, generation int64, now time.Time) {
	meta.SetStatusCondition(conds, metav1.Condition{
		Type:               apiv1.ConditionPrimaryWritable,
		Status:             metav1.ConditionFalse,
		Reason:             reasonSwitchover,
		Message:            "The primary is read-only while a replica catches up to take over from it",
		ObservedGeneration: generation,
		LastTransitionTime: metav1.NewTime(now),
	})
	meta.RemoveStatusCondition(conds, apiv1.ConditionFailoverInProgress)
}

func (r *PerconaServerMySQLReconciler) removeFailoverConditions(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if cr.CompareVersion("1.4.0") < 0 {
		return nil
	}

	return r.updateFailoverConditions(ctx, cr, func(conds *[]metav1.Condition) {
		meta.RemoveStatusCondition(conds, apiv1.ConditionAsyncFailoverBlocked) //nolint:staticcheck
		meta.RemoveStatusCondition(conds, apiv1.ConditionPrimaryWritable)
		meta.RemoveStatusCondition(conds, apiv1.ConditionFailoverInProgress)
	})
}

// reconcileAsyncFailoverBlocked sets the condition clusters before 1.4.0 get.
func (r *PerconaServerMySQLReconciler) reconcileAsyncFailoverBlocked(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	primary *orchestrator.Instance,
) error {
	if primary == nil || cr.MySQLSpec().Size <= 1 || primary.Alias == "" || isSwitchover(primary) {
		return nil
	}

	condition := metav1.Condition{
		Type:               apiv1.ConditionAsyncFailoverBlocked, //nolint:staticcheck
		Status:             metav1.ConditionFalse,
		Reason:             reasonPrimaryWritable,
		Message:            "The cluster has a writable primary",
		ObservedGeneration: cr.Generation,
	}

	if !hasWritablePrimary(primary) {
		condition.Status = metav1.ConditionTrue
		condition.Reason = reasonNoWritablePrimary
		condition.Message = "The cluster has no writable primary. A failover may have aborted because the" +
			" transactions stranded on the old primary could not be recovered; see the cluster's events." +
			" Annotating the cluster with " + naming.AnnotationForcePromote.String() + " promotes a replica anyway."
	}

	existing := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionAsyncFailoverBlocked) //nolint:staticcheck
	if existing != nil && existing.Status == condition.Status && existing.Message == condition.Message {
		return nil
	}

	return writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), func(status *apiv1.PerconaServerMySQLStatus) error {
		meta.SetStatusCondition(&status.Conditions, condition)
		return nil
	})
}

// setFailoverConditions keeps PrimaryWritable up to date and sets
// FailoverInProgress only while the hook is still within its timeout.
func setFailoverConditions(conds *[]metav1.Condition, generation int64, obs failoverObservation, now time.Time) {
	transition := metav1.NewTime(now)
	writable := metav1.Condition{
		Type:               apiv1.ConditionPrimaryWritable,
		ObservedGeneration: generation,
		LastTransitionTime: transition,
	}

	// an abort stays reported until a primary is writable again: a read that
	// fails says nothing about it, and the mark it was judged by may be gone
	pw := meta.FindStatusCondition(*conds, apiv1.ConditionPrimaryWritable)
	aborted := pw != nil && pw.Reason == reasonFailoverAborted

	primary := obs.primary
	switch {
	case primary == nil || primary.Alias == "":
		if aborted {
			writable.Status = metav1.ConditionFalse
			setFailoverAborted(conds, writable)
			return
		}
		writable.Status = metav1.ConditionUnknown
		writable.Reason = reasonOrchestratorUnavailable
		writable.Message = "Orchestrator could not tell the cluster's primary"
	case hasWritablePrimary(primary):
		writable.Status = metav1.ConditionTrue
		writable.Reason = reasonPrimaryWritable
		writable.Message = "The cluster has a writable primary"
	case isSwitchover(primary):
		setSwitchoverCondition(conds, generation, now)
		return
	}

	if writable.Reason != "" {
		meta.SetStatusCondition(conds, writable)
		meta.RemoveStatusCondition(conds, apiv1.ConditionFailoverInProgress)
		return
	}

	writable.Status = metav1.ConditionFalse

	if obs.autoRecoveryOff {
		writable.Reason = reasonAutoRecoveryDisabled
		writable.Message = "The cluster has no writable primary and spec.mysql.autoRecovery is off, so" +
			" orchestrator does not fail over. Annotating the cluster with " +
			naming.AnnotationForcePromote.String() + " promotes a replica."
		meta.SetStatusCondition(conds, writable)
		meta.RemoveStatusCondition(conds, apiv1.ConditionFailoverInProgress)
		return
	}

	if !obs.seenKnown {
		if aborted {
			setFailoverAborted(conds, writable)
			return
		}
		writable.Reason = reasonFailoverUnknown
		writable.Message = "The cluster has no writable primary and the operator could not tell whether a failover" +
			" is running, see the " + apiv1.ConditionFailoverInProgress + " condition"
		meta.SetStatusCondition(conds, writable)
		meta.SetStatusCondition(conds, metav1.Condition{
			Type:               apiv1.ConditionFailoverInProgress,
			Status:             metav1.ConditionUnknown,
			Reason:             reasonFailoverUnknown,
			ObservedGeneration: generation,
			LastTransitionTime: transition,
			Message:            "Could not read the failover timing from the orchestrator raft leader",
		})
		return
	}

	if obs.failover.FirstSeen.IsZero() {
		// orchestrator has yet to run the hook, or runs no hook that waits
		if aborted {
			setFailoverAborted(conds, writable)
			return
		}

		writable.Reason = reasonNoWritablePrimary
		writable.Message = "The cluster has no writable primary and no failover is waiting to recover the" +
			" old primary's transactions; see the cluster's events"
		meta.SetStatusCondition(conds, writable)
		meta.RemoveStatusCondition(conds, apiv1.ConditionFailoverInProgress)
		return
	}

	// judged by what the hook runs under, not the spec: a timeout changed
	// mid-failover only applies to the next one
	f := obs.failover
	deadline := f.FirstSeen.Add(f.Timeout)

	// the timeout ends in a promotion under Force, not an abort; under Abort an
	// attempt started before the deadline may still succeed for a while after it
	recovering := f.Policy == apiv1.FailoverPolicyForce ||
		now.Before(deadline.Add(orchestrator.FailoverOverrun))

	if !recovering {
		setFailoverAborted(conds, writable)
		return
	}

	writable.Reason = reasonRecovering
	writable.Message = "A failover is running, see the " + apiv1.ConditionFailoverInProgress + " condition"
	meta.SetStatusCondition(conds, writable)

	meta.SetStatusCondition(conds, metav1.Condition{
		Type:               apiv1.ConditionFailoverInProgress,
		Status:             metav1.ConditionTrue,
		Reason:             reasonRecovering,
		ObservedGeneration: generation,
		LastTransitionTime: transition,
		Message: fmt.Sprintf("Recovering the transactions stranded on %s before %s is promoted."+
			" The cluster has no writable primary until that is done or until %s, when the %s policy applies.",
			primary.Key.Hostname, promotedReplica(f), deadline.UTC().Format(time.RFC3339), f.Policy),
	})
}

// promotedReplica names the replica the hook picked, which it has not done
// before its first attempt resolves one.
func promotedReplica(f orchestrator.Failover) string {
	if f.Candidate == "" {
		return "a replica"
	}

	return f.Candidate
}

func setFailoverAborted(conds *[]metav1.Condition, writable metav1.Condition) {
	writable.Reason = reasonFailoverAborted
	writable.Message = "The cluster has no writable primary: the failover aborted because the transactions" +
		" stranded on the old primary could not be recovered within the timeout; see the cluster's events." +
		" Annotating the cluster with " + naming.AnnotationForcePromote.String() + " promotes a replica anyway."
	meta.SetStatusCondition(conds, writable)
	meta.RemoveStatusCondition(conds, apiv1.ConditionFailoverInProgress)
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

	replicas := make([]*orchestrator.Instance, 0, len(instances))
	for _, instance := range instances {
		if instance.MasterKey.Hostname != "" {
			replicas = append(replicas, instance)
		}
	}
	if len(replicas) == 0 {
		return "", errors.New("the cluster has no replica to promote")
	}

	candidate, err := orchestrator.MostUpToDate(replicas)
	if err != nil {
		return "", errors.Wrap(err, "rank replicas")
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
