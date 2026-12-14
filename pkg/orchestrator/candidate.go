package orchestrator

import (
	"cmp"
	"slices"
	"strings"
)

// ReplicasOf returns the instances replicating from host.
func ReplicasOf(instances []*Instance, host string) []*Instance {
	replicas := make([]*Instance, 0, len(instances))

	for _, instance := range instances {
		if instance.MasterKey.Hostname == host {
			replicas = append(replicas, instance)
		}
	}

	return replicas
}

// MostUpToDate returns the replica with the least to catch up on.
func MostUpToDate(replicas []*Instance) InstanceKey {
	return slices.MinFunc(replicas, comparePromotion).Key
}

func comparePromotion(a, b *Instance) int {
	rank := func(hasProblems bool) int {
		if hasProblems {
			return 1
		}
		return 0
	}

	return cmp.Or(
		cmp.Compare(rank(len(a.Problems) > 0), rank(len(b.Problems) > 0)),
		cmp.Compare(b.gtidCount(), a.gtidCount()),
		b.ExecBinlogCoordinates.compare(a.ExecBinlogCoordinates),
		strings.Compare(a.Key.Hostname, b.Key.Hostname),
	)
}
