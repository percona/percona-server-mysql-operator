package ps

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

func TestPrimaryWriteableWithDeadReplicas(t *testing.T) {
	const (
		uuid    = "e87fc1a8-faf8-11f1-bd38-b2cec16ac337"
		primary = "cluster1-mysql-0.cluster1-mysql.ns"
		replica = "cluster1-mysql-1.cluster1-mysql.ns"
	)

	cr := func(size int32) *apiv1.PerconaServerMySQL {
		cr := &apiv1.PerconaServerMySQL{}
		cr.Name = "cluster1"
		cr.Namespace = "ns"
		cr.Spec.MySQL.Size = size
		return cr
	}

	readOnlyPrimary := func() *orchestrator.Instance {
		return &orchestrator.Instance{
			Key:              orchestrator.InstanceKey{Hostname: primary, Port: 3306},
			Alias:            "cluster1-mysql-0",
			ReadOnly:         true,
			IsLastCheckValid: true,
			ExecutedGtidSet:  uuid + ":1-187",
		}
	}

	deadReplica := func(alias, host string) *orchestrator.Instance {
		return &orchestrator.Instance{
			Key:             orchestrator.InstanceKey{Hostname: host, Port: 3306},
			Alias:           alias,
			MasterKey:       orchestrator.InstanceKey{Hostname: primary, Port: 3306},
			ReadOnly:        true,
			ExecutedGtidSet: uuid + ":1-93",
		}
	}

	tests := map[string]struct {
		size      int32
		primary   func(*orchestrator.Instance)
		instances func(p *orchestrator.Instance) []*orchestrator.Instance
		recs      []orchestrator.Recovery
		err       string
	}{
		"single replica down": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica)}
			},
		},
		"every replica down": {
			size: 3,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{
					p,
					deadReplica("cluster1-mysql-1", replica),
					deadReplica("cluster1-mysql-2", "cluster1-mysql-2.cluster1-mysql.ns"),
				}
			},
		},
		"primary is writable": {
			size:    2,
			primary: func(p *orchestrator.Instance) { p.ReadOnly = false },
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica)}
			},
			err: "primary cluster1-mysql-0 is writable",
		},
		"primary is unreachable": {
			size:    2,
			primary: func(p *orchestrator.Instance) { p.IsLastCheckValid = false },
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica)}
			},
			err: "primary cluster1-mysql-0 is unreachable",
		},
		"primary replicates from another source": {
			size: 2,
			primary: func(p *orchestrator.Instance) {
				p.MasterKey = orchestrator.InstanceKey{Hostname: replica, Port: 3306}
			},
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica)}
			},
			err: "primary cluster1-mysql-0 replicates from " + replica,
		},
		"primary downtimed for a switchover": {
			size: 2,
			primary: func(p *orchestrator.Instance) {
				p.IsDowntimed = true
				p.DowntimeReason = orchestrator.DowntimeReasonSwitchover
			},
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica)}
			},
			err: "primary cluster1-mysql-0 is downtimed for a takeover: graceful-switchover",
		},
		"primary downtimed for a force promote": {
			size: 2,
			primary: func(p *orchestrator.Instance) {
				p.IsDowntimed = true
				p.DowntimeReason = orchestrator.DowntimeReasonForcePromote
			},
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica)}
			},
			err: "primary cluster1-mysql-0 is downtimed for a takeover: force-promote",
		},
		"primary downtimed for something else": {
			size: 2,
			primary: func(p *orchestrator.Instance) {
				p.IsDowntimed = true
				p.DowntimeReason = "backup"
			},
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica)}
			},
		},
		"active recovery": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica)}
			},
			recs: []orchestrator.Recovery{{UID: "rec-1", IsActive: true}},
			err:  "recovery rec-1 is active",
		},
		"inactive recovery is ignored": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica)}
			},
			recs: []orchestrator.Recovery{{UID: "rec-1"}},
		},
		"another instance is writable": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				r := deadReplica("cluster1-mysql-1", replica)
				r.ReadOnly = false
				return []*orchestrator.Instance{p, r}
			},
			err: "cluster1-mysql-1 is writable",
		},
		"replica unknown to orchestrator": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{p}
			},
			err: "orchestrator does not know cluster1-mysql-1",
		},
		"replica is reachable": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				r := deadReplica("cluster1-mysql-1", replica)
				r.IsLastCheckValid = true
				return []*orchestrator.Instance{p, r}
			},
			err: "cluster1-mysql-1 is reachable, leaving it to orchestrator",
		},
		"replica followed another source": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				r := deadReplica("cluster1-mysql-1", replica)
				r.MasterKey = orchestrator.InstanceKey{Hostname: "cluster1-mysql-2.cluster1-mysql.ns", Port: 3306}
				return []*orchestrator.Instance{p, r}
			},
			err: "cluster1-mysql-1 replicated from cluster1-mysql-2.cluster1-mysql.ns, not the primary",
		},
		"replica has transactions the primary lacks": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				r := deadReplica("cluster1-mysql-1", replica)
				r.ExecutedGtidSet = uuid + ":1-200"
				return []*orchestrator.Instance{p, r}
			},
			err: "cluster1-mysql-1 has transactions the primary lacks: " + uuid + ":188-200",
		},
		"reachable replica has transactions the primary lacks": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				r := deadReplica("cluster1-mysql-1", replica)
				r.IsLastCheckValid = true
				r.ExecutedGtidSet = uuid + ":1-200"
				return []*orchestrator.Instance{p, r}
			},
			err: "cluster1-mysql-1 has transactions the primary lacks: " + uuid + ":188-200",
		},
		"downscaled replica is still reachable": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				r := deadReplica("cluster1-mysql-2", "cluster1-mysql-2.cluster1-mysql.ns")
				r.IsLastCheckValid = true
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica), r}
			},
			err: "cluster1-mysql-2 is reachable, leaving it to orchestrator",
		},
		"downscaled replica has transactions the primary lacks": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				r := deadReplica("cluster1-mysql-2", "cluster1-mysql-2.cluster1-mysql.ns")
				r.ExecutedGtidSet = uuid + ":1-200"
				return []*orchestrator.Instance{p, deadReplica("cluster1-mysql-1", replica), r}
			},
			err: "cluster1-mysql-2 has transactions the primary lacks: " + uuid + ":188-200",
		},
		"downscaled replica is down": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				return []*orchestrator.Instance{
					p,
					deadReplica("cluster1-mysql-1", replica),
					deadReplica("cluster1-mysql-2", "cluster1-mysql-2.cluster1-mysql.ns"),
				}
			},
		},
		"unparsable replica gtid set": {
			size: 2,
			instances: func(p *orchestrator.Instance) []*orchestrator.Instance {
				r := deadReplica("cluster1-mysql-1", replica)
				r.ExecutedGtidSet = "garbage"
				return []*orchestrator.Instance{p, r}
			},
			err: `parse cluster1-mysql-1 gtid set: parse entry: malformed GTID set entry "garbage"`,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			p := readOnlyPrimary()
			if tt.primary != nil {
				tt.primary(p)
			}

			err := primaryWriteableWithDeadReplicas(cr(tt.size), p, tt.instances(p), tt.recs)

			if tt.err == "" {
				require.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.err)
		})
	}
}
