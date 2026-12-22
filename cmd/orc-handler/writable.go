package main

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"

	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql/gtid"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

const nonWriteableMaster = "NoWriteableMasterStructureWarning"

// checkWritable lets orchestrator make the read-only source writable only if
// it holds every transaction of its replicas. A primary that came back with an
// empty datadir is read-only too, and replicas still retrying reattach to it
// without an error.
func checkWritable(ctx context.Context, source string) error {
	g := newGate()

	pending, err := g.pendingFailover(source)
	if err != nil {
		return err
	}
	if pending != "" {
		if notifyErr := notify(ctx, g, source, corev1.EventTypeWarning, naming.EventFailoverBlocked,
			"Refusing to make %s writable while the failover of %s is pending: it may lack the transactions stranded there.",
			source, pending); notifyErr != nil {
			log.Error(notifyErr, "failed to record the refused writable event", "source", source)
		}

		return errors.Errorf("refuse to make %s writable: the failover of %s is pending", source, pending)
	}

	c, orcPod, err := connectOrchestrator(ctx)
	if err != nil {
		return err
	}

	instances, err := orchestrator.Cluster(ctx, c.cliCmd, orcPod, fmt.Sprintf("%s:%d", source, mysql.DefaultPort))
	if err != nil {
		return errors.Wrap(err, "get cluster instances")
	}

	err = sourceHoldsReplicas(instances, source)
	if errors.Is(err, errUnreadGTIDSet) {
		// says nothing about the data, the next recovery reads it again
		return errors.Wrapf(err, "refuse to make %s writable", source)
	}
	if err != nil {
		if notifyErr := notify(ctx, g, source, corev1.EventTypeWarning, naming.EventFailoverBlocked,
			"Refusing to make %s writable: %s. Its data was likely lost, so it must not become the primary.",
			source, err); notifyErr != nil {
			log.Error(notifyErr, "failed to record the refused writable event", "source", source)
		}

		return errors.Wrapf(err, "refuse to make %s writable", source)
	}

	return nil
}

var errUnreadGTIDSet = errors.New("orchestrator could not read the GTID set")

// readGTIDSet returns the instance's executed GTID set. Orchestrator stores an
// instance whose GTID query failed with an empty set, which only the equally
// empty server_uuid tells from a server without transactions.
func readGTIDSet(instance *orchestrator.Instance) (gtid.Set, error) {
	if instance.ServerUUID == "" {
		return nil, fmt.Errorf("%w of %s", errUnreadGTIDSet, instance.Key.Hostname)
	}

	set, err := gtid.Parse(instance.ExecutedGtidSet)

	return set, errors.Wrapf(err, "parse the GTID set of %s", instance.Key.Hostname)
}

func sourceHoldsReplicas(instances []*orchestrator.Instance, source string) error {
	var sourceSet gtid.Set

	for _, instance := range instances {
		if instance.Key.Hostname != source {
			continue
		}

		set, err := readGTIDSet(instance)
		if err != nil {
			return err
		}
		sourceSet = set
	}
	if sourceSet == nil {
		return errors.Errorf("orchestrator does not know %s", source)
	}

	for _, replica := range orchestrator.ReplicasOf(instances, source) {
		set, err := readGTIDSet(replica)
		if err != nil {
			return err
		}

		missing := set.Subtract(sourceSet)
		// an empty source may have lost what the replica wrote as a former primary
		if !sourceSet.IsEmpty() {
			missing = missing.WithoutUUID(replica.ServerUUID)
		}
		if !missing.IsEmpty() {
			return errors.Errorf("%s holds %s that %s lacks", replica.Key.Hostname, missing, source)
		}
	}

	return nil
}

// pendingFailover returns another source whose failover the hook is still
// timing, empty if there is none. While one is pending, only the hook may
// promote: a replica that restarted meanwhile can come up as a primary of its
// own, holding everything the live pods hold but not what was stranded.
func (g *gate) pendingFailover(source string) (string, error) {
	timed, err := g.failovers()
	if err != nil {
		return "", err
	}

	for _, other := range slices.Sorted(maps.Keys(timed)) {
		if other != source {
			return other, nil
		}
	}

	return "", nil
}
