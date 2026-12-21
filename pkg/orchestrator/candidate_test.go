package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func instance(host string, master string, logFile string, logPos int64, problems ...string) *Instance {
	return &Instance{
		Key:                   InstanceKey{Hostname: host, Port: 3306},
		MasterKey:             InstanceKey{Hostname: master, Port: 3306},
		Problems:              problems,
		ExecBinlogCoordinates: BinlogCoordinates{LogFile: logFile, LogPos: logPos},
	}
}

func withGTIDs(i *Instance, gtids string) *Instance {
	i.ExecutedGtidSet = gtids
	return i
}

func withUUID(i *Instance, uuid string) *Instance {
	i.ServerUUID = uuid
	return i
}

func TestReplicasOf(t *testing.T) {
	tests := map[string]struct {
		instances []*Instance
		host      string
		want      []string
	}{
		"replicas of the primary": {
			instances: []*Instance{
				instance("mysql-0", "", "binlog.000004", 100),
				instance("mysql-1", "mysql-0", "binlog.000004", 90),
				instance("mysql-2", "mysql-0", "binlog.000004", 80),
			},
			host: "mysql-0",
			want: []string{"mysql-1", "mysql-2"},
		},
		"the primary has no source": {
			instances: []*Instance{
				instance("mysql-0", "", "binlog.000004", 100),
			},
			host: "mysql-0",
			want: []string{},
		},
		"instances of another source are left alone": {
			instances: []*Instance{
				instance("mysql-1", "mysql-0", "binlog.000004", 90),
				instance("mysql-2", "mysql-1", "binlog.000004", 80),
			},
			host: "mysql-1",
			want: []string{"mysql-2"},
		},
		"unknown source": {
			instances: []*Instance{
				instance("mysql-1", "mysql-0", "binlog.000004", 90),
			},
			host: "mysql-9",
			want: []string{},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			hosts := make([]string, 0)
			for _, replica := range ReplicasOf(tt.instances, tt.host) {
				hosts = append(hosts, replica.Key.Hostname)
			}

			assert.Equal(t, tt.want, hosts)
		})
	}
}

func TestMostUpToDate(t *testing.T) {
	const (
		u = "3e11fa47-71ca-11e1-9e33-c80aa9429562"
		v = "4e11fa47-71ca-11e1-9e33-c80aa9429562"
		w = "5e11fa47-71ca-11e1-9e33-c80aa9429562"
	)

	tests := map[string]struct {
		replicas   []*Instance
		want       string
		wantErr    error
		wantErrMsg string
	}{
		"the furthest into the binary log": {
			replicas: []*Instance{
				instance("mysql-1", "mysql-0", "binlog.000004", 100),
				instance("mysql-2", "mysql-0", "binlog.000004", 900),
			},
			want: "mysql-2",
		},
		"a later binary log beats a larger offset": {
			replicas: []*Instance{
				instance("mysql-1", "mysql-0", "binlog.000004", 900),
				instance("mysql-2", "mysql-0", "binlog.000005", 100),
			},
			want: "mysql-2",
		},
		"the tenth binary log is later than the ninth": {
			replicas: []*Instance{
				instance("mysql-1", "mysql-0", "binlog.000009", 100),
				instance("mysql-2", "mysql-0", "binlog.000010", 100),
			},
			want: "mysql-2",
		},
		"a replica with problems comes last even when it applied more": {
			replicas: []*Instance{
				instance("mysql-1", "mysql-0", "binlog.000005", 900, "not_replicating"),
				instance("mysql-2", "mysql-0", "binlog.000004", 100),
			},
			want: "mysql-2",
		},
		"equal positions are broken by hostname": {
			replicas: []*Instance{
				instance("mysql-2", "mysql-0", "binlog.000004", 100),
				instance("mysql-1", "mysql-0", "binlog.000004", 100),
			},
			want: "mysql-1",
		},
		"positions orchestrator did not report are broken by hostname": {
			replicas: []*Instance{
				instance("mysql-2", "mysql-0", "", 0),
				instance("mysql-1", "mysql-0", "", 0),
			},
			want: "mysql-1",
		},
		"a superset of GTIDs beats a later exec position": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-114"),
				withGTIDs(instance("mysql-2", "mysql-0", "", 0), u+":1-160"),
			},
			want: "mysql-2",
		},
		"a gap loses to the contiguous set of the same size": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-5:7-9"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1-9"),
			},
			want: "mysql-2",
		},
		"a replica missing one transaction loses": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-10,\n"+v+":1-50"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1-10,\n"+v+":1-50"),
				withGTIDs(instance("mysql-3", "mysql-0", "binlog.000004", 500), u+":1-9,\n"+v+":1-50"),
			},
			want: "mysql-1",
		},
		"a replica with errant transactions loses to a complete clean one": {
			replicas: []*Instance{
				withUUID(withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-10,\n"+v+":1-3"), v),
				withUUID(withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1-10"), w),
			},
			want: "mysql-2",
		},
		"a replica with errant transactions wins when only it holds everything": {
			replicas: []*Instance{
				withUUID(withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 100), u+":1-10,\n"+v+":1"), v),
				withUUID(withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 900), u+":1-9"), w),
			},
			want: "mysql-1",
		},
		"transactions a former primary shipped to its peers are not errant": {
			replicas: []*Instance{
				withUUID(withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-10,\n"+v+":1-5"), v),
				withUUID(withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1-10,\n"+v+":1-5"), w),
			},
			want: "mysql-1",
		},
		"without a server UUID extra transactions count as ahead": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 100), u+":1-10,\n"+v+":1"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 900), u+":1-10"),
			},
			want: "mysql-1",
		},
		"an unparsable server UUID is an error": {
			replicas: []*Instance{
				withUUID(withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-10"), "garbage"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1-10"),
			},
			wantErrMsg: "parse server UUID of mysql-1",
		},
		"equal GTIDs fall back to the exec position": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 100), u+":1-10"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 900), u+":1-10"),
			},
			want: "mysql-2",
		},
		"a replica with problems still wins when it holds more GTIDs": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 100, "not_replicating"), u+":1-160"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1-114"),
			},
			want: "mysql-1",
		},
		"problems break a tie between equal GTID sets": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900, "not_replicating"), u+":1-160"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1-160"),
			},
			want: "mysql-2",
		},
		"errant transactions weigh more than problems": {
			replicas: []*Instance{
				withUUID(withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-160,\n"+v+":1-3"), v),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100, "not_replicating"), u+":1-160"),
			},
			want: "mysql-2",
		},
		"a replica with problems holding the only copy of some GTIDs is not skipped": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-114"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100, "not_replicating"), u+":1-100:115-120"),
			},
			wantErr: ErrDivergedReplicas,
		},
		"replicas that all have problems are ranked by GTIDs": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900, "not_replicating"), u+":1-114"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100, "not_replicating"), u+":1-160"),
			},
			want: "mysql-2",
		},
		"a single replica": {
			replicas: []*Instance{
				instance("mysql-1", "mysql-0", "binlog.000004", 100, "not_replicating"),
			},
			want: "mysql-1",
		},
		"diverged sets are refused": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-10,\n"+v+":1"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1-12"),
			},
			wantErr: ErrDivergedReplicas,
		},
		"a gap and a shorter contiguous set diverge": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-5:7-9"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1-8"),
			},
			wantErr: ErrDivergedReplicas,
		},
		"a gap and a longer tail diverge": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), u+":1-5:7-12"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1-8"),
			},
			wantErr: ErrDivergedReplicas,
		},
		"an unparsable GTID set is an error": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900), "garbage"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1"),
			},
			wantErrMsg: "parse executed GTID set of mysql-1",
		},
		"an unparsable set on a replica with problems is an error": {
			replicas: []*Instance{
				withGTIDs(instance("mysql-1", "mysql-0", "binlog.000004", 900, "not_replicating"), "garbage"),
				withGTIDs(instance("mysql-2", "mysql-0", "binlog.000004", 100), u+":1"),
			},
			wantErrMsg: "parse executed GTID set of mysql-1",
		},
		"no replicas": {
			wantErrMsg: "no replicas to rank",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := MostUpToDate(tt.replicas)
			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
				return
			case tt.wantErrMsg != "":
				require.ErrorContains(t, err, tt.wantErrMsg)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Hostname)
		})
	}
}

func TestMostUpToDateLeavesInputOrder(t *testing.T) {
	replicas := []*Instance{
		instance("mysql-1", "mysql-0", "binlog.000004", 100, "not_replicating"),
		instance("mysql-2", "mysql-0", "binlog.000004", 900),
	}

	got, err := MostUpToDate(replicas)
	require.NoError(t, err)
	assert.Equal(t, "mysql-2", got.Hostname)
	assert.Equal(t, "mysql-1", replicas[0].Key.Hostname)
	assert.Equal(t, "mysql-2", replicas[1].Key.Hostname)
}

func TestBinlogCoordinatesCompare(t *testing.T) {
	tests := map[string]struct {
		a, b BinlogCoordinates
		want int
	}{
		"equal":                                  {a: BinlogCoordinates{"binlog.000004", 100}, b: BinlogCoordinates{"binlog.000004", 100}, want: 0},
		"later position":                         {a: BinlogCoordinates{"binlog.000004", 900}, b: BinlogCoordinates{"binlog.000004", 100}, want: 1},
		"earlier file":                           {a: BinlogCoordinates{"binlog.000004", 900}, b: BinlogCoordinates{"binlog.000005", 100}, want: -1},
		"rollover past padding":                  {a: BinlogCoordinates{"binlog.1000000", 4}, b: BinlogCoordinates{"binlog.999999", 900}, want: 1},
		"empty is behind":                        {a: BinlogCoordinates{}, b: BinlogCoordinates{"binlog.000001", 4}, want: -1},
		"different bases fall back to names":     {a: BinlogCoordinates{"a.000009", 4}, b: BinlogCoordinates{"b.000001", 4}, want: -1},
		"no numeric suffix falls back to names":  {a: BinlogCoordinates{"binlog", 900}, b: BinlogCoordinates{"binlog", 100}, want: 1},
		"non numeric suffix falls back to names": {a: BinlogCoordinates{"binlog.old", 4}, b: BinlogCoordinates{"binlog.000001", 4}, want: 1},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.a.compare(tt.b))
		})
	}
}
