package gr

import (
	"context"
	"log"

	"github.com/pkg/errors"
)

// instanceConfigurer is the part of mysqlsh used to configure the local instance.
type instanceConfigurer interface {
	configureInstance(ctx context.Context, opts *configureInstanceOpts) error
}

// configureLocal runs configureInstance on the local instance. It reports
// metadataUpgradePending when mysqlsh rejects the installed metadata as
// incompatible (MYSQLSH 51107): the instance can still rejoin or be rebooted,
// and the metadata is upgraded once it is back in the cluster.
func configureLocal(ctx context.Context, local instanceConfigurer, opts *configureInstanceOpts) (metadataUpgradePending bool, err error) {
	err = local.configureInstance(ctx, opts)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, errIncompatibleMetadata) {
		log.Printf("Installed InnoDB Cluster metadata is incompatible with this mysqlsh; skipping configureInstance until the metadata is upgraded")
		return true, nil
	}
	return false, err
}

// noClusterOutcome tells Bootstrap what to do when no peer has a reachable cluster.
type noClusterOutcome int

const (
	// outcomeCreated means this instance created the cluster. Connect and continue.
	outcomeCreated noClusterOutcome = iota
	// outcomeRestart means exit so the container restarts: either the full
	// cluster crash marker was written, or the pod waits for mysql-0.
	outcomeRestart
	// outcomeSkip means manual bootstrap mode: leave the instance alone.
	outcomeSkip
)

func (o noClusterOutcome) String() string {
	switch o {
	case outcomeCreated:
		return "created"
	case outcomeRestart:
		return "restart"
	case outcomeSkip:
		return "skip"
	}
	return "unknown"
}

// noClusterInstance is the part of mysqlsh used when no cluster is reachable.
type noClusterInstance interface {
	hostname() string
	createCluster(ctx context.Context, opts *createClusterOpts) error
	grConfigured(ctx context.Context) (bool, error)
}

// noClusterDeps holds everything handleNoCluster needs, so tests can replace
// mysqlsh, the restore marker and full cluster crash handling.
type noClusterDeps struct {
	local           noClusterInstance
	peerCount       int
	manualMode      bool
	metadataPresent bool

	createOpts              func() (*createClusterOpts, error)
	restoredWithoutMetadata func() (bool, error)
	removeRestoredMarker    func() error
	markFullClusterCrash    func(ctx context.Context) error
}

// handleNoCluster decides what to do when the local instance can't connect to
// any cluster. If it returns an error, Bootstrap must return that error and
// ignore the outcome.
func handleNoCluster(ctx context.Context, d noClusterDeps) (noClusterOutcome, error) {
	if d.peerCount == 1 {
		return d.singlePeer(ctx)
	}
	return d.multiplePeers(ctx)
}

// singlePeer handles the only pod in the cluster, e.g. a fresh cluster or a
// restore where mysql-0 starts alone.
func (d noClusterDeps) singlePeer(ctx context.Context) (noClusterOutcome, error) {
	if d.manualMode {
		configured, err := d.local.grConfigured(ctx)
		if err != nil {
			log.Printf("WARNING: failed to check if GR is configured: %v", err)
		}
		if configured {
			log.Printf("GR was previously configured (group_replication_group_name is non-empty), triggering full cluster crash recovery")
			return d.fullClusterCrash(ctx)
		}

		log.Printf("Manual bootstrap mode: skipping cluster creation")
		return outcomeSkip, nil
	}

	log.Printf("Creating InnoDB cluster on %s", d.local.hostname())
	outcome, err := d.create(ctx)
	if errors.Is(err, errRebootClusterFromCompleteOutage) {
		log.Printf("Cluster already exists, we need to reboot")
		return d.fullClusterCrash(ctx)
	}
	return outcome, err
}

// multiplePeers handles a pod that sees other pods but can't reach a cluster.
// That is a full cluster crash, unless a restore job dropped the metadata.
func (d noClusterDeps) multiplePeers(ctx context.Context) (noClusterOutcome, error) {
	// Only a restore job may tell us that missing metadata is expected.
	// Anything else (e.g. a datadir re-initialized after its PVC was lost)
	// must go through full cluster crash recovery. This pod can't see whether
	// its peers have data; if it created a cluster, they would be cloned over.
	restored := false
	if !d.metadataPresent {
		var err error
		restored, err = d.restoredWithoutMetadata()
		if err != nil {
			return outcomeRestart, errors.Wrap(err, "check restore marker")
		}
	}

	if !restored {
		log.Printf("Can't connect to any of the peers, we need to reboot")
		return d.fullClusterCrash(ctx)
	}

	if d.manualMode {
		log.Printf("Manual bootstrap mode: restored datadir has no InnoDB Cluster metadata, skipping cluster creation")
		return outcomeSkip, nil
	}

	// The restore controller keeps only the mysql-0 PVC, so only mysql-0
	// has the restored data. Never create the cluster anywhere else.
	if !isFirstOrdinal(d.local.hostname()) {
		log.Printf("Restored datadir on %s is not mysql-0; waiting for mysql-0 to create the cluster", d.local.hostname())
		return outcomeRestart, nil
	}

	log.Printf("Restored datadir has no InnoDB Cluster metadata; creating cluster on %s", d.local.hostname())
	outcome, err := d.create(ctx)
	if err != nil {
		return outcome, errors.Wrap(err, "create cluster on restored datadir")
	}
	return outcome, nil
}

func (d noClusterDeps) create(ctx context.Context) (noClusterOutcome, error) {
	opts, err := d.createOpts()
	if err != nil {
		return outcomeRestart, errors.Wrap(err, "get createCluster options")
	}
	if err := d.local.createCluster(ctx, opts); err != nil {
		return outcomeRestart, err
	}

	if err := d.removeRestoredMarker(); err != nil {
		log.Printf("WARNING: failed to remove restore marker: %v", err)
	}
	return outcomeCreated, nil
}

func (d noClusterDeps) fullClusterCrash(ctx context.Context) (noClusterOutcome, error) {
	if err := d.markFullClusterCrash(ctx); err != nil {
		return outcomeRestart, errors.Wrap(err, "handle full cluster crash")
	}
	return outcomeRestart, nil
}
