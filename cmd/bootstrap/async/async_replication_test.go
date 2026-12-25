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

// host0 is the primary coming back with an empty datadir while its replicas,
// which lag behind what it had, still replicate from it.
func TestChoosePrimaryRefusesToFollowOwnReplica(t *testing.T) {
	ahead := donorUUID + ":1-289"
	behind := donorUUID + ":1-140"
	peers := sets.New(host0, host1, host2)
	gtids := map[string]string{host0: "", host1: ahead, host2: behind}
	results := map[[2]string]string{
		{ahead, ""}:     ahead,
		{behind, ""}:    behind,
		{"", ahead}:     "",
		{behind, ahead}: "",
		{"", behind}:    "",
		{ahead, behind}: donorUUID + ":141-289",
	}

	tests := map[string]struct {
		active  string
		sources map[string]string
		wantErr error
	}{
		"the elected peer still replicates from us": {
			sources: map[string]string{host1: host0, host2: host0},
			wantErr: errSourceOfPrimary,
		},
		"the elected peer was promoted and no longer does": {
			sources: map[string]string{host2: host0},
		},
		// a replica still retrying reattaches to us without an error
		"a peer reattached to us while another holds what we lack": {
			active:  host0,
			sources: map[string]string{host1: host0, host2: host0},
			wantErr: errSourceOfPrimary,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: results}

			got, err := choosePrimary(t.Context(), s, host0, peers, tt.active, "", gtids, tt.sources, nil, nil)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.EqualError(t, err, "cluster1-mysql-1.cluster1-mysql.ps-7382 replicates from this pod and holds "+
					donorUUID+":1-289 it lacks: "+tt.wantErr.Error())
				return
			}

			require.NoError(t, err)
			assert.Equal(t, host1, got)
		})
	}
}

// host0 restarted with its data intact and its replicas have not reconnected
// yet, so nothing but their retrying channels names it.
func TestChoosePrimaryWithRetryingReplicas(t *testing.T) {
	const (
		uuid2    = "33a05791-fade-11f1-bd7e-a8a159366a35"
		executed = donorUUID + ":1-100"
		behind   = donorUUID + ":1-90"
		errant   = selfUUID + ":1"
		ahead    = executed + "," + errant
	)
	peers := sets.New(host0, host1, host2)
	uuids := map[string]string{host0: donorUUID, host1: selfUUID, host2: uuid2}
	replicas := map[string]string{host1: host0, host2: host0}
	refused := func(lost string) string {
		return host1 + " replicates from this pod and holds " + lost + " it lacks: " + errSourceOfPrimary.Error()
	}

	tests := map[string]struct {
		gtids    map[string]string
		sources  map[string]string
		retrying sets.Set[string]
		results  map[[2]string]string
		want     string
		wantErr  string
	}{
		"a replica's own errant transaction does not win it the election": {
			gtids:    map[string]string{host0: executed, host1: ahead, host2: executed},
			sources:  replicas,
			retrying: sets.New(host1, host2),
			results: map[[2]string]string{
				{ahead, executed}:    errant,
				{executed, executed}: "",
			},
			want: host0,
		},
		"an errant replica that lags does not make the peers diverge": {
			gtids:    map[string]string{host0: executed, host1: behind + "," + errant, host2: executed},
			sources:  replicas,
			retrying: sets.New(host1, host2),
			results: map[[2]string]string{
				{behind + "," + errant, executed}: errant,
				{executed, executed}:              "",
			},
			want: host0,
		},
		// it may have been promoted, and these are its writes
		"a peer that stopped its channel is followed or refused": {
			gtids:    map[string]string{host0: executed, host1: ahead, host2: executed},
			sources:  replicas,
			retrying: sets.New(host2),
			results: map[[2]string]string{
				{ahead, executed}:    errant,
				{executed, ahead}:    "",
				{executed, executed}: "",
			},
			wantErr: refused(errant),
		},
		"another replica holds the same transactions": {
			gtids:    map[string]string{host0: executed, host1: ahead, host2: ahead},
			sources:  replicas,
			retrying: sets.New(host1, host2),
			results: map[[2]string]string{
				{ahead, executed}: errant,
				{executed, ahead}: "",
				{ahead, ahead}:    "",
			},
			wantErr: refused(errant),
		},
		"a re-provisioned datadir lacks its former transactions": {
			gtids:    map[string]string{host0: uuid2 + ":1-2", host1: ahead},
			sources:  map[string]string{host1: host0},
			retrying: sets.New(host1),
			results: map[[2]string]string{
				{ahead, uuid2 + ":1-2"}: ahead,
				{uuid2 + ":1-2", ahead}: uuid2 + ":1-2",
			},
			wantErr: "none of [" + host0 + " " + host1 + "] holds every transaction: " + errDivergedPeers.Error(),
		},
		"an empty datadir": {
			gtids:    map[string]string{host0: "", host1: errant},
			sources:  map[string]string{host1: host0},
			retrying: sets.New(host1),
			results: map[[2]string]string{
				{errant, ""}: errant,
				{"", errant}: "",
			},
			wantErr: refused(errant),
		},
		"a replica that restarted does not take over a ring": {
			gtids:    map[string]string{host0: executed, host1: ahead},
			sources:  map[string]string{host0: host1, host1: host0},
			retrying: sets.New(host1),
			results: map[[2]string]string{
				{ahead, executed}: errant,
				{executed, ahead}: "",
			},
			wantErr: refused(errant),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: tt.results}

			got, err := choosePrimary(t.Context(), s, host0, peers, "", "", tt.gtids, tt.sources, uuids, tt.retrying)

			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCheckLostSource(t *testing.T) {
	const (
		primarySet = donorUUID + ":1-100"
		errant     = selfUUID + ":1"
	)
	sources := map[string]string{host1: host0}
	uuids := map[string]string{host0: donorUUID, host1: selfUUID}

	tests := map[string]struct {
		primary string
		local   string
		peer    string
		lost    string
		wantErr string
	}{
		"a replica's own errant transaction is not lost data": {
			primary: host0,
			local:   primarySet,
			peer:    primarySet + "," + errant,
			lost:    errant,
		},
		"transactions of another server are": {
			primary: host0,
			local:   donorUUID + ":1-2",
			peer:    primarySet + "," + errant,
			lost:    donorUUID + ":3-100," + errant,
			wantErr: donorUUID + ":3-100",
		},
		"an empty datadir lost a former primary's transactions": {
			primary: host0,
			peer:    errant,
			lost:    errant,
			wantErr: errant,
		},
		"following a peer that replicates from us closes a ring": {
			primary: host1,
			local:   primarySet,
			peer:    primarySet + "," + errant,
			lost:    errant,
			wantErr: errant,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: map[[2]string]string{{tt.peer, tt.local}: tt.lost}}
			gtids := map[string]string{host0: tt.local, host1: tt.peer}

			err := checkLostSource(t.Context(), s, host0, tt.primary, gtids, sources, uuids)

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errSourceOfPrimary)
			assert.EqualError(t, err, host1+" replicates from this pod and holds "+tt.wantErr+" it lacks: "+errSourceOfPrimary.Error())
		})
	}
}

// a pod whose old primary is not back yet stands alone, but not over a replica
// of its own that holds what it lost
func TestChoosePrimaryMissingSource(t *testing.T) {
	const missing = "cluster1-mysql-3.cluster1-mysql.ps-7382"
	executed := donorUUID + ":1-289"
	peers := sets.New(host0, host1, host2)
	sources := map[string]string{host1: host0, host2: missing}
	results := map[[2]string]string{
		{executed, executed}: "",
		{executed, ""}:       executed,
	}

	t.Run("stands alone", func(t *testing.T) {
		s := &fakeSubtractor{t: t, results: results}
		gtids := map[string]string{host0: executed, host1: executed, host2: executed}

		got, err := choosePrimary(t.Context(), s, host0, peers, "", "", gtids, sources, nil, nil)

		require.NoError(t, err)
		assert.Equal(t, host0, got)
	})

	t.Run("refuses with its data lost", func(t *testing.T) {
		s := &fakeSubtractor{t: t, results: results}
		gtids := map[string]string{host0: "", host1: executed, host2: executed}

		_, err := choosePrimary(t.Context(), s, host0, peers, "", "", gtids, sources, nil, nil)

		assert.EqualError(t, err, host1+" replicates from this pod and holds "+executed+" it lacks: "+errSourceOfPrimary.Error())
	})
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
		"a peer actively replicating from us keeps us the primary": {
			active: host0,
			results: map[[2]string]string{
				{executed, executed}: "",
			},
			want: host0,
		},
		"an actively replicating peer's source outranks a writable peer": {
			active:   host2,
			writable: host1,
			results: map[[2]string]string{
				{executed, executed}: "",
			},
			want: host2,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeSubtractor{t: t, results: tt.results}

			got, err := choosePrimary(t.Context(), s, host0, peers, tt.active, tt.writable, gtids, sources, nil, nil)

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
	uuid      string
	retrying  bool
	writable  bool
	closed    bool
}

func (p *fakePeer) ReplicationStatus(context.Context) (mysqldb.ReplicationStatus, string, error) {
	return p.status, p.source, p.statusErr
}

func (p *fakePeer) ReportHost(context.Context) (string, error) { return p.host, nil }

func (p *fakePeer) GetGTIDExecuted(context.Context) (string, error) { return p.gtid, nil }

func (p *fakePeer) ServerUUID(context.Context) (string, error) { return p.uuid, nil }

func (p *fakePeer) IsRetryingSource(context.Context) (bool, error) { return p.retrying, nil }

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
		"a replica's errant transaction does not stop the restarted primary": {
			setup: func(t *testing.T) map[string]*fakePeer {
				errant := selfUUID + ":1"
				ahead := executed + "," + errant
				s := &fakeSubtractor{t: t, results: map[[2]string]string{
					{executed, executed}: "",
					{ahead, executed}:    errant,
					{executed, ahead}:    "",
				}}
				return map[string]*fakePeer{
					host0: {fakeSubtractor: s, status: mysqldb.ReplicationStatusNotInitiated, host: host0, gtid: executed, uuid: donorUUID},
					host1: {fakeSubtractor: s, status: mysqldb.ReplicationStatusActive, source: host0, host: host1, gtid: ahead, uuid: selfUUID},
				}
			},
			fqdn:        host0,
			wantPrimary: host0,
			wantDonors:  []string{host1},
		},
		"a replica's errant transaction does not elect it before it reconnects": {
			setup: func(t *testing.T) map[string]*fakePeer {
				errant := selfUUID + ":1"
				ahead := executed + "," + errant
				s := &fakeSubtractor{t: t, results: map[[2]string]string{
					{executed, executed}: "",
					{ahead, executed}:    errant,
					{executed, ahead}:    "",
				}}
				return map[string]*fakePeer{
					host0: {fakeSubtractor: s, status: mysqldb.ReplicationStatusNotInitiated, host: host0, gtid: executed, uuid: donorUUID},
					host1: {fakeSubtractor: s, status: mysqldb.ReplicationStatusStopped, retrying: true, source: host0, host: host1, gtid: ahead, uuid: selfUUID},
					host2: {fakeSubtractor: s, status: mysqldb.ReplicationStatusStopped, retrying: true, source: host0, host: host2, gtid: executed, uuid: "33a05791-fade-11f1-bd7e-a8a159366a35"},
				}
			},
			fqdn:        host0,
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

			primary, donors, err := readTopology(t.Context(), tt.fqdn, peers, connect)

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
