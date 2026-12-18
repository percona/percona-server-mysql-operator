package main

import (
	"context"
	"fmt"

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
	c, orcPod, err := connectOrchestrator(ctx)
	if err != nil {
		return err
	}

	instances, err := orchestrator.Cluster(ctx, c.cliCmd, orcPod, fmt.Sprintf("%s:%d", source, mysql.DefaultPort))
	if err != nil {
		return errors.Wrap(err, "get cluster instances")
	}

	if err := sourceHoldsReplicas(instances, source); err != nil {
		if notifyErr := notify(ctx, newGate(), source, corev1.EventTypeWarning, naming.EventFailoverBlocked,
			"Refusing to make %s writable: %s. Its data was likely lost, so it must not become the primary.",
			source, err); notifyErr != nil {
			log.Error(notifyErr, "failed to record the refused writable event", "source", source)
		}

		return errors.Wrapf(err, "refuse to make %s writable", source)
	}

	return nil
}

func sourceHoldsReplicas(instances []*orchestrator.Instance, source string) error {
	var sourceSet gtid.Set

	for _, instance := range instances {
		if instance.Key.Hostname != source {
			continue
		}

		set, err := gtid.Parse(instance.ExecutedGtidSet)
		if err != nil {
			return errors.Wrapf(err, "parse the GTID set of %s", source)
		}
		sourceSet = set
	}
	if sourceSet == nil {
		return errors.Errorf("orchestrator does not know %s", source)
	}

	for _, replica := range orchestrator.ReplicasOf(instances, source) {
		set, err := gtid.Parse(replica.ExecutedGtidSet)
		if err != nil {
			return errors.Wrapf(err, "parse the GTID set of %s", replica.Key.Hostname)
		}

		if missing := set.Subtract(sourceSet); !missing.IsEmpty() {
			return errors.Errorf("%s holds %s that %s lacks", replica.Key.Hostname, missing, source)
		}
	}

	return nil
}
