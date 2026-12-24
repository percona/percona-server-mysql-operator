package ps

import (
	"context"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql/gtid"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

// primaryWriteableWithDeadReplicas tells whether the operator may make a
// read-only primary writable. orchestrator does it only once a replica
// replicates again, so a primary that came back while every replica is down
// would stay read-only until one returns. it is safe only if every other pod
// was last seen following this primary and holds nothing the primary lacks.
// the replicas' gtid sets are the last orchestrator polled: a replica can only
// have gone further with transactions from this primary
func primaryWriteableWithDeadReplicas(
	cr *apiv1.PerconaServerMySQL,
	primary *orchestrator.Instance,
	instances []*orchestrator.Instance,
	recs []orchestrator.Recovery,
) error {
	if !primary.ReadOnly {
		return errors.Errorf("primary %s is writable", primary.Alias)
	}
	if !primary.IsLastCheckValid {
		return errors.Errorf("primary %s is unreachable", primary.Alias)
	}
	if primary.MasterKey.Hostname != "" {
		return errors.Errorf("primary %s replicates from %s", primary.Alias, primary.MasterKey.Hostname)
	}
	if inTakeover(primary) {
		return errors.Errorf("primary %s is downtimed for a takeover: %s", primary.Alias, primary.DowntimeReason)
	}

	for _, rec := range recs {
		if rec.IsActive {
			return errors.Errorf("recovery %s is active", rec.UID)
		}
	}

	known := map[string]struct{}{primary.Alias: {}}
	for _, instance := range instances {
		if instance.Alias != primary.Alias && !instance.ReadOnly {
			return errors.Errorf("%s is writable", instance.Alias)
		}
		known[instance.Alias] = struct{}{}
	}

	if err := primaryHasEveryTransaction(primary, instances); err != nil {
		return err
	}

	// not only the pods within the size: a downscale may not have removed the
	// others yet
	for _, replica := range instances {
		if replica.Alias == primary.Alias {
			continue
		}
		if replica.IsLastCheckValid {
			return errors.Errorf("%s is reachable, leaving it to orchestrator", replica.Alias)
		}
		if replica.MasterKey.Hostname != primary.Key.Hostname {
			return errors.Errorf("%s replicated from %s, not the primary", replica.Alias, replica.MasterKey.Hostname)
		}
	}

	for i := range int(cr.MySQLSpec().Size) {
		name := mysql.PodName(cr, i)
		if _, ok := known[name]; !ok {
			return errors.Errorf("orchestrator does not know %s", name)
		}
	}

	return nil
}

// primaryHasEveryTransaction returns an error naming the first instance that
// was last seen with transactions the primary lacks.
func primaryHasEveryTransaction(primary *orchestrator.Instance, instances []*orchestrator.Instance) error {
	primaryGTIDs, err := gtid.Parse(primary.ExecutedGtidSet)
	if err != nil {
		return errors.Wrap(err, "parse primary gtid set")
	}

	for _, instance := range instances {
		if instance.Alias == primary.Alias {
			continue
		}

		gtids, err := gtid.Parse(instance.ExecutedGtidSet)
		if err != nil {
			return errors.Wrapf(err, "parse %s gtid set", instance.Alias)
		}
		if !gtids.IsSubsetOf(primaryGTIDs) {
			return errors.Errorf("%s has transactions the primary lacks: %s", instance.Alias, gtids.Subtract(primaryGTIDs))
		}
	}

	return nil
}

// readOnlyReason tells why the operator leaves a read-only primary as it is.
// it is empty when the operator makes it writable, or when it can't tell
func (r *PerconaServerMySQLReconciler) readOnlyReason(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	orcPod *corev1.Pod,
	cluster string,
	primary *orchestrator.Instance,
) string {
	log := logf.FromContext(ctx).WithName("readOnlyReason")

	instances, err := orchestrator.Cluster(ctx, r.ClientCmd, orcPod, cluster)
	if err != nil {
		log.V(1).Info("Could not get the cluster's instances", "error", err.Error())
		return ""
	}

	current := findInstance(primary.Key, instances)
	if current == nil {
		log.V(1).Info("The primary is no longer in the cluster", "primary", primary.Alias)
		return ""
	}

	recs, err := orchestrator.UnacknowledgedRecoveries(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		log.V(1).Info("Could not get the unacknowledged recoveries", "error", err.Error())
		return ""
	}

	if err := primaryWriteableWithDeadReplicas(cr, current, instances, recs); err != nil {
		return err.Error()
	}

	return ""
}

func (r *PerconaServerMySQLReconciler) reconcileReadOnlyPrimary(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	orcPod *corev1.Pod,
	primary *orchestrator.Instance,
	instances []*orchestrator.Instance,
	mysqlPods []corev1.Pod,
) error {
	log := logf.FromContext(ctx).WithName("readOnlyPrimary")

	recs, err := orchestrator.UnacknowledgedRecoveries(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		return errors.Wrap(err, "get unacknowledged recoveries")
	}

	if err := primaryWriteableWithDeadReplicas(cr, primary, instances, recs); err != nil {
		log.Error(err, "Primary stays read-only", "primary", primary.Alias)
		return nil
	}

	log.Info("Making primary writable: every replica is down and none has transactions it lacks", "primary", primary.Alias)
	return r.makePrimaryWriteable(ctx, orcPod, primary, mysqlPods)
}

// makePrimaryWriteable also labels the primary's pod: orchestrator's hooks do it
// only after its own recoveries, and ensurePrimaryLabel in reconcileReplication
// skips a primary that was read-only when it was read
func (r *PerconaServerMySQLReconciler) makePrimaryWriteable(
	ctx context.Context,
	orcPod *corev1.Pod,
	primary *orchestrator.Instance,
	mysqlPods []corev1.Pod,
) error {
	if err := r.ensurePrimaryLabel(ctx, mysqlPods, primary.Alias); err != nil {
		return errors.Wrapf(err, "label %s as primary", primary.Alias)
	}

	if err := orchestrator.SetWriteable(ctx, r.ClientCmd, orcPod, primary.Key.Hostname, int(primary.Key.Port)); err != nil {
		return errors.Wrapf(err, "set %s writeable", primary.Alias)
	}

	return nil
}

// readOnlyPrimaryReachable tells whether orchestrator reaches a read-only
// primary although no pod could be discovered. the primary's bootstrap waits
// for its unreachable peers until some peer, itself included, is writable
func (r *PerconaServerMySQLReconciler) readOnlyPrimaryReachable(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	orcPod *corev1.Pod,
) bool {
	if cr.MySQLSpec().Size == 1 {
		return false
	}

	log := logf.FromContext(ctx).WithName("readOnlyPrimaryReachable")

	cluster, err := orchestrator.ResolveCluster(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		log.V(1).Info("Failed to resolve cluster", "error", err.Error())
		return false
	}

	primary, err := orchestrator.ClusterPrimary(ctx, r.ClientCmd, orcPod, cluster)
	if err != nil {
		log.V(1).Info("Failed to get cluster primary", "error", err.Error())
		return false
	}

	return primary.Alias != "" && primary.IsLastCheckValid && primary.ReadOnly
}
