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

	for _, rec := range recs {
		if rec.IsActive {
			return errors.Errorf("recovery %s is active", rec.UID)
		}
	}

	byAlias := make(map[string]*orchestrator.Instance, len(instances))
	for _, instance := range instances {
		if instance.Alias == primary.Alias {
			continue
		}
		if !instance.ReadOnly {
			return errors.Errorf("%s is writable", instance.Alias)
		}
		byAlias[instance.Alias] = instance
	}

	primaryGTIDs, err := gtid.Parse(primary.ExecutedGtidSet)
	if err != nil {
		return errors.Wrap(err, "parse primary gtid set")
	}

	for i := range int(cr.MySQLSpec().Size) {
		name := mysql.PodName(cr, i)
		if name == primary.Alias {
			continue
		}

		replica, ok := byAlias[name]
		if !ok {
			return errors.Errorf("orchestrator does not know %s", name)
		}
		if replica.IsLastCheckValid {
			return errors.Errorf("%s is reachable, leaving it to orchestrator", name)
		}
		if replica.MasterKey.Hostname != primary.Key.Hostname {
			return errors.Errorf("%s replicated from %s, not the primary", name, replica.MasterKey.Hostname)
		}

		replicaGTIDs, err := gtid.Parse(replica.ExecutedGtidSet)
		if err != nil {
			return errors.Wrapf(err, "parse %s gtid set", name)
		}
		if !replicaGTIDs.IsSubsetOf(primaryGTIDs) {
			return errors.Errorf("%s has transactions the primary lacks: %s", name, replicaGTIDs.Subtract(primaryGTIDs))
		}
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) reconcileReadOnlyPrimary(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	orcPod *corev1.Pod,
	primary *orchestrator.Instance,
	instances []*orchestrator.Instance,
) error {
	log := logf.FromContext(ctx).WithName("readOnlyPrimary")

	recs, err := orchestrator.UnacknowledgedRecoveries(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		return errors.Wrap(err, "get unacknowledged recoveries")
	}

	if err := primaryWriteableWithDeadReplicas(cr, primary, instances, recs); err != nil {
		log.Info("Primary stays read-only", "primary", primary.Alias, "reason", err.Error())
		return nil
	}

	log.Info("Making primary writable: every replica is down and none has transactions it lacks", "primary", primary.Alias)
	if err := orchestrator.SetWriteable(ctx, r.ClientCmd, orcPod, primary.Key.Hostname, int(primary.Key.Port)); err != nil {
		return errors.Wrapf(err, "set %s writeable", primary.Alias)
	}

	return nil
}
