package ps

import (
	"context"
	"regexp"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql/gtid"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

var connectAttemptRe = regexp.MustCompile(`This was attempt \d+/\d+,`)

// lostSource tells whether a receiver's last error is a failed connection to
// its source, not a replication error. a receiver that connected since has no
// error left, so stopping a healthy one by hand doesn't look like this
func lostSource(lastIOError string) bool {
	return connectAttemptRe.MatchString(lastIOError)
}

// stoppedReceivers picks the replicas whose receiver stopped while it could
// not reach the primary: it used up its retries, or the pre-failover hook
// stopped it mid-retry and then aborted. orchestrator makes a read-only
// primary writable only once a replica replicates, so they have to be started
// again. a replica holding transactions the primary lacks is left alone: its
// source was replaced, not restarted. so is every replica of a primary that has
// a source itself: starting one could close a replication ring. a read-only
// primary must have the transactions of every instance, not only of the one
// that is started: a single replicating replica makes it writable
func stoppedReceivers(primary *orchestrator.Instance, instances []*orchestrator.Instance) []*orchestrator.Instance {
	if !primary.IsLastCheckValid || primary.MasterKey.Hostname != "" || inTakeover(primary) {
		return nil
	}

	primaryGTIDs, err := gtid.Parse(primary.ExecutedGtidSet)
	if err != nil {
		return nil
	}

	if primary.ReadOnly && primaryHasEveryTransaction(primary, instances) != nil {
		return nil
	}

	var stopped []*orchestrator.Instance
	for _, instance := range instances {
		if !instance.IsLastCheckValid ||
			instance.MasterKey.Hostname != primary.Key.Hostname ||
			instance.ReplicationIOThreadState != orchestrator.ReplicationThreadStopped ||
			!instance.ReplicationSQLThreadRunning ||
			!lostSource(instance.LastIOError) {
			continue
		}

		replicaGTIDs, err := gtid.Parse(instance.ExecutedGtidSet)
		if err != nil || !replicaGTIDs.IsSubsetOf(primaryGTIDs) {
			continue
		}

		stopped = append(stopped, instance)
	}

	return stopped
}

func (r *PerconaServerMySQLReconciler) reconcileStoppedReceivers(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	orcPod *corev1.Pod,
	primary *orchestrator.Instance,
	instances []*orchestrator.Instance,
) error {
	log := logf.FromContext(ctx).WithName("stoppedReceivers")

	stopped := stoppedReceivers(primary, instances)
	if len(stopped) == 0 {
		return nil
	}

	recs, err := orchestrator.UnacknowledgedRecoveries(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		return errors.Wrap(err, "get unacknowledged recoveries")
	}
	for _, rec := range recs {
		if rec.IsActive {
			log.Info("Leaving stopped receivers alone while a recovery is active", "recovery", rec.UID)
			return nil
		}
	}

	for _, replica := range stopped {
		log.Info("Restarting replication: the receiver stopped while the primary was gone",
			"replica", replica.Alias, "primary", primary.Alias, "lastIOError", replica.LastIOError)
		if err := orchestrator.StartReplication(ctx, r.ClientCmd, orcPod, replica.Key.Hostname, replica.Key.Port); err != nil {
			// orchestrator reports a receiver still connecting after a second as an error
			log.Info("Replication is not running yet", "replica", replica.Alias, "error", err.Error())
		}
	}

	return nil
}
