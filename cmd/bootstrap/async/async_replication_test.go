package async

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	mysqldb "github.com/percona/percona-server-mysql-operator/pkg/db"
)

const (
	donorUUID = "9b25b15c-b021-11f1-9f18-ae185d900229"
	selfUUID  = "b7b097e0-b021-11f1-b470-525fbee38b8f"
)

type fakeSubtractor struct {
	t       *testing.T
	results map[[2]string]string
	calls   [][2]string
}

func (f *fakeSubtractor) GTIDSubtract(_ context.Context, set, other string) (string, error) {
	f.calls = append(f.calls, [2]string{set, other})

	res, ok := f.results[[2]string{set, other}]
	if !ok {
		f.t.Fatalf("unexpected GTID_SUBTRACT(%q, %q)", set, other)
	}

	return res, nil
}

func TestCloneRequired(t *testing.T) {
	tests := map[string]struct {
		local           string
		primaryExecuted string
		primaryPurged   string
		results         map[[2]string]string
		want            bool
		wantAhead       string
	}{
		"a replica that is only behind replicates": {
			local:           donorUUID + ":1-100",
			primaryExecuted: donorUUID + ":1-200",
			primaryPurged:   donorUUID + ":1-18",
			results: map[[2]string]string{
				{donorUUID + ":1-100", donorUUID + ":1-200"}: "",
				{donorUUID + ":1-18", donorUUID + ":1-100"}:  "",
			},
			want: false,
		},
		"an empty data directory clones from a primary that has purged": {
			local:           "",
			primaryExecuted: donorUUID + ":1-200",
			primaryPurged:   donorUUID + ":1-18",
			results: map[[2]string]string{
				{"", donorUUID + ":1-200"}: "",
				{donorUUID + ":1-18", ""}:  donorUUID + ":1-18",
			},
			want: true,
		},
		"an empty data directory replicates from a primary that has not purged": {
			local:           "",
			primaryExecuted: donorUUID + ":1-200",
			primaryPurged:   "",
			results: map[[2]string]string{
				{"", donorUUID + ":1-200"}: "",
				{"", ""}:                   "",
			},
			want: false,
		},
		"a fresh cluster that has executed nothing replicates": {
			local:           "",
			primaryExecuted: "",
			primaryPurged:   "",
			results: map[[2]string]string{
				{"", ""}: "",
			},
			want: false,
		},
		"a primary that purged past us clones": {
			local:           donorUUID + ":1-100",
			primaryExecuted: donorUUID + ":1-200",
			primaryPurged:   donorUUID + ":1-150",
			results: map[[2]string]string{
				{donorUUID + ":1-100", donorUUID + ":1-200"}: "",
				{donorUUID + ":1-150", donorUUID + ":1-100"}: donorUUID + ":101-150",
			},
			want: true,
		},
		"a primary that purged everything clones": {
			local:           donorUUID + ":1-40",
			primaryExecuted: donorUUID + ":1-100",
			primaryPurged:   donorUUID + ":1-100",
			results: map[[2]string]string{
				{donorUUID + ":1-40", donorUUID + ":1-100"}: "",
				{donorUUID + ":1-100", donorUUID + ":1-40"}: donorUUID + ":41-100",
			},
			want: true,
		},
		"being ahead of the primary refuses the clone": {
			local:           selfUUID + ":1-123853",
			primaryExecuted: selfUUID + ":1-50146",
			primaryPurged:   selfUUID + ":1-18",
			results: map[[2]string]string{
				{selfUUID + ":1-123853", selfUUID + ":1-50146"}: selfUUID + ":50147-123853",
			},
			wantAhead: selfUUID + ":50147-123853",
		},
		"being ahead wins over the primary having purged past us": {
			local:           selfUUID + ":1-123853",
			primaryExecuted: selfUUID + ":1-50146",
			primaryPurged:   selfUUID + ":1-50146",
			results: map[[2]string]string{
				{selfUUID + ":1-123853", selfUUID + ":1-50146"}: selfUUID + ":50147-123853",
			},
			wantAhead: selfUUID + ":50147-123853",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: tt.results}

			got, err := cloneRequired(t.Context(), s, tt.local, tt.primaryExecuted, tt.primaryPurged)

			if tt.wantAhead != "" {
				require.ErrorIs(t, err, errAheadOfPrimary)
				assert.Contains(t, err.Error(), tt.wantAhead)
				assert.False(t, got, "a refused clone must not also report that a clone is required")
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCloneRequiredComparesLocalAgainstPrimary(t *testing.T) {
	s := &fakeSubtractor{
		t: t,
		results: map[[2]string]string{
			{selfUUID + ":1-100", selfUUID + ":1-200"}: "",
			{selfUUID + ":1-18", selfUUID + ":1-100"}:  "",
		},
	}

	_, err := cloneRequired(t.Context(), s, selfUUID+":1-100", selfUUID+":1-200", selfUUID+":1-18")
	require.NoError(t, err)

	require.NotEmpty(t, s.calls)
	assert.Equal(t, [2]string{selfUUID + ":1-100", selfUUID + ":1-200"}, s.calls[0])
}

func TestDonorCoversPurged(t *testing.T) {
	tests := map[string]struct {
		donorExecuted string
		primaryPurged string
		results       map[[2]string]string
		want          bool
	}{
		"a donor holding the primary's purged history can be cloned from": {
			donorExecuted: donorUUID + ":1-150",
			primaryPurged: donorUUID + ":1-100",
			results: map[[2]string]string{
				{donorUUID + ":1-100", donorUUID + ":1-150"}: "",
			},
			want: true,
		},
		"a lagging donor behind the primary's purged history can't": {
			donorExecuted: donorUUID + ":1-50",
			primaryPurged: donorUUID + ":1-100",
			results: map[[2]string]string{
				{donorUUID + ":1-100", donorUUID + ":1-50"}: donorUUID + ":51-100",
			},
			want: false,
		},
		"any donor will do when the primary has purged nothing": {
			donorExecuted: donorUUID + ":1-50",
			primaryPurged: "",
			results: map[[2]string]string{
				{"", donorUUID + ":1-50"}: "",
			},
			want: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: tt.results}

			got, err := donorCoversPurged(t.Context(), s, tt.donorExecuted, tt.primaryPurged)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

const (
	host0 = "cluster1-mysql-0.cluster1-mysql.ps-7382"
	host1 = "cluster1-mysql-1.cluster1-mysql.ps-7382"
	host2 = "cluster1-mysql-2.cluster1-mysql.ps-7382"
)

func TestElectPrimary(t *testing.T) {
	behind := donorUUID + ":1-8411," + selfUUID + ":1-46241"
	ahead := donorUUID + ":1-8411," + selfUUID + ":1-123853"

	tests := map[string]struct {
		gtids   map[string]string
		sources map[string]string
		results map[[2]string]string
		want    string
		wantErr error
	}{
		"the primary restarting before a failover stays the primary": {
			gtids:   map[string]string{host0: ahead, host1: ahead, host2: ahead},
			sources: map[string]string{host1: host0, host2: host0},
			results: map[[2]string]string{
				{ahead, ahead}: "",
			},
			want: host0,
		},
		"a ring already closed is settled by the most replicas": {
			gtids:   map[string]string{host0: ahead, host1: ahead, host2: ahead},
			sources: map[string]string{host0: host1, host1: host0, host2: host0},
			results: map[[2]string]string{
				{ahead, ahead}: "",
			},
			want: host0,
		},
		"replicas naming a peer that is behind do not elect it": {
			gtids:   map[string]string{host0: behind, host1: ahead, host2: ahead},
			sources: map[string]string{host2: host0},
			results: map[[2]string]string{
				{ahead, behind}: selfUUID + ":46242-123853",
				{behind, ahead}: "",
				{ahead, ahead}:  "",
			},
			want: host1,
		},
		"the peer holding every transaction is the primary": {
			gtids: map[string]string{host0: behind, host1: ahead},
			results: map[[2]string]string{
				{ahead, behind}: selfUUID + ":46242-123853",
				{behind, ahead}: "",
			},
			want: host1,
		},
		"peers holding the same transactions elect a pod other than ours": {
			gtids: map[string]string{host0: behind, host1: behind},
			results: map[[2]string]string{
				{behind, behind}: "",
			},
			want: host1,
		},
		"a fresh cluster elects a pod other than ours": {
			gtids: map[string]string{host0: "", host1: ""},
			results: map[[2]string]string{
				{"", ""}: "",
			},
			want: host1,
		},
		"a tie is settled among the complete peers only": {
			gtids: map[string]string{host0: ahead, host1: behind, host2: ahead},
			results: map[[2]string]string{
				{ahead, behind}: selfUUID + ":46242-123853",
				{behind, ahead}: "",
				{ahead, ahead}:  "",
			},
			want: host2,
		},
		"a single peer is the primary": {
			gtids:   map[string]string{host0: ahead},
			results: map[[2]string]string{},
			want:    host0,
		},
		"no peers leaves the choice open": {
			gtids:   map[string]string{},
			results: map[[2]string]string{},
			want:    "",
		},
		"diverged peers are an error": {
			gtids: map[string]string{host0: "aaaaaaaa-0000-0000-0000-000000000000:1-5", host1: "bbbbbbbb-0000-0000-0000-000000000000:1-3"},
			results: map[[2]string]string{
				{"bbbbbbbb-0000-0000-0000-000000000000:1-3", "aaaaaaaa-0000-0000-0000-000000000000:1-5"}: "bbbbbbbb-0000-0000-0000-000000000000:1-3",
				{"aaaaaaaa-0000-0000-0000-000000000000:1-5", "bbbbbbbb-0000-0000-0000-000000000000:1-3"}: "aaaaaaaa-0000-0000-0000-000000000000:1-5",
			},
			wantErr: errDivergedPeers,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: tt.results}

			got, err := electPrimary(t.Context(), s, host0, tt.gtids, tt.sources)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestChoosePrimary(t *testing.T) {
	executed := donorUUID + ":1-8411," + selfUUID + ":1-123853"
	peers := sets.New(host0, host1, host2)

	// host0 is the ex-primary restarting after orchestrator promoted host1,
	// before host2 was repointed: every peer holds the same transactions
	gtids := map[string]string{host0: executed, host1: executed, host2: executed}
	sources := map[string]string{host2: host0}

	tests := map[string]struct {
		active   string
		writable string
		results  map[[2]string]string
		want     string
	}{
		"a writable peer outranks a stale channel naming us": {
			writable: host1,
			want:     host1,
		},
		"without a writable peer the stale channel elects us": {
			results: map[[2]string]string{
				{executed, executed}: "",
			},
			want: host0,
		},
		"an actively replicating peer's source outranks a writable peer": {
			active:   host2,
			writable: host1,
			want:     host2,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: tt.results}

			got, err := choosePrimary(t.Context(), s, host0, peers, tt.active, tt.writable, gtids, sources)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestChoosePrimaryWhileASourceIsMissing(t *testing.T) {
	const (
		behind = selfUUID + ":1-100"
		ahead  = selfUUID + ":1-200"
	)

	// host2 was the primary. Under OrderedReady it is recreated last, so it
	// is not in DNS yet while host0 and host1 boot.
	peers := sets.New(host0, host1)
	gtids := map[string]string{host0: ahead, host1: behind}
	results := map[[2]string]string{
		{behind, ahead}:  "",
		{ahead, behind}:  selfUUID + ":101-200",
		{ahead, ahead}:   "",
		{behind, behind}: "",
	}

	tests := map[string]struct {
		sources map[string]string
		want    string
	}{
		"our channel names a pod that has not come back": {
			sources: map[string]string{host1: host2},
			want:    host1,
		},
		"a peer's channel names a pod that has not come back": {
			sources: map[string]string{host0: host2},
			want:    host1,
		},
		"a channel naming a reachable peer still elects": {
			sources: map[string]string{host1: host0},
			want:    host0,
		},
		"a channel naming a host outside the cluster still elects": {
			sources: map[string]string{host1: "db.example.com"},
			want:    host0,
		},
		"no channels elect the complete peer": {
			want: host0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: results}

			got, err := choosePrimary(t.Context(), s, host1, peers, "", "", gtids, tt.sources)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOrderDonors(t *testing.T) {
	const (
		behind = selfUUID + ":1-10"
		mid    = selfUUID + ":1-20"
		ahead  = selfUUID + ":1-30"
	)

	tests := map[string]struct {
		replicas []string
		fqdn     string
		gtids    map[string]string
		results  map[[2]string]string
		want     []string
	}{
		"the replica holding the most transactions comes first": {
			replicas: []string{host0, host1, host2},
			fqdn:     host0,
			gtids:    map[string]string{host0: behind, host1: mid, host2: ahead},
			results: map[[2]string]string{
				{behind, behind}: "",
				{behind, mid}:    "",
				{behind, ahead}:  "",
				{mid, behind}:    selfUUID + ":11-20",
				{ahead, mid}:     selfUUID + ":21-30",
				{mid, ahead}:     "",
			},
			want: []string{host2, host1, host0},
		},
		"a replica behind us is not a donor": {
			replicas: []string{host0, host1, host2},
			fqdn:     host0,
			gtids:    map[string]string{host0: mid, host1: behind, host2: ahead},
			results: map[[2]string]string{
				{mid, mid}:    "",
				{mid, behind}: selfUUID + ":11-20",
				{mid, ahead}:  "",
				{ahead, mid}:  selfUUID + ":21-30",
			},
			want: []string{host2, host0},
		},
		"replicas holding the same transactions keep their order": {
			replicas: []string{host0, host1},
			fqdn:     host0,
			gtids:    map[string]string{host0: mid, host1: mid},
			results: map[[2]string]string{
				{mid, mid}: "",
			},
			want: []string{host0, host1},
		},
		"no replicas": {
			replicas: []string{},
			fqdn:     host0,
			gtids:    map[string]string{host0: mid},
			results:  map[[2]string]string{},
			want:     []string{},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: tt.results}

			got, err := orderDonors(t.Context(), s, tt.replicas, tt.fqdn, tt.gtids)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

type fakePeer struct {
	*fakeSubtractor
	status    mysqldb.ReplicationStatus
	statusErr error
	source    string
	host      string
	gtid      string
	writable  bool
	closed    bool
}

func (p *fakePeer) ReplicationStatus(context.Context) (mysqldb.ReplicationStatus, string, error) {
	return p.status, p.source, p.statusErr
}

func (p *fakePeer) ReportHost(context.Context) (string, error) { return p.host, nil }

func (p *fakePeer) GetGTIDExecuted(context.Context) (string, error) { return p.gtid, nil }

func (p *fakePeer) IsWritable(context.Context) (bool, error) { return p.writable, nil }

func (p *fakePeer) Close() error {
	p.closed = true
	return nil
}

var (
	errConnectionRefused = errors.New("connection refused")
	errQuery             = errors.New("query failed")
)

func TestReadTopology(t *testing.T) {
	executed := donorUUID + ":1-8411"
	peers := sets.New(host0, host1, host2)

	subtractor := func(t *testing.T) *fakeSubtractor {
		return &fakeSubtractor{t: t, results: map[[2]string]string{{executed, executed}: ""}}
	}

	tests := map[string]struct {
		setup       func(t *testing.T) map[string]*fakePeer
		fqdn        string
		wantPrimary string
		wantDonors  []string
		wantErr     error
	}{
		"every peer reachable": {
			setup: func(t *testing.T) map[string]*fakePeer {
				s := subtractor(t)
				return map[string]*fakePeer{
					host0: {fakeSubtractor: s, status: mysqldb.ReplicationStatusNotInitiated, host: host0, gtid: executed, writable: true},
					host1: {fakeSubtractor: s, status: mysqldb.ReplicationStatusNotInitiated, host: host1, gtid: executed},
					host2: {fakeSubtractor: s, status: mysqldb.ReplicationStatusActive, source: host0, host: host2, gtid: executed},
				}
			},
			fqdn:        host1,
			wantPrimary: host0,
			wantDonors:  []string{host1, host2},
		},
		"a replica is unreachable and the primary is writable": {
			setup: func(t *testing.T) map[string]*fakePeer {
				s := subtractor(t)
				return map[string]*fakePeer{
					host0: {fakeSubtractor: s, status: mysqldb.ReplicationStatusNotInitiated, host: host0, gtid: executed, writable: true},
					host1: {fakeSubtractor: s, status: mysqldb.ReplicationStatusNotInitiated, host: host1, gtid: executed},
				}
			},
			fqdn:        host1,
			wantPrimary: host0,
			wantDonors:  []string{host1},
		},
		"the first peer is unreachable and a replica's active channel names the primary": {
			setup: func(t *testing.T) map[string]*fakePeer {
				s := subtractor(t)
				return map[string]*fakePeer{
					host1: {fakeSubtractor: s, status: mysqldb.ReplicationStatusNotInitiated, host: host1, gtid: executed},
					host2: {fakeSubtractor: s, status: mysqldb.ReplicationStatusActive, source: host1, host: host2, gtid: executed},
				}
			},
			fqdn:        host2,
			wantPrimary: host1,
			wantDonors:  []string{host2},
		},
		"the old primary is unreachable and the promoted pod kept its stopped channel": {
			setup: func(t *testing.T) map[string]*fakePeer {
				s := subtractor(t)
				return map[string]*fakePeer{
					host1: {fakeSubtractor: s, status: mysqldb.ReplicationStatusStopped, source: host0, host: host1, gtid: executed, writable: true},
					host2: {fakeSubtractor: s, status: mysqldb.ReplicationStatusStopped, source: host0, host: host2, gtid: executed},
				}
			},
			fqdn:        host2,
			wantPrimary: host1,
			wantDonors:  []string{host2},
		},
		"a peer is unreachable and the primary has to be elected": {
			setup: func(t *testing.T) map[string]*fakePeer {
				s := subtractor(t)
				return map[string]*fakePeer{
					host1: {fakeSubtractor: s, status: mysqldb.ReplicationStatusError, source: host0, host: host1, gtid: executed},
					host2: {fakeSubtractor: s, status: mysqldb.ReplicationStatusError, source: host0, host: host2, gtid: executed},
				}
			},
			fqdn:    host1,
			wantErr: errIncompleteTopology,
		},
		"no peer is reachable": {
			setup: func(t *testing.T) map[string]*fakePeer {
				return map[string]*fakePeer{}
			},
			fqdn:    host1,
			wantErr: errIncompleteTopology,
		},
		"a reachable peer fails to report its replication status": {
			setup: func(t *testing.T) map[string]*fakePeer {
				s := subtractor(t)
				return map[string]*fakePeer{
					host0: {fakeSubtractor: s, status: mysqldb.ReplicationStatusNotInitiated, host: host0, gtid: executed, writable: true},
					host1: {fakeSubtractor: s, statusErr: errQuery},
					host2: {fakeSubtractor: s, status: mysqldb.ReplicationStatusActive, source: host0, host: host2, gtid: executed},
				}
			},
			fqdn:    host1,
			wantErr: errQuery,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			reachable := tt.setup(t)
			var opened []*fakePeer
			connect := func(_ context.Context, host string) (topologyPeer, error) {
				p, ok := reachable[host]
				if !ok {
					return nil, errConnectionRefused
				}
				opened = append(opened, p)
				return p, nil
			}

			primary, donors, err := readTopology(t.Context(), tt.fqdn, peers, "", connect)

			for _, p := range opened {
				assert.True(t, p.closed, "connection to %s left open", p.host)
			}
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Empty(t, primary)
				assert.Nil(t, donors)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPrimary, primary)
			assert.Equal(t, tt.wantDonors, donors)
		})
	}
}

// TestReadTopologyFullRestart replays a full restart under OrderedReady where
// host2 was the primary and host0 is ahead of host1. The pods come back in
// ordinal order, so host2 is not in DNS until the last step. Each earlier pod
// has to stand alone: if host1 followed host0, Orchestrator would make host0
// writable without host2's transactions and host2 could never rejoin.
// Standing alone resets the channel, so a pod that boots again before host2
// is back only knows its source from the marker bootstrap left behind.
func TestReadTopologyFullRestart(t *testing.T) {
	const (
		gtid100 = selfUUID + ":1-100"
		gtid200 = selfUUID + ":1-200"
		gtid300 = selfUUID + ":1-300"
	)

	subtract := map[[2]string]string{
		{gtid100, gtid100}: "",
		{gtid100, gtid200}: "",
		{gtid100, gtid300}: "",
		{gtid200, gtid100}: selfUUID + ":101-200",
		{gtid200, gtid200}: "",
		{gtid200, gtid300}: "",
		{gtid300, gtid100}: selfUUID + ":101-300",
		{gtid300, gtid200}: selfUUID + ":201-300",
		{gtid300, gtid300}: "",
	}

	steps := []struct {
		name        string
		fqdn        string
		awaited     string
		peers       map[string]*fakePeer
		wantPrimary string
		wantDonors  []string
	}{
		{
			name: "host0 boots alone and stands alone",
			fqdn: host0,
			peers: map[string]*fakePeer{
				host0: {status: mysqldb.ReplicationStatusStopped, source: host2, host: host0, gtid: gtid200},
			},
			wantPrimary: host0,
			wantDonors:  []string{},
		},
		{
			name: "host1 does not follow host0 while its own source is missing",
			fqdn: host1,
			peers: map[string]*fakePeer{
				host0: {status: mysqldb.ReplicationStatusNotInitiated, host: host0, gtid: gtid200},
				host1: {status: mysqldb.ReplicationStatusStopped, source: host2, host: host1, gtid: gtid100},
			},
			wantPrimary: host1,
			wantDonors:  []string{host0},
		},
		{
			name:    "host1 boots again and still does not follow host0",
			fqdn:    host1,
			awaited: host2,
			peers: map[string]*fakePeer{
				host0: {status: mysqldb.ReplicationStatusNotInitiated, host: host0, gtid: gtid200},
				host1: {status: mysqldb.ReplicationStatusNotInitiated, host: host1, gtid: gtid100},
			},
			wantPrimary: host1,
			wantDonors:  []string{host0},
		},
		{
			name: "host2 comes back holding every transaction",
			fqdn: host2,
			peers: map[string]*fakePeer{
				host0: {status: mysqldb.ReplicationStatusNotInitiated, host: host0, gtid: gtid200},
				host1: {status: mysqldb.ReplicationStatusNotInitiated, host: host1, gtid: gtid100},
				host2: {status: mysqldb.ReplicationStatusNotInitiated, host: host2, gtid: gtid300},
			},
			wantPrimary: host2,
			wantDonors:  []string{},
		},
	}

	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: subtract}
			peers := sets.New[string]()
			for host, p := range step.peers {
				p.fakeSubtractor = s
				peers.Insert(host)
			}
			connect := func(_ context.Context, host string) (topologyPeer, error) {
				return step.peers[host], nil
			}

			primary, donors, err := readTopology(t.Context(), step.fqdn, peers, step.awaited, connect)

			require.NoError(t, err)
			assert.Equal(t, step.wantPrimary, primary)
			assert.Equal(t, step.wantDonors, donors)
		})
	}
}

func TestReadTopologyAwaitedSource(t *testing.T) {
	executed := donorUUID + ":1-8411"
	subtract := map[[2]string]string{{executed, executed}: ""}

	tests := map[string]struct {
		awaited     string
		source      string
		wantPrimary string
	}{
		// The reported case: host0 and host1 hold the same transactions, and
		// host1 boots a second time after standing alone.
		"a marker naming a pod that has not come back keeps us alone": {
			awaited:     host2,
			wantPrimary: host1,
		},
		"a marker naming a reachable peer does not stop the election": {
			awaited:     host0,
			wantPrimary: host0,
		},
		"our channel outranks the marker": {
			awaited:     host2,
			source:      host0,
			wantPrimary: host0,
		},
		"without a marker or channel the election runs": {
			wantPrimary: host0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: subtract}
			reachable := map[string]*fakePeer{
				host0: {fakeSubtractor: s, status: mysqldb.ReplicationStatusNotInitiated, host: host0, gtid: executed},
				host1: {fakeSubtractor: s, status: mysqldb.ReplicationStatusNotInitiated, host: host1, gtid: executed},
			}
			if tt.source != "" {
				reachable[host1].status = mysqldb.ReplicationStatusStopped
				reachable[host1].source = tt.source
			}
			connect := func(_ context.Context, host string) (topologyPeer, error) {
				return reachable[host], nil
			}

			primary, _, err := readTopology(t.Context(), host1, sets.New(host0, host1), tt.awaited, connect)

			require.NoError(t, err)
			assert.Equal(t, tt.wantPrimary, primary)
		})
	}
}

func TestSourceToRemember(t *testing.T) {
	tests := map[string]struct {
		source string
		want   string
	}{
		"another pod of the cluster":  {source: host2, want: host2},
		"no channel":                  {source: "", want: ""},
		"a channel naming ourselves":  {source: host1, want: ""},
		"a host outside the cluster":  {source: "db.example.com", want: ""},
		"a pod of a different domain": {source: "cluster1-mysql-2.cluster1-mysql.other-ns", want: ""},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, sourceToRemember(host1, tt.source))
		})
	}
}

func TestWaitForTopology(t *testing.T) {
	errLookup := errors.New("lookup failed")
	errQuery := errors.New("query failed")
	peers := sets.New("mysql-0", "mysql-1", "mysql-2")

	tests := map[string]struct {
		lookupErrs    []error
		topologyErrs  []error
		cancel        bool
		neverResolves bool
		wantPrimary   string
		wantReplicas  []string
		wantErr       error
		wantTopoCalls int
	}{
		"resolves on first attempt": {
			topologyErrs:  []error{nil},
			wantPrimary:   "mysql-0",
			wantReplicas:  []string{"mysql-1", "mysql-2"},
			wantTopoCalls: 1,
		},
		"retries while peers are unreachable": {
			topologyErrs:  []error{errIncompleteTopology, errIncompleteTopology, nil},
			wantPrimary:   "mysql-0",
			wantReplicas:  []string{"mysql-1", "mysql-2"},
			wantTopoCalls: 3,
		},
		"wrapped incomplete topology is retried": {
			topologyErrs:  []error{fmt.Errorf("mysql-2 unreachable: %w", errIncompleteTopology), nil},
			wantPrimary:   "mysql-0",
			wantReplicas:  []string{"mysql-1", "mysql-2"},
			wantTopoCalls: 2,
		},
		"other topology errors are not retried": {
			topologyErrs:  []error{errQuery},
			wantErr:       errQuery,
			wantTopoCalls: 1,
		},
		"diverged peers are not retried": {
			topologyErrs:  []error{errDivergedPeers},
			wantErr:       errDivergedPeers,
			wantTopoCalls: 1,
		},
		"lookup error stops the wait": {
			lookupErrs:    []error{nil, errLookup},
			topologyErrs:  []error{errIncompleteTopology},
			wantErr:       errLookup,
			wantTopoCalls: 1,
		},
		"context canceled while waiting": {
			topologyErrs:  []error{errIncompleteTopology},
			cancel:        true,
			wantErr:       context.Canceled,
			wantTopoCalls: 1,
		},
		"gives up when peers never come back": {
			neverResolves: true,
			wantErr:       context.DeadlineExceeded,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			lookupCalls := 0
			lookup := func() (sets.Set[string], error) {
				defer func() { lookupCalls++ }()
				if lookupCalls < len(tc.lookupErrs) && tc.lookupErrs[lookupCalls] != nil {
					return nil, tc.lookupErrs[lookupCalls]
				}
				return peers, nil
			}

			topoCalls := 0
			topology := func(_ context.Context, got sets.Set[string]) (string, []string, error) {
				assert.Equal(t, peers, got)
				if tc.neverResolves {
					topoCalls++
					return "", nil, errIncompleteTopology
				}
				require.Less(t, topoCalls, len(tc.topologyErrs), "unexpected topology call")
				err := tc.topologyErrs[topoCalls]
				topoCalls++
				if tc.cancel {
					cancel()
				}
				if err != nil {
					return "", nil, err
				}
				return "mysql-0", []string{"mysql-1", "mysql-2"}, nil
			}

			interval := time.Millisecond
			if tc.cancel {
				interval = time.Hour
			}

			timeout := time.Hour
			if tc.neverResolves {
				timeout = 20 * time.Millisecond
			}

			primary, replicas, err := waitForTopology(ctx, lookup, topology, interval, timeout)
			if tc.neverResolves {
				assert.Greater(t, topoCalls, 1)
			} else {
				assert.Equal(t, tc.wantTopoCalls, topoCalls)
			}
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantPrimary, primary)
			assert.Equal(t, tc.wantReplicas, replicas)
		})
	}
}
