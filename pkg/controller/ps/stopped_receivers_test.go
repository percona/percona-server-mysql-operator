package ps

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

func TestLostSource(t *testing.T) {
	tests := map[string]struct {
		lastIOError string
		want        bool
	}{
		"last attempt failed": {
			lastIOError: "Error connecting to source 'replication@cluster1-mysql-0.cluster1-mysql.ns:3306'. This was attempt 3/3, with a delay of 60 seconds between attempts. Message: Unknown MySQL server host 'cluster1-mysql-0.cluster1-mysql.ns' (-2)",
			want:        true,
		},
		"stopped mid-retry": {
			lastIOError: "Error reconnecting to source 'replication@cluster1-mysql-0.cluster1-mysql.ns:3306'. This was attempt 1/3, with a delay of 60 seconds between attempts. Message: Can't connect to MySQL server on 'cluster1-mysql-0.cluster1-mysql.ns:3306' (111)",
			want:        true,
		},
		"purged binary log": {
			lastIOError: "Got fatal error 1236 from source when reading data from binary log: 'Cannot replicate because the source purged required binary logs.'",
			want:        false,
		},
		"stopped on purpose": {
			lastIOError: "",
			want:        false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, lostSource(tt.lastIOError))
		})
	}
}

func TestStoppedReceivers(t *testing.T) {
	const (
		uuid     = "e87fc1a8-faf8-11f1-bd38-b2cec16ac337"
		primary  = "cluster1-mysql-0.cluster1-mysql.ns"
		gaveUp   = "Error connecting to source 'replication@" + primary + ":3306'. This was attempt 3/3, with a delay of 60 seconds between attempts. Message: Unknown MySQL server host '" + primary + "' (-2)"
		retrying = "Error connecting to source 'replication@" + primary + ":3306'. This was attempt 2/3, with a delay of 60 seconds between attempts. Message: Unknown MySQL server host '" + primary + "' (-2)"
	)

	readOnlyPrimary := func() *orchestrator.Instance {
		return &orchestrator.Instance{
			Key:              orchestrator.InstanceKey{Hostname: primary, Port: 3306},
			Alias:            "cluster1-mysql-0",
			ReadOnly:         true,
			IsLastCheckValid: true,
			ExecutedGtidSet:  uuid + ":1-187",
		}
	}

	stopped := func(alias string) *orchestrator.Instance {
		return &orchestrator.Instance{
			Key:                         orchestrator.InstanceKey{Hostname: alias + ".cluster1-mysql.ns", Port: 3306},
			Alias:                       alias,
			MasterKey:                   orchestrator.InstanceKey{Hostname: primary, Port: 3306},
			ReadOnly:                    true,
			IsLastCheckValid:            true,
			ReplicationSQLThreadRunning: true,
			LastIOError:                 gaveUp,
			ExecutedGtidSet:             uuid + ":1-150",
		}
	}

	tests := map[string]struct {
		primary func(*orchestrator.Instance)
		replica func(*orchestrator.Instance)
		want    []string
	}{
		"receiver gave up while the source was gone": {
			want: []string{"cluster1-mysql-1"},
		},
		"primary is unreachable": {
			primary: func(p *orchestrator.Instance) { p.IsLastCheckValid = false },
		},
		"replica is unreachable": {
			replica: func(r *orchestrator.Instance) { r.IsLastCheckValid = false },
		},
		"receiver is running": {
			replica: func(r *orchestrator.Instance) { r.ReplicationIOThreadState = orchestrator.ReplicationThreadRunning },
		},
		"receiver is still connecting": {
			replica: func(r *orchestrator.Instance) { r.ReplicationIOThreadState = orchestrator.ReplicationThreadOther },
		},
		"replica has no replication channel": {
			replica: func(r *orchestrator.Instance) { r.ReplicationIOThreadState = orchestrator.ReplicationThreadNone },
		},
		"applier is stopped too": {
			replica: func(r *orchestrator.Instance) { r.ReplicationSQLThreadRunning = false },
		},
		"hook stopped the receiver mid-retry and aborted": {
			replica: func(r *orchestrator.Instance) { r.LastIOError = retrying },
			want:    []string{"cluster1-mysql-1"},
		},
		"healthy receiver stopped by hand": {
			replica: func(r *orchestrator.Instance) { r.LastIOError = "" },
		},
		"replica follows another source": {
			replica: func(r *orchestrator.Instance) {
				r.MasterKey = orchestrator.InstanceKey{Hostname: "cluster1-mysql-2.cluster1-mysql.ns", Port: 3306}
			},
		},
		"replica has transactions the primary lacks": {
			replica: func(r *orchestrator.Instance) { r.ExecutedGtidSet = uuid + ":1-200" },
		},
		"unparsable replica gtid set": {
			replica: func(r *orchestrator.Instance) { r.ExecutedGtidSet = "garbage" },
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			p := readOnlyPrimary()
			if tt.primary != nil {
				tt.primary(p)
			}
			r := stopped("cluster1-mysql-1")
			if tt.replica != nil {
				tt.replica(r)
			}

			var got []string
			for _, instance := range stoppedReceivers(p, []*orchestrator.Instance{p, r}) {
				got = append(got, instance.Alias)
			}

			assert.Equal(t, tt.want, got)
		})
	}
}
