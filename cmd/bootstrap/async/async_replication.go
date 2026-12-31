package async

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/sjmudd/stopwatch"
	"k8s.io/apimachinery/pkg/util/sets"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/cmd/bootstrap/utils"
	database "github.com/percona/percona-server-mysql-operator/cmd/internal/db"
	mysqldb "github.com/percona/percona-server-mysql-operator/pkg/db"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql/gtid"
)

func Bootstrap(ctx context.Context) error {
	timer := stopwatch.NewNamedStopwatch()
	err := timer.AddMany([]string{"clone", "total"})
	if err != nil {
		return errors.Wrap(err, "add timers")
	}
	timer.Start("total")

	defer func() {
		timer.Stop("total")
		log.Printf("bootstrap finished in %f seconds", timer.ElapsedSeconds("total"))
	}()

	svc := os.Getenv("SERVICE_NAME_UNREADY")
	mysqlSvc := os.Getenv("SERVICE_NAME")
	fqdn, err := utils.GetFQDN(mysqlSvc)
	if err != nil {
		return errors.Wrap(err, "get FQDN")
	}
	log.Printf("FQDN: %s", fqdn)

	lookup := func() (sets.Set[string], error) {
		peers, err := utils.Lookup(svc)
		if err != nil {
			return nil, errors.Wrap(err, "lookup")
		}
		log.Printf("Peers: %v", sets.List(peers))
		return peers, nil
	}
	topology := func(ctx context.Context, peers sets.Set[string]) (string, []string, error) {
		return getTopology(ctx, fqdn, peers)
	}

	primary, replicas, err := waitForTopology(ctx, lookup, topology, topologyRetryInterval, topologyWaitTimeout)
	if err != nil {
		return errors.Wrap(err, "get topology")
	}
	log.Printf("Primary: %s Replicas: %v", primary, replicas)

	podHostname, err := os.Hostname()
	if err != nil {
		return errors.Wrap(err, "get hostname")
	}

	podIp, err := utils.GetPodIP(podHostname)
	if err != nil {
		return errors.Wrap(err, "get pod IP")
	}
	log.Printf("PodIP: %s", podIp)

	primaryIp := ""
	if primary != fqdn {
		primaryIp, err = utils.GetPodIP(primary)
		if err != nil {
			return errors.Wrap(err, "get primary IP")
		}
	}
	log.Printf("PrimaryIP: %s", primaryIp)

	donor, err := selectDonor(ctx, fqdn, primary, replicas)
	if err != nil {
		return errors.Wrap(err, "select donor")
	}
	log.Printf("Donor: %s", donor)

	log.Printf("Opening connection to %s", podIp)
	operatorPass, err := utils.GetSecret(apiv1.UserOperator)
	if err != nil {
		return errors.Wrapf(err, "get %s password", apiv1.UserOperator)
	}

	params := database.DBParams{
		User: apiv1.UserOperator,
		Pass: operatorPass,
		Host: podIp,
	}
	readTimeout, err := utils.GetReadTimeout()
	if err != nil {
		return errors.Wrap(err, "get read timeout")
	}
	params.ReadTimeoutSeconds = readTimeout

	cloneTimeout, err := utils.GetCloneTimeout()
	if err != nil {
		return errors.Wrap(err, "get clone timeout")
	}
	params.CloneTimeoutSeconds = cloneTimeout

	// From crVersion 1.3.0 the operator sets BOOTSTRAP_CLONE_STALL_TIMEOUT, which
	// switches on a progress watchdog instead of a fixed clone timeout: the clone
	// is aborted only if it stops transferring bytes for this long (0 = disabled).
	cloneStallTimeout, stallSet, err := utils.GetCloneStallTimeout()
	if err != nil {
		return errors.Wrap(err, "get clone stall timeout")
	}
	if stallSet {
		// From 1.3.0 the progress watchdog fully governs clone termination, so
		// ignore any fixed BOOTSTRAP_CLONE_TIMEOUT here: a healthy clone should run
		// as long as it keeps making progress (and BOOTSTRAP_CLONE_STALL_TIMEOUT=0
		// means no timeout at all). The fixed timeout stays in effect only for
		// pre-1.3.0 clusters, which do not set BOOTSTRAP_CLONE_STALL_TIMEOUT.
		params.CloneTimeoutSeconds = 0
		log.Printf("Clone progress watchdog stall timeout: %ds (0 = disabled); fixed clone timeout ignored", cloneStallTimeout)
	}

	sourceRetryCount, err := utils.GetSourceRetryCount()
	if err != nil {
		return errors.Wrap(err, "get source retry count")
	}
	params.SourceRetryCount = sourceRetryCount

	sourceConnectRetry, err := utils.GetSourceConnectRetry()
	if err != nil {
		return errors.Wrap(err, "get source connect retry")
	}
	params.SourceConnectRetry = sourceConnectRetry

	db, err := database.NewDatabase(ctx, params)
	if err != nil {
		return errors.Wrap(err, "connect to database")
	}
	defer func() {
		if err := db.Close(); err != nil {
			log.Printf("ERROR: failed to close connection: %v", err)
		}
	}()

	if err := db.StopReplication(ctx); err != nil {
		return err
	}

	switch {
	case donor == "":
		if err := db.ResetReplication(ctx); err != nil {
			return err
		}

		log.Printf("Can't find a donor, we're on our own.")
		return nil
	case donor == fqdn:
		if err := db.ResetReplication(ctx); err != nil {
			return err
		}

		log.Printf("I'm the donor and therefore the primary.")
		return nil
	case primary == fqdn || primaryIp == podIp:
		if err := db.ResetReplication(ctx); err != nil {
			return err
		}

		log.Printf("I'm the primary.")
		return nil
	}

	cloneLock := filepath.Join(mysql.DataMountPath, "clone.lock")

	// Replication is started from the primary, so it is the primary's binary
	// logs that decide whether we can catch up without a clone.
	primaryExecuted, primaryPurged, err := gtidSets(ctx, primary, operatorPass, readTimeout)
	if err != nil {
		return errors.Wrapf(err, "get GTID sets from primary %s", primary)
	}

	localExecuted, err := db.GetGTIDExecuted(ctx)
	if err != nil {
		return errors.Wrap(err, "get local GTID_EXECUTED")
	}

	requireClone, err := cloneRequired(ctx, db, localExecuted, primaryExecuted, primaryPurged)
	if err != nil {
		return err
	}

	log.Printf("Clone required: %t", requireClone)
	if requireClone {
		log.Println("Checking if a clone in progress")
		inProgress, err := db.CloneInProgress(ctx)
		if err != nil {
			return errors.Wrap(err, "check if a clone in progress")
		}

		log.Printf("Clone in progress: %t", inProgress)
		if inProgress {
			return nil
		}

		if donor != primary {
			donorExecuted, _, err := gtidSets(ctx, donor, operatorPass, readTimeout)
			if err != nil {
				return errors.Wrapf(err, "get GTID sets from donor %s", donor)
			}

			covers, err := donorCoversPurged(ctx, db, donorExecuted, primaryPurged)
			if err != nil {
				return err
			}
			if !covers {
				log.Printf("Donor %s lacks transactions the primary has purged, cloning from the primary instead", donor)
				donor = primary
			}
		}

		if err := db.DisableSuperReadonly(ctx); err != nil {
			return errors.Wrap(err, "disable super read only")
		}

		timer.Start("clone")
		log.Printf("Cloning from %s", donor)
		err = db.Clone(ctx, donor, string(apiv1.UserOperator), operatorPass, mysql.DefaultAdminPort, params.CloneTimeoutSeconds, cloneStallTimeout)
		timer.Stop("clone")
		if err != nil && !errors.Is(err, database.ErrRestartAfterClone) {
			return errors.Wrapf(err, "clone from donor %s", donor)
		}

		err = createCloneLock(cloneLock)
		if err != nil {
			return errors.Wrap(err, "create clone lock")
		}

		log.Println("Clone finished. Restarting container...")

		// We return with 1 to restart container
		os.Exit(1)
	}

	if !requireClone {
		if err := deleteCloneLock(cloneLock); err != nil {
			return errors.Wrap(err, "delete clone lock")
		}
	}

	rStatus, _, err := db.ReplicationStatus(ctx)
	if err != nil {
		return errors.Wrap(err, "check replication status")
	}

	if rStatus == mysqldb.ReplicationStatusNotInitiated || rStatus == mysqldb.ReplicationStatusStopped {
		log.Println("configuring replication")

		replicaPass, err := utils.GetSecret(apiv1.UserReplication)
		if err != nil {
			return errors.Wrapf(err, "get %s password", apiv1.UserReplication)
		}

		if err := db.StopReplication(ctx); err != nil {
			return errors.Wrap(err, "stop replication")
		}

		if err := db.StartReplication(ctx, primary, replicaPass, mysql.DefaultPort, params.SourceRetryCount, params.SourceConnectRetry); err != nil {
			return errors.Wrap(err, "start replication")
		}
	}

	if err := db.EnableSuperReadonly(ctx); err != nil {
		return errors.Wrap(err, "enable super read only")
	}

	return nil
}

const (
	topologyRetryInterval = 5 * time.Second
	topologyWaitTimeout   = 10 * time.Minute
)

func waitForTopology(
	ctx context.Context,
	lookup func() (sets.Set[string], error),
	topology func(ctx context.Context, peers sets.Set[string]) (string, []string, error),
	interval time.Duration,
	timeout time.Duration,
) (string, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	lastReason := ""
	for {
		peers, err := lookup()
		if err != nil {
			return "", nil, err
		}

		primary, replicas, err := topology(ctx, peers)
		if !errors.Is(err, errIncompleteTopology) {
			return primary, replicas, err
		}
		if reason := err.Error(); reason != lastReason {
			log.Printf("Waiting for peers (giving up after %s): %s", timeout, reason)
			lastReason = reason
		}

		select {
		case <-ctx.Done():
			return "", nil, errors.Wrapf(ctx.Err(), "wait for peers: %v", err)
		case <-time.After(interval):
		}
	}
}

func getTopology(ctx context.Context, fqdn string, peers sets.Set[string]) (string, []string, error) {
	operatorPass, err := utils.GetSecret(apiv1.UserOperator)
	if err != nil {
		return "", nil, errors.Wrapf(err, "get %s password", apiv1.UserOperator)
	}

	readTimeout, err := utils.GetReadTimeout()
	if err != nil {
		return "", nil, errors.Wrap(err, "get read timeout")
	}

	connect := func(ctx context.Context, host string) (topologyPeer, error) {
		db, err := connectAsOperator(ctx, host, operatorPass, readTimeout)
		if err != nil {
			return nil, err
		}
		return db, nil
	}

	return readTopology(ctx, fqdn, peers, connect)
}

type topologyPeer interface {
	gtidSubtractor
	ReplicationStatus(ctx context.Context) (mysqldb.ReplicationStatus, string, error)
	ReportHost(ctx context.Context) (string, error)
	ServerUUID(ctx context.Context) (string, error)
	IsRetryingSource(ctx context.Context) (bool, error)
	GetGTIDExecuted(ctx context.Context) (string, error)
	IsWritable(ctx context.Context) (bool, error)
	Close() error
}

func readTopology(
	ctx context.Context,
	fqdn string,
	peers sets.Set[string],
	connect func(ctx context.Context, host string) (topologyPeer, error),
) (string, []string, error) {
	replicas := sets.New[string]()     // report_host of each reachable peer that has one set
	gtids := make(map[string]string)   // report_host -> GTID_EXECUTED
	sources := make(map[string]string) // report_host -> configured replication source host
	uuids := make(map[string]string)   // report_host -> server_uuid
	retrying := sets.New[string]()     // report_host of each peer still reconnecting to its source
	primary := ""
	writable := ""

	var subtractor gtidSubtractor
	var unreachable []string

	for _, peer := range sets.List(peers) {
		db, err := connect(ctx, peer)
		if err != nil {
			log.Printf("Peer %s is unreachable: %v", peer, err)
			unreachable = append(unreachable, peer)
			continue
		}

		defer func() {
			if err := db.Close(); err != nil {
				log.Printf("ERROR: failed to close connection: %v", err)
			}
		}()

		if subtractor == nil {
			subtractor = db
		}

		status, source, err := db.ReplicationStatus(ctx)
		if err != nil {
			return "", nil, errors.Wrap(err, "check replication status")
		}

		replicaHost, err := db.ReportHost(ctx)
		if err != nil {
			return "", nil, errors.Wrap(err, "get report_host")
		}
		if replicaHost == "" {
			continue
		}
		replicas.Insert(replicaHost)

		uuids[replicaHost], err = db.ServerUUID(ctx)
		if err != nil {
			return "", nil, errors.Wrapf(err, "get server_uuid from %s", peer)
		}

		executed, err := db.GetGTIDExecuted(ctx)
		if err != nil {
			return "", nil, errors.Wrapf(err, "get GTID_EXECUTED from %s", peer)
		}
		gtids[replicaHost] = executed
		log.Printf("Peer %s GTIDExecuted=%s", replicaHost, executed)

		if source != "" {
			sources[replicaHost] = source
			log.Printf("Peer %s is configured to replicate from %s", replicaHost, source)
		}

		if status == mysqldb.ReplicationStatusActive {
			primary = source
		}

		ok, err := db.IsRetryingSource(ctx)
		if err != nil {
			return "", nil, errors.Wrapf(err, "check whether %s is retrying its source", peer)
		}
		if ok {
			retrying.Insert(replicaHost)
		}

		ok, err = db.IsWritable(ctx)
		if err != nil {
			return "", nil, errors.Wrapf(err, "check whether %s is writable", peer)
		}
		if ok {
			writable = replicaHost
		}
	}

	if len(unreachable) > 0 && primary == "" && writable == "" {
		return "", nil, errors.Wrapf(errIncompleteTopology, "no reachable peer names the primary and %v are unreachable", unreachable)
	}

	primary, err := choosePrimary(ctx, subtractor, fqdn, peers, primary, writable, gtids, sources, uuids, retrying)
	if err != nil {
		return "", nil, err
	}

	if replicas.Len() > 0 {
		replicas.Delete(primary)
	}

	donors, err := orderDonors(ctx, subtractor, sets.List(replicas), fqdn, gtids)
	if err != nil {
		return "", nil, err
	}

	return primary, donors, nil
}

func selectDonor(ctx context.Context, fqdn, primary string, replicas []string) (string, error) {
	donor := ""

	operatorPass, err := utils.GetSecret(apiv1.UserOperator)
	if err != nil {
		return "", errors.Wrapf(err, "get %s password", apiv1.UserOperator)
	}

	readTimeout, err := utils.GetReadTimeout()
	if err != nil {
		return "", errors.Wrap(err, "get read timeout")
	}

	for _, replica := range replicas {
		db, err := connectAsOperator(ctx, replica, operatorPass, readTimeout)
		if err != nil {
			continue
		}
		db.Close()

		if fqdn != replica {
			donor = replica
			break
		}
	}

	if donor == "" && fqdn != primary {
		donor = primary
	}

	return donor, nil
}

var (
	errAheadOfPrimary = errors.New("local data is ahead of the primary")
	errDivergedPeers  = errors.New("peers have diverged")

	// following such a peer closes a ring, and orchestrator promotes out of a
	// ring without the pre-failover hook getting a say on what was lost
	errSourceOfPrimary = errors.New("this pod lost transactions its replicas received from it")

	errIncompleteTopology = errors.New("cannot determine the primary from the reachable peers")
)

// orderDonors puts the replica worth cloning from first: the one holding the most transactions.
func orderDonors(ctx context.Context, s gtidSubtractor, replicas []string, fqdn string, gtids map[string]string) ([]string, error) {
	local, ok := gtids[fqdn]
	if !ok {
		return nil, errors.Errorf("no gtid for %s", fqdn)
	}

	rest := make([]string, 0, len(replicas))
	for _, replica := range replicas {
		missing, err := s.GTIDSubtract(ctx, local, gtids[replica])
		if err != nil {
			return nil, errors.Wrapf(err, "compare %s against the local GTID set", replica)
		}
		if missing != "" {
			log.Printf("Not a donor: %s is missing %s", replica, missing)
			continue
		}

		rest = append(rest, replica)
	}

	ordered := make([]string, 0, len(rest))

	for len(rest) > 0 {
		best := 0

		for i := 1; i < len(rest); i++ {
			extra, err := s.GTIDSubtract(ctx, gtids[rest[i]], gtids[rest[best]])
			if err != nil {
				return nil, errors.Wrapf(err, "compare %s against %s", rest[i], rest[best])
			}
			if extra == "" {
				continue
			}

			// Only overtake a replica we hold nothing over, so replicas that have
			// each gone their own way keep the order they came in.
			short, err := s.GTIDSubtract(ctx, gtids[rest[best]], gtids[rest[i]])
			if err != nil {
				return nil, errors.Wrapf(err, "compare %s against %s", rest[best], rest[i])
			}
			if short == "" {
				best = i
			}
		}

		ordered = append(ordered, rest[best])
		rest = append(rest[:best], rest[best+1:]...)
	}

	return ordered, nil
}

// choosePrimary decides the primary from what getTopology read off the peers:
// the source of an actively replicating peer, else a writable peer with no
// channel, else us if a source is missing or our replicas are still
// reconnecting, else the GTID election.
func choosePrimary(
	ctx context.Context,
	s gtidSubtractor,
	fqdn string,
	peers sets.Set[string],
	active, writable string,
	gtids, sources, uuids map[string]string,
	retrying sets.Set[string],
) (string, error) {
	var primary string

	switch {
	case active != "":
		primary = active
	case peers.Len() == 1:
		return sets.List(peers)[0], nil
	case writable != "":
		// only a primary is writable, and the replicas may not have been
		// repointed to it yet
		return writable, nil
	default:
		// After a full restart the StatefulSet recreates pods in ordinal order, so
		// the old primary may not exist yet. A peer elected now can be missing its
		// transactions, and Orchestrator makes a source writable as soon as a
		// replica follows it. Stand alone instead, and leave rejoining the primary
		// to the split topology recovery.
		if source := missingSource(fqdn, gtids, sources); source != "" {
			log.Printf("Source %s has not come back yet, not following any peer", source)
			primary = fqdn
			break
		}

		ok, err := awaitedByReplicas(ctx, s, fqdn, gtids, sources, uuids, retrying)
		if err != nil {
			return "", err
		}
		if ok {
			return fqdn, nil
		}

		if primary, err = electPrimary(ctx, s, fqdn, gtids, sources); err != nil {
			return "", err
		}
	}

	if err := checkLostSource(ctx, s, fqdn, primary, gtids, sources, uuids); err != nil {
		return "", err
	}

	return primary, nil
}

// missingSource returns a pod of this cluster that a peer is configured to
// replicate from but that is not among the peers, or "" if there is none.
func missingSource(fqdn string, gtids, sources map[string]string) string {
	_, domain, _ := strings.Cut(fqdn, ".")

	for _, peer := range sets.List(sets.KeySet(sources)) {
		source := sources[peer]
		if _, ok := gtids[source]; ok {
			continue
		}
		if strings.HasSuffix(source, "."+domain) {
			return source
		}
	}

	return ""
}

// awaitedByReplicas reports whether we are a primary that restarted with its
// data before its replicas reconnected. The election would pick a replica with
// an errant transaction over us. A peer that stopped its channel gets no such
// excuse: it may have been promoted, and its transactions are its writes.
func awaitedByReplicas(ctx context.Context, s gtidSubtractor, fqdn string, gtids, sources, uuids map[string]string, retrying sets.Set[string]) (bool, error) {
	if gtids[fqdn] == "" || sources[fqdn] != "" {
		return false, nil
	}

	awaited := false
	for _, peer := range sets.List(sets.KeySet(gtids)) {
		if peer == fqdn {
			continue
		}

		errantUUID := ""
		if retrying.Has(peer) && sources[peer] == fqdn {
			awaited = true
			errantUUID = uuids[peer]
		}

		lost, err := lostTransactions(ctx, s, gtids[peer], gtids[fqdn], errantUUID)
		if err != nil {
			return false, errors.Wrapf(err, "compare GTID sets of %s and %s", peer, fqdn)
		}
		if lost != "" {
			return false, nil
		}
	}

	return awaited, nil
}

// lostTransactions returns what peer holds and local lacks, leaving out the
// transactions errantUUID originated unless it is empty.
func lostTransactions(ctx context.Context, s gtidSubtractor, peer, local, errantUUID string) (string, error) {
	lost, err := s.GTIDSubtract(ctx, peer, local)
	if err != nil || errantUUID == "" {
		return lost, err
	}

	set, err := gtid.Parse(lost)
	if err != nil {
		return "", err
	}

	return set.WithoutUUID(errantUUID).String(), nil
}

// checkLostSource refuses a primary that would leave a peer replicating from
// us while it holds transactions we lack: we are the primary, or the primary
// is that peer and following it closes a ring. Missing some means our datadir
// was re-provisioned, and a replica still retrying reattaches to it without an
// error. A replica's own errant transactions are not lost data, unless our
// datadir is empty: it may have written them as a former primary.
func checkLostSource(ctx context.Context, s gtidSubtractor, fqdn, primary string, gtids, sources, uuids map[string]string) error {
	for _, peer := range sets.List(sets.KeySet(sources)) {
		if sources[peer] != fqdn || (primary != fqdn && peer != primary) {
			continue
		}

		errantUUID := ""
		if primary == fqdn && gtids[fqdn] != "" {
			errantUUID = uuids[peer]
		}

		lost, err := lostTransactions(ctx, s, gtids[peer], gtids[fqdn], errantUUID)
		if err != nil {
			return errors.Wrapf(err, "compare GTID sets of %s and %s", peer, fqdn)
		}
		if lost != "" {
			return errors.Wrapf(errSourceOfPrimary, "%s replicates from this pod and holds %s it lacks", peer, lost)
		}
	}

	return nil
}

// electPrimary picks the peer whose executed GTID set holds every other peer's.
// When several do, it picks the one most other peers are configured to replicate
// from, and failing that the first of them that is not fqdn.
func electPrimary(ctx context.Context, s gtidSubtractor, fqdn string, gtids, sources map[string]string) (string, error) {
	if len(gtids) == 0 {
		return "", nil
	}

	peers := sets.List(sets.KeySet(gtids))
	complete := make([]string, 0, len(peers))

	for _, candidate := range peers {
		holdsAll := true

		for peer, gtid := range gtids {
			if peer == candidate {
				continue
			}

			missing, err := s.GTIDSubtract(ctx, gtid, gtids[candidate])
			if err != nil {
				return "", errors.Wrapf(err, "compare GTID sets of %s and %s", peer, candidate)
			}
			if missing != "" {
				holdsAll = false
				break
			}
		}

		if holdsAll {
			complete = append(complete, candidate)
		}
	}

	switch len(complete) {
	case 0:
		return "", errors.Wrapf(errDivergedPeers, "none of %v holds every transaction", peers)
	case 1:
		return complete[0], nil
	}

	// replicas whose source died keep their channel configured, so it still
	// names the primary. Without this the primary restarting before a failover
	// would follow one of its own replicas
	best, bestVotes := "", 0
	for _, candidate := range complete {
		votes := 0
		for peer, source := range sources {
			if peer != candidate && source == candidate {
				votes++
			}
		}

		if votes > bestVotes {
			best, bestVotes = candidate, votes
		}
	}
	if best != "" {
		return best, nil
	}

	// The complete peers hold the same transactions, so there is nothing to
	// lose whichever of them we point replication at. Prefer another pod: ours
	// has just started and is the one asking.
	for _, candidate := range complete {
		if candidate != fqdn {
			return candidate, nil
		}
	}

	return "", nil
}

type gtidSubtractor interface {
	GTIDSubtract(ctx context.Context, set, other string) (string, error)
}

// cloneRequired reports whether the local data directory has to be re-provisioned
// before it can replicate from the primary.
func cloneRequired(ctx context.Context, s gtidSubtractor, local, primaryExecuted, primaryPurged string) (bool, error) {
	ahead, err := s.GTIDSubtract(ctx, local, primaryExecuted)
	if err != nil {
		return false, errors.Wrap(err, "compare local GTID set against the primary")
	}
	if ahead != "" {
		// CLONE INSTANCE drops all user data. The primary doesn't have these
		// transactions, so cloning is the thing that would lose them.
		return false, errors.Wrapf(errAheadOfPrimary, "primary is missing %s", ahead)
	}

	missing, err := s.GTIDSubtract(ctx, primaryPurged, local)
	if err != nil {
		return false, errors.Wrap(err, "compare primary's purged GTID set against the local one")
	}

	// The primary no longer has the binary logs we would need to catch up.
	return missing != "", nil
}

// donorCoversPurged reports whether a clone of the donor could catch up with the primary.
func donorCoversPurged(ctx context.Context, s gtidSubtractor, donorExecuted, primaryPurged string) (bool, error) {
	missing, err := s.GTIDSubtract(ctx, primaryPurged, donorExecuted)
	if err != nil {
		return false, errors.Wrap(err, "compare primary's purged GTID set against the donor")
	}

	return missing == "", nil
}

func connectAsOperator(ctx context.Context, host, operatorPass string, readTimeout uint32) (*database.DB, error) {
	db, err := database.NewDatabase(ctx, database.DBParams{
		User:               apiv1.UserOperator,
		Pass:               operatorPass,
		Host:               host,
		ReadTimeoutSeconds: readTimeout,
	})
	if err != nil {
		return nil, errors.Wrapf(err, "connect to %s", host)
	}

	return db, nil
}

func gtidSets(ctx context.Context, host, operatorPass string, readTimeout uint32) (string, string, error) {
	db, err := connectAsOperator(ctx, host, operatorPass, readTimeout)
	if err != nil {
		return "", "", err
	}

	defer func() {
		if err := db.Close(); err != nil {
			log.Printf("ERROR: failed to close connection: %v", err)
		}
	}()

	executed, err := db.GetGTIDExecuted(ctx)
	if err != nil {
		return "", "", err
	}

	purged, err := db.GetGTIDPurged(ctx)
	if err != nil {
		return "", "", err
	}

	return executed, purged, nil
}

func createCloneLock(file string) error {
	_, err := os.Create(file)
	return errors.Wrapf(err, "create %s", file)
}

func deleteCloneLock(file string) error {
	err := os.Remove(file)
	if os.IsNotExist(err) {
		return nil
	}

	return errors.Wrapf(err, "remove %s", file)
}
