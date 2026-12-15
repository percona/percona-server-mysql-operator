package orchestrator

import (
	"cmp"
	"slices"
	"strings"

	"github.com/pkg/errors"

	"github.com/percona/percona-server-mysql-operator/pkg/mysql/gtid"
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

var ErrDivergedReplicas = errors.New("no replica holds every transaction of the others")

// MostUpToDate returns the replica with the least to catch up on.
func MostUpToDate(replicas []*Instance) (InstanceKey, error) {
	if len(replicas) == 0 {
		return InstanceKey{}, errors.New("no replicas to rank")
	}

	tier := slices.DeleteFunc(slices.Clone(replicas), func(i *Instance) bool { return len(i.Problems) > 0 })
	if len(tier) == 0 {
		tier = replicas
	}

	sets := make(map[*Instance]gtid.Set, len(tier))
	for _, replica := range tier {
		set, err := gtid.Parse(replica.ExecutedGtidSet)
		if err != nil {
			return InstanceKey{}, errors.Wrapf(err, "parse executed GTID set of %s", replica.Key.Hostname)
		}
		sets[replica] = set
	}

	clean := make(map[*Instance]gtid.Set, len(tier))
	errant := make(map[*Instance]bool, len(tier))
	for _, replica := range tier {
		own, err := errantTransactions(replica, sets, tier)
		if err != nil {
			return InstanceKey{}, err
		}
		clean[replica] = sets[replica].Subtract(own)
		errant[replica] = !own.IsEmpty()
	}

	complete := make([]*Instance, 0, len(tier))
	for _, candidate := range tier {
		holdsAll := true
		for _, peer := range tier {
			if peer != candidate && !clean[peer].IsSubsetOf(clean[candidate]) {
				holdsAll = false
				break
			}
		}
		if holdsAll {
			complete = append(complete, candidate)
		}
	}

	if len(complete) == 0 {
		hosts := make([]string, 0, len(tier))
		for _, replica := range tier {
			hosts = append(hosts, replica.Key.Hostname)
		}
		return InstanceKey{}, errors.Wrapf(ErrDivergedReplicas, "%v", hosts)
	}

	return slices.MinFunc(complete, func(a, b *Instance) int {
		return cmp.Or(
			cmp.Compare(rank(errant[a]), rank(errant[b])),
			comparePromotion(a, b),
		)
	}).Key, nil
}

const _maxGNO = "9223372036854775806"

func errantTransactions(replica *Instance, sets map[*Instance]gtid.Set, tier []*Instance) (gtid.Set, error) {
	if replica.ServerUUID == "" {
		return gtid.Set{}, nil
	}

	own, err := gtid.Parse(replica.ServerUUID + ":1-" + _maxGNO)
	if err != nil {
		return nil, errors.Wrapf(err, "parse server UUID of %s", replica.Key.Hostname)
	}

	others := make(gtid.Set)
	for _, peer := range tier {
		if peer != replica {
			others.AddSet(sets[peer])
		}
	}

	return sets[replica].Intersect(own).Subtract(others), nil
}

func rank(worse bool) int {
	if worse {
		return 1
	}
	return 0
}

func comparePromotion(a, b *Instance) int {
	return cmp.Or(
		b.ExecBinlogCoordinates.compare(a.ExecBinlogCoordinates),
		strings.Compare(a.Key.Hostname, b.Key.Hostname),
	)
}
