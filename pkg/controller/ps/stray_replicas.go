package ps

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

// strayReplicas returns the replicas that replicate from another replica
// instead of the primary. The operator keeps the topology flat, but a graceful
// takeover moves every other replica below the target before it freezes the
// primary, and orchestrator undoes nothing when the takeover fails after that:
//
//	mysql-2 primary, mysql-0 and mysql-1 replicate from it
//	takeover to mysql-1: mysql-0 is moved below mysql-1
//	mysql-1 never catches up, the takeover fails, mysql-2 stays primary
//	mysql-0 replicates from mysql-1, whose SQL thread is stopped, and gets
//	no new data while it reports no lag
//
// A replica orchestrator cannot reach, or that someone downtimed, is left
// alone, the same as the takeover's own relocation leaves it. So is another
// instance without a source, which is a split topology for
// recoverAsyncSplitTopology to handle.
func strayReplicas(primary *orchestrator.Instance, instances []*orchestrator.Instance) []*orchestrator.Instance {
	var stray []*orchestrator.Instance
	for _, inst := range instances {
		switch {
		case inst.Key == primary.Key,
			inst.MasterKey == primary.Key,
			inst.MasterKey.Hostname == "",
			!inst.IsLastCheckValid,
			inst.IsDowntimed:
			continue
		}
		stray = append(stray, inst)
	}
	return stray
}

// repointStrayReplicas moves the stray replicas back below the primary. It acts
// only while instances still show primary as the writable primary outside a
// takeover: during a takeover the replicas below the target are where
// orchestrator put them on purpose.
func (r *PerconaServerMySQLReconciler) repointStrayReplicas(
	ctx context.Context,
	orcPod *corev1.Pod,
	primary *orchestrator.Instance,
	instances []*orchestrator.Instance,
) {
	log := logf.FromContext(ctx).WithName("repointStrayReplicas")

	if !stillPrimary(primary, instances) {
		return
	}

	for _, inst := range strayReplicas(primary, instances) {
		if err := orchestrator.RelocateBelow(ctx, r.ClientCmd, orcPod, inst.Key, primary.Key); err != nil {
			log.Info("Failed to move replica below the primary, will retry", "replica", inst.Alias, "source", inst.MasterKey.Hostname, "error", err.Error())
			continue
		}
		log.Info("Moved replica below the primary", "replica", inst.Alias, "from", inst.MasterKey.Hostname, "primary", primary.Alias)
	}
}

// repointStrayReplicasOf repairs what an earlier failed takeover left behind
// before the next one picks its target. A smart update returns the switchover
// error, so the reconcile stops before reconcileReplication, and the repair
// there would never run while the switchover keeps failing:
//
//	reconcile 1: takeover to mysql-1 fails, mysql-0 is left below mysql-1,
//	             mysql-2 is still read-only
//	reconcile 2: mysql-2 is writable again, mysql-0 goes back below it and is
//	             refused as a target this time, since instances predate the move
//	reconcile 3: mysql-0 replicates from mysql-2 and can take over
func (r *PerconaServerMySQLReconciler) repointStrayReplicasOf(
	ctx context.Context,
	orcPod *corev1.Pod,
	primary string,
	instances []*orchestrator.Instance,
) {
	for _, inst := range instances {
		if inst.Alias == primary {
			r.repointStrayReplicas(ctx, orcPod, inst, instances)
			return
		}
	}
}
