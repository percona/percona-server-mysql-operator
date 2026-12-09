package gr

import (
	"context"
	"testing"

	"github.com/pkg/errors"
)

// fakeNoCluster mocks mysqlsh, the restore marker and full cluster crash
// handling, and records which side effects handleNoCluster triggered.
type fakeNoCluster struct {
	host string

	grConfiguredResult bool
	grConfiguredErr    error
	createErr          error
	createOptsErr      error
	restored           bool
	restoredErr        error
	removeMarkerErr    error
	markCrashErr       error

	createCalls       int
	grConfiguredCalls int
	restoredCalls     int
	removeMarkerCalls int
	markCrashCalls    int
}

func (f *fakeNoCluster) hostname() string { return f.host }

func (f *fakeNoCluster) createCluster(context.Context, *createClusterOpts) error {
	f.createCalls++
	return f.createErr
}

func (f *fakeNoCluster) grConfigured(context.Context) (bool, error) {
	f.grConfiguredCalls++
	return f.grConfiguredResult, f.grConfiguredErr
}

func (f *fakeNoCluster) deps(peerCount int, manual, metadataPresent bool) noClusterDeps {
	return noClusterDeps{
		local:           f,
		peerCount:       peerCount,
		manualMode:      manual,
		metadataPresent: metadataPresent,
		createOpts: func() (*createClusterOpts, error) {
			if f.createOptsErr != nil {
				return nil, f.createOptsErr
			}
			return &createClusterOpts{}, nil
		},
		restoredWithoutMetadata: func() (bool, error) {
			f.restoredCalls++
			return f.restored, f.restoredErr
		},
		removeRestoredMarker: func() error {
			f.removeMarkerCalls++
			return f.removeMarkerErr
		},
		markFullClusterCrash: func(context.Context) error {
			f.markCrashCalls++
			return f.markCrashErr
		},
	}
}

const (
	mysql0 = "cluster1-mysql-0.cluster1-mysql.ns"
	mysql1 = "cluster1-mysql-1.cluster1-mysql.ns"
)

func TestHandleNoCluster(t *testing.T) {
	t.Parallel()

	type want struct {
		outcome      noClusterOutcome
		err          bool
		errIs        error
		create       int
		markCrash    int
		removeMarker int
		restored     int
		grConfigured int
	}

	tests := map[string]struct {
		fake            fakeNoCluster
		peers           int
		manual          bool
		metadataPresent bool
		want            want
	}{
		// --- single peer: fresh cluster, or mysql-0 starting alone ---

		"single peer: creates the cluster and clears the restore marker": {
			fake:  fakeNoCluster{host: mysql0},
			peers: 1,
			want:  want{outcome: outcomeCreated, create: 1, removeMarker: 1},
		},
		"single peer: existing cluster needs reboot, marks full cluster crash": {
			fake:  fakeNoCluster{host: mysql0, createErr: errRebootClusterFromCompleteOutage},
			peers: 1,
			want:  want{outcome: outcomeRestart, create: 1, markCrash: 1},
		},
		"single peer: other create error fails bootstrap": {
			fake:  fakeNoCluster{host: mysql0, createErr: errors.New("boom")},
			peers: 1,
			want:  want{err: true, create: 1},
		},
		"single peer: createCluster options error fails bootstrap": {
			fake:  fakeNoCluster{host: mysql0, createOptsErr: errors.New("bad my.cnf")},
			peers: 1,
			want:  want{err: true},
		},
		"single peer: marker removal failure does not fail bootstrap": {
			fake:  fakeNoCluster{host: mysql0, removeMarkerErr: errors.New("EACCES")},
			peers: 1,
			want:  want{outcome: outcomeCreated, create: 1, removeMarker: 1},
		},
		"single peer, manual: GR configured, marks full cluster crash": {
			fake:   fakeNoCluster{host: mysql0, grConfiguredResult: true},
			peers:  1,
			manual: true,
			want:   want{outcome: outcomeRestart, grConfigured: 1, markCrash: 1},
		},
		"single peer, manual: GR not configured, skips creation": {
			fake:   fakeNoCluster{host: mysql0},
			peers:  1,
			manual: true,
			want:   want{outcome: outcomeSkip, grConfigured: 1},
		},
		"single peer, manual: GR check error, skips creation": {
			fake:   fakeNoCluster{host: mysql0, grConfiguredErr: errors.New("query failed")},
			peers:  1,
			manual: true,
			want:   want{outcome: outcomeSkip, grConfigured: 1},
		},
		"single peer, manual: marking full cluster crash fails": {
			fake:   fakeNoCluster{host: mysql0, grConfiguredResult: true, markCrashErr: errors.New("disk full")},
			peers:  1,
			manual: true,
			want:   want{err: true, grConfigured: 1, markCrash: 1},
		},

		// --- multiple peers: full cluster crash unless a restore job dropped the metadata ---

		"peers, metadata present: full cluster crash, marker not consulted": {
			fake:            fakeNoCluster{host: mysql0, restored: true},
			peers:           3,
			metadataPresent: true,
			want:            want{outcome: outcomeRestart, markCrash: 1},
		},
		"peers, no metadata, no marker on mysql-0 (re-initialized datadir): full cluster crash, never create": {
			fake:  fakeNoCluster{host: mysql0},
			peers: 3,
			want:  want{outcome: outcomeRestart, restored: 1, markCrash: 1},
		},
		"peers, no metadata, no marker on mysql-1: full cluster crash": {
			fake:  fakeNoCluster{host: mysql1},
			peers: 3,
			want:  want{outcome: outcomeRestart, restored: 1, markCrash: 1},
		},
		"peers, restore marker on mysql-0: creates the cluster and clears the marker": {
			fake:  fakeNoCluster{host: mysql0, restored: true},
			peers: 3,
			want:  want{outcome: outcomeCreated, restored: 1, create: 1, removeMarker: 1},
		},
		"peers, restore marker on mysql-1: waits for mysql-0, no crash marker": {
			fake:  fakeNoCluster{host: mysql1, restored: true},
			peers: 3,
			want:  want{outcome: outcomeRestart, restored: 1},
		},
		"peers, restore marker on unparseable host: waits, never creates": {
			fake:  fakeNoCluster{host: "not-a-pod", restored: true},
			peers: 3,
			want:  want{outcome: outcomeRestart, restored: 1},
		},
		"peers, restore marker, manual: skips creation": {
			fake:   fakeNoCluster{host: mysql0, restored: true},
			peers:  3,
			manual: true,
			want:   want{outcome: outcomeSkip, restored: 1},
		},
		"peers, metadata present, manual: full cluster crash (unchanged)": {
			fake:            fakeNoCluster{host: mysql0},
			peers:           3,
			manual:          true,
			metadataPresent: true,
			want:            want{outcome: outcomeRestart, markCrash: 1},
		},
		"peers, marker check error: fails bootstrap without side effects": {
			fake:  fakeNoCluster{host: mysql0, restoredErr: errors.New("stat: EIO")},
			peers: 3,
			want:  want{err: true, restored: 1},
		},
		"peers, restore marker, createCluster wants reboot: fails, does not mark crash": {
			fake:  fakeNoCluster{host: mysql0, restored: true, createErr: errRebootClusterFromCompleteOutage},
			peers: 3,
			want:  want{err: true, errIs: errRebootClusterFromCompleteOutage, restored: 1, create: 1},
		},
		"peers, restore marker, other create error: fails, keeps marker": {
			fake:  fakeNoCluster{host: mysql0, restored: true, createErr: errors.New("boom")},
			peers: 3,
			want:  want{err: true, restored: 1, create: 1},
		},
		"peers, no marker: marking full cluster crash fails": {
			fake:  fakeNoCluster{host: mysql0, markCrashErr: errors.New("disk full")},
			peers: 3,
			want:  want{err: true, restored: 1, markCrash: 1},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := tt.fake
			outcome, err := handleNoCluster(context.Background(), f.deps(tt.peers, tt.manual, tt.metadataPresent))

			if (err != nil) != tt.want.err {
				t.Fatalf("err = %v, want error: %v", err, tt.want.err)
			}
			if tt.want.errIs != nil && !errors.Is(err, tt.want.errIs) {
				t.Fatalf("err = %v, want errors.Is %v", err, tt.want.errIs)
			}
			if err == nil && outcome != tt.want.outcome {
				t.Fatalf("outcome = %s, want %s", outcome, tt.want.outcome)
			}

			checks := []struct {
				name      string
				got, want int
			}{
				{"createCluster", f.createCalls, tt.want.create},
				{"markFullClusterCrash", f.markCrashCalls, tt.want.markCrash},
				{"removeRestoredMarker", f.removeMarkerCalls, tt.want.removeMarker},
				{"restoredWithoutMetadata", f.restoredCalls, tt.want.restored},
				{"grConfigured", f.grConfiguredCalls, tt.want.grConfigured},
			}
			for _, c := range checks {
				if c.got != c.want {
					t.Errorf("%s called %d times, want %d", c.name, c.got, c.want)
				}
			}
		})
	}
}
