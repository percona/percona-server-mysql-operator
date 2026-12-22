package gr

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	v "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
	"github.com/sjmudd/stopwatch"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/cmd/bootstrap/utils"
	database "github.com/percona/percona-server-mysql-operator/cmd/internal/db"
	"github.com/percona/percona-server-mysql-operator/pkg/innodbcluster"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

var (
	errRebootClusterFromCompleteOutage   = errors.New("run dba.rebootClusterFromCompleteOutage() to reboot the cluster from complete outage")
	errEmptyGTIDSet                      = errors.New("The target instance has an empty GTID set so it cannot be safely rejoined to the cluster. Please remove it and add it back to the cluster.")
	errInstanceMissingPurgedTransactions = errors.New("The instance is missing transactions that were purged from all cluster members.")
)

var sensitiveRegexp = regexp.MustCompile(":.*@")

// clusterNameRegexp matches valid Kubernetes resource names (RFC 1123 label).
var clusterNameRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// seedsRegexp matches a comma-separated list of host:port pairs where host is
// a DNS name or IP address. Single quotes and backticks are explicitly excluded.
var seedsRegexp = regexp.MustCompile(`^[a-zA-Z0-9._:-]+(,[a-zA-Z0-9._:-]+)*$`)

type mysqlsh struct {
	clusterName string
	host        string
	version     *v.Version
}

func newShell(host string, version *v.Version) (*mysqlsh, error) {
	name := os.Getenv("INNODB_CLUSTER_NAME")
	if !clusterNameRegexp.MatchString(name) {
		return nil, errors.Errorf("invalid INNODB_CLUSTER_NAME %q: must match %s", name, clusterNameRegexp)
	}
	return &mysqlsh{
		clusterName: name,
		version:     version,
		host:        host,
	}, nil
}

func (m *mysqlsh) compareVersionWith(ver string) int {
	return m.version.Compare(v.Must(v.NewVersion(ver)))
}

func (m *mysqlsh) getURI() string {
	operatorPass, err := utils.GetSecret(apiv1.UserOperator)
	if err != nil {
		return ""
	}

	return fmt.Sprintf("%s:%s@%s", apiv1.UserOperator, url.QueryEscape(operatorPass), m.host)
}

func (m *mysqlsh) run(ctx context.Context, cmd string) (bytes.Buffer, bytes.Buffer, error) {
	var stdoutb, stderrb bytes.Buffer

	log.Printf("Running %s", sensitiveRegexp.ReplaceAllString(cmd, ":*****@"))

	c := exec.CommandContext(ctx, "mysqlsh", "--no-wizard", "--js", "--uri", m.getURI(), "-e", cmd)

	logWriter := util.NewSensitiveWriter(log.Writer(), sensitiveRegexp)

	c.Stdout = io.MultiWriter(logWriter, &stdoutb)
	c.Stderr = io.MultiWriter(logWriter, &stderrb)

	err := c.Run()

	return stdoutb, stderrb, errors.Wrapf(err, "stderr: %s", stderrb.String())
}

func (m *mysqlsh) clusterStatus(ctx context.Context) (innodbcluster.Status, error) {
	var stdoutb, stderrb bytes.Buffer

	args := []string{"--result-format", "json", "--uri", m.getURI(), "--cluster", "--js", "--", "cluster", "status"}

	c := exec.CommandContext(ctx, "mysqlsh", args...)
	c.Stdout = &stdoutb
	c.Stderr = &stderrb

	status := innodbcluster.Status{}

	if err := c.Run(); err != nil {
		return status, errors.Wrapf(err, "run Cluster.status(), stdout: %s, stderr: %s", stdoutb.String(), stderrb.String())
	}

	if err := json.Unmarshal(stdoutb.Bytes(), &status); err != nil {
		return status, errors.Wrap(err, "unmarshal status")
	}

	return status, nil
}

func (m *mysqlsh) rescanCluster(ctx context.Context) error {
	var cmd string
	if m.compareVersionWith("8.4") >= 0 {
		cmd = fmt.Sprintf("dba.getCluster('%s').rescan({'addUnmanaged': true, 'removeObsolete': true})", m.clusterName)
	} else {
		cmd = fmt.Sprintf("dba.getCluster('%s').rescan({'addInstances': 'auto', 'removeInstances': 'auto'})", m.clusterName)
	}

	if _, _, err := m.run(ctx, cmd); err != nil {
		return errors.Wrap(err, "rescan cluster")
	}

	return nil
}

type SQLResult struct {
	Error string           `json:"error,omitempty"`
	Rows  []map[string]any `json:"rows,omitempty"`
}

func (m *mysqlsh) runSQL(ctx context.Context, sql string) (SQLResult, error) {
	var stdoutb, stderrb bytes.Buffer

	args := []string{"--uri", m.getURI(), "--sql", "--json=raw", "--quiet-start", "2", "-e", sql}

	c := exec.CommandContext(ctx, "mysqlsh", args...)
	c.Stdout = &stdoutb
	c.Stderr = &stderrb

	var result SQLResult

	if err := c.Run(); err != nil {
		return result, errors.Wrapf(err, "run %s, stdout: %s, stderr: %s", sql, stdoutb.String(), stderrb.String())
	}

	if err := json.Unmarshal(stdoutb.Bytes(), &result); err != nil {
		return result, errors.Wrapf(err, "unmarshal result %s", stdoutb.String())
	}

	if len(result.Error) > 0 {
		return result, errors.New(result.Error)
	}

	return result, nil
}

func (m *mysqlsh) getGTIDExecuted(ctx context.Context) (string, error) {
	result, err := m.runSQL(ctx, "SELECT @@GTID_EXECUTED")
	if err != nil {
		return "", err
	}

	v, ok := result.Rows[0]["@@GTID_EXECUTED"]
	if !ok {
		return "", errors.Errorf("unexpected output: %+v", result)
	}

	s, ok := v.(string)
	if !ok {
		return "", errors.Errorf("unexpected type: %T", v)
	}

	return s, nil
}

func (m *mysqlsh) setGroupSeeds(ctx context.Context, seeds string) error {
	if seeds != "" && !seedsRegexp.MatchString(seeds) {
		return errors.Errorf("invalid group_replication_group_seeds value %q", seeds)
	}
	sql := fmt.Sprintf("SET PERSIST group_replication_group_seeds = '%s'", seeds)

	_, err := m.runSQL(ctx, sql)
	return err
}

func updateGroupPeers(ctx context.Context, peers sets.Set[string], version *v.Version) error {
	log.Printf("Updating group seeds in peers: %v", peers.UnsortedList())

	seedList := make([]string, 0)
	for _, peer := range peers.UnsortedList() {
		seedList = append(seedList, fmt.Sprintf("%s:%d", peer, 3306))
	}

	slices.SortFunc(seedList, func(a, b string) int {
		return strings.Compare(a, b)
	})

	for _, peer := range peers.UnsortedList() {
		sh, err := newShell(peer, version)
		if err != nil {
			log.Printf("ERROR: failed to create shell for peer %s: %s", peer, err)
			continue
		}

		log.Printf("Connected to peer %s", peer)

		tmpSeeds := make([]string, 0)
		for _, seed := range seedList {
			// peer shouldn't have its own host as seed
			if seed == fmt.Sprintf("%s:%d", peer, 3306) {
				continue
			}
			tmpSeeds = append(tmpSeeds, seed)
		}

		seeds := strings.Join(tmpSeeds, ",")
		if seeds == "" {
			log.Printf("seeds are empty")
			continue
		}

		if err := sh.setGroupSeeds(ctx, seeds); err != nil {
			log.Printf("ERROR: failed to set @@group_replication_group_seeds in %s: %s", peer, err)
			continue
		}

		log.Printf("Seeds: %s", seeds)
		log.Printf("Updated group_replication_group_seeds in peer %s", peer)
	}

	return nil
}

// setReplicaParallelWorkers persists replica_parallel_workers on the instance,
// the same way configureInstance does for its applierWorkerThreads option.
func (m *mysqlsh) setReplicaParallelWorkers(ctx context.Context, workers int32) error {
	_, err := m.runSQL(ctx, fmt.Sprintf("SET PERSIST replica_parallel_workers = %d", workers))
	return err
}

func (m *mysqlsh) configureInstance(ctx context.Context, opts *configureInstanceOpts) error {
	var cmd string
	if m.compareVersionWith("8.4") >= 0 {
		cmd = fmt.Sprintf("dba.configureInstance('%s', %s)", m.getURI(), opts)
	} else {
		cmd = fmt.Sprintf("dba.configureLocalInstance('%s', {'clearReadOnly': true})", m.getURI())
	}

	if _, _, err := m.run(ctx, cmd); err != nil {
		return errors.Wrap(err, "configure instance")
	}

	return nil
}

func (m *mysqlsh) createCluster(ctx context.Context, opts *createClusterOpts) error {
	_, stderr, err := m.run(ctx, fmt.Sprintf("dba.createCluster('%s', %s)", m.clusterName, opts))
	if err != nil {
		if strings.Contains(stderr.String(), "dba.rebootClusterFromCompleteOutage") {
			return errRebootClusterFromCompleteOutage
		}
		if f := incompatibleTablesFailure(stderr.String()); f != nil {
			return f
		}
		return errors.Wrap(err, "create InnoDB cluster")
	}

	return nil
}

func (m *mysqlsh) upgradeMetadata(ctx context.Context) error {
	_, _, err := m.run(ctx, "dba.upgradeMetadata()")
	if err != nil {
		return errors.Wrap(err, "upgrade InnoDB cluster metadata")
	}

	return nil
}

// addInstanceCmd builds the addInstance call. localAddress is added only when
// non-empty.
func addInstanceCmd(
	clusterName,
	instanceDef string,
	method innodbcluster.RecoveryMethod,
	shellAtLeast84 bool,
	localAddress string,
) string {
	progress := "'waitRecovery': 2"
	if shellAtLeast84 {
		progress = "'recoveryProgress': 1"
	}

	extra := ""
	if localAddress != "" {
		extra = fmt.Sprintf(", 'localAddress': '%s'", localAddress)
	}

	return fmt.Sprintf(
		"dba.getCluster('%s').addInstance('%s', {'recoveryMethod': '%s', %s%s})",
		clusterName, instanceDef, method, progress, extra,
	)
}

func (m *mysqlsh) addInstance(
	ctx context.Context,
	instanceDef string,
	method innodbcluster.RecoveryMethod,
	localAddress string,
) error {
	cmd := addInstanceCmd(m.clusterName, instanceDef, method, m.compareVersionWith("8.4") >= 0, localAddress)
	if _, _, err := m.run(ctx, cmd); err != nil {
		return errors.Wrap(err, "add instance")
	}

	return nil
}

func (m *mysqlsh) rejoinInstance(ctx context.Context, instanceDef string) error {
	_, stderr, err := m.run(ctx, fmt.Sprintf("dba.getCluster('%s').rejoinInstance('%s')", m.clusterName, instanceDef))
	if err != nil {
		if strings.Contains(stderr.String(), "empty GTID set") {
			return errEmptyGTIDSet
		}
		if strings.Contains(stderr.String(), "is missing transactions that were purged from all cluster members") {
			return errInstanceMissingPurgedTransactions
		}
		return errors.Wrap(err, "rejoin instance")
	}

	return nil
}

func (m *mysqlsh) removeInstance(ctx context.Context, instanceDef string, force bool) error {
	_, _, err := m.run(ctx, fmt.Sprintf("dba.getCluster('%s').removeInstance('%s', {'force': %t})", m.clusterName, instanceDef, force))
	if err != nil {
		return errors.Wrap(err, "remove instance")
	}

	return nil
}

func connectToLocal(version *v.Version) (*mysqlsh, error) {
	fqdn, err := utils.GetFQDN(os.Getenv("SERVICE_NAME"))
	if err != nil {
		return nil, errors.Wrap(err, "get FQDN")
	}

	return newShell(fqdn, version)
}

func connectToCluster(ctx context.Context, peers sets.Set[string], version *v.Version) (*mysqlsh, error) {
	for _, peer := range sets.List(peers) {
		shell, err := newShell(peer, version)
		if err != nil {
			log.Printf("Failed to create shell for peer %s: %s", peer, err)
			continue
		}
		stdout, stderr, err := shell.run(ctx, fmt.Sprintf("dba.getCluster('%s')", shell.clusterName))
		if err != nil {
			log.Printf("Failed get cluster from peer %s, stdout: %s stderr: %s", peer, stdout.String(), stderr.String())
			continue
		}

		return shell, nil
	}

	return nil, errors.New("failed to open connection to cluster")
}

func isGRConfigured(ctx context.Context, shell *mysqlsh) (bool, error) {
	result, err := shell.runSQL(ctx, "SELECT COALESCE(@@global.group_replication_group_name, '') AS gr_group_name")
	if err != nil {
		return false, errors.Wrap(err, "query group_replication_group_name")
	}

	if len(result.Rows) != 1 {
		return false, errors.Errorf("unexpected output: %+v", result)
	}

	v, ok := result.Rows[0]["gr_group_name"]
	if !ok {
		return false, errors.Errorf("unexpected output: %+v", result)
	}

	s, ok := v.(string)
	if !ok {
		return false, errors.Errorf("unexpected type for gr_group_name: %T", v)
	}

	return s != "", nil
}

func handleFullClusterCrash(ctx context.Context, version *v.Version) error {
	localShell, err := connectToLocal(version)
	if err != nil {
		return errors.Wrap(err, "connect to local")
	}

	result, err := localShell.getGTIDExecuted(ctx)
	if err != nil {
		return errors.Wrap(err, "get GTID_EXECUTED")
	}

	gtidExecuted := strings.ReplaceAll(result, "\n", "")
	log.Printf("GTID_EXECUTED: %s", gtidExecuted)

	if err := utils.CreateFullClusterCrashFile(gtidExecuted); err != nil {
		return err
	}

	return nil
}

func getMySQLShellVersion(ctx context.Context) (*v.Version, error) {
	re, err := regexp.Compile(`MySQL (\d+\.\d+\.\d+)`)
	if err != nil {
		return nil, err
	}

	var stdoutb, stderrb bytes.Buffer

	c := exec.CommandContext(ctx, "mysqlsh", "--version")
	c.Stdout = &stdoutb
	c.Stderr = &stderrb

	if err := c.Run(); err != nil {
		return nil, errors.Wrapf(err, "run mysqlsh --version (stdout: %s, stderr: %s)", stdoutb.String(), stderrb.String())
	}

	f := re.FindSubmatch(stdoutb.Bytes())
	if len(f) < 1 {
		return nil, errors.Errorf("couldn't extract version information from mysqlsh --version (stdout: %s, stderr: %s)", stdoutb.String(), stderrb.String())
	}

	version, err := v.NewVersion(string(f[1]))
	if err != nil {
		return nil, errors.Wrap(err, "parse version")
	}

	return version, nil
}

func Bootstrap(ctx context.Context) error {
	timer := stopwatch.NewNamedStopwatch()
	err := timer.Add("total")
	if err != nil {
		return errors.Wrap(err, "add timer")
	}
	timer.Start("total")

	defer func() {
		timer.Stop("total")
		log.Printf("bootstrap finished in %f seconds", timer.ElapsedSeconds("total"))
	}()

	log.Println("Starting bootstrap...")

	mysqlshVer, err := getMySQLShellVersion(ctx)
	if err != nil {
		return errors.Wrap(err, "get mysqlsh version")
	}
	log.Println("mysql-shell version:", mysqlshVer)

	localShell, err := connectToLocal(mysqlshVer)
	if err != nil {
		return errors.Wrap(err, "connect to local")
	}

	// Clear group_replication_group_seeds early to prevent any stale entries
	// from causing "Peer address is not valid" errors during cluster operations
	log.Printf("Clearing any stale group_replication_group_seeds")
	if err := localShell.setGroupSeeds(ctx, ""); err != nil {
		log.Printf("WARNING: failed to clear group_replication_group_seeds: %v", err)
	}

	myCnf, err := readMyCnf(mysql.SecretMyCnfPath, mysql.CustomMyCnfPath, mysql.AutoConfigCnfPath)
	if err != nil {
		return err
	}

	configureOpts, err := getConfigureInstanceOpts(myCnf)
	if err != nil {
		return errors.Wrap(err, "get configureInstance options")
	}

	upgradeMetadata := false
	err = localShell.configureInstance(ctx, configureOpts)
	switch {
	case err != nil && errNeedsMetadataUpgrade(err):
		// The local instance has a copy of the metadata schema older than mysql-shell
		// supports, and mysql-shell refuses configureInstance against it. The metadata
		// can only be upgraded through a running cluster with all its members ONLINE,
		// which may need this instance (e.g. pod zero stays in the metadata while it
		// restarts). addInstance and rejoinInstance accept the older metadata, so join
		// first and upgrade the metadata once the instance is ONLINE.
		log.Printf("InnoDB Cluster metadata is older than mysql-shell %s requires", mysqlshVer)

		reachable, err := clusterReachable(ctx, mysqlshVer)
		if err != nil {
			return errors.Wrap(err, "check if cluster is reachable")
		}

		// If we don't have a reachable cluster, we must trigger full cluster crash recovery.
		if !reachable {
			// In manual mode, full cluster crash should be triggered only if GR was configured before.
			if os.Getenv("BOOTSTRAP_MODE") == string(apiv1.BootstrapModeManual) {
				if grConfigured, err := isGRConfigured(ctx, localShell); err != nil {
					log.Printf("WARNING: failed to check if GR is configured: %v", err)
				} else if !grConfigured {
					// Since we are skipping configureInstance, this needs to be done explicitly
					if err := localShell.setReplicaParallelWorkers(ctx, configureOpts.applierWorkerThreads); err != nil {
						return errors.Wrap(err, "set replica_parallel_workers")
					}
					log.Printf("Manual bootstrap mode: skipping cluster creation")
					return nil
				}
			}

			log.Printf("No reachable InnoDB cluster, starting full cluster crash recovery")
			if err := handleFullClusterCrash(ctx, mysqlshVer); err != nil {
				return errors.Wrap(err, "handle full cluster crash")
			}
			os.Exit(1)
		}

		log.Printf("Skipping configureInstance for %s, the metadata will be upgraded after it joins the cluster", localShell.host)

		// Since we are skipping configureInstance, this needs to be done explicitly
		if err := localShell.setReplicaParallelWorkers(ctx, configureOpts.applierWorkerThreads); err != nil {
			return errors.Wrap(err, "set replica_parallel_workers")
		}
		upgradeMetadata = true
	case err != nil:
		return err
	default:
		log.Printf("Instance (%s) configured to join to the InnoDB cluster", localShell.host)
	}

	advertised, err := utils.GetAdvertisedAddress(localShell.host)
	if err != nil {
		return errors.Wrap(err, "get advertised address")
	}

	// When report_host is not the internal name, keep Group Replication
	// traffic on the internal name instead of letting it follow report_host.
	// localAddress defaults to report_host, but Group Replication only starts
	// if localAddress resolves to an IP on one of the pod's own interfaces.
	grLocal := ""
	if advertised != localShell.host {
		opts, err := getCreateClusterOpts(myCnf)
		if err != nil {
			return errors.Wrap(err, "get createCluster options")
		}
		grLocal = grLocalAddress(localShell.host, opts.communicationStack)
		log.Printf("Instance announces %s, Group Replication local address is %s", advertised, grLocal)
	}

	peers, err := utils.Lookup(os.Getenv("SERVICE_NAME"))
	if err != nil {
		return errors.Wrap(err, "lookup")
	}
	log.Printf("peers: %v", sets.List(peers))

	shell, err := connectToCluster(ctx, peers, mysqlshVer)
	if err != nil {
		log.Printf("Failed to connect to the cluster: %v", err)

		if peers.Len() == 1 {
			if os.Getenv("BOOTSTRAP_MODE") == string(apiv1.BootstrapModeManual) {
				grConfigured, err := isGRConfigured(ctx, localShell)
				if err != nil {
					log.Printf("WARNING: failed to check if GR is configured: %v", err)
				}
				if grConfigured {
					log.Printf("GR was previously configured (group_replication_group_name is non-empty), triggering full cluster crash recovery")
					if err := handleFullClusterCrash(ctx, mysqlshVer); err != nil {
						return errors.Wrap(err, "handle full cluster crash")
					}
					os.Exit(1)
				}

				// In manual mode the cluster is created from outside, by the
				// ClusterSet's createReplicaCluster, which doesn't know this
				// pod's internal name. Persist the local address here so
				// createReplicaCluster can read it from the instance and pass
				// it as localAddress, instead of defaulting to report_host.
				if grLocal != "" {
					q, err := persistLocalAddressQuery(grLocal)
					if err != nil {
						return err
					}
					if _, err := localShell.runSQL(ctx, q); err != nil {
						return errors.Wrap(err, "persist group replication local address")
					}
					log.Printf("Persisted Group Replication local address %s", grLocal)
				}

				log.Printf("Manual bootstrap mode: skipping cluster creation")
				return nil
			}

			createOpts, err := getCreateClusterOpts(myCnf)
			if err != nil {
				return errors.Wrap(err, "get createCluster options")
			}
			createOpts.localAddress = grLocal

			log.Printf("Creating InnoDB cluster: %s", localShell.clusterName)
			err = localShell.createCluster(ctx, createOpts)
			if err != nil {
				if errors.Is(err, errRebootClusterFromCompleteOutage) {
					log.Printf("Cluster already exists, we need to reboot")
					if err := handleFullClusterCrash(ctx, mysqlshVer); err != nil {
						return errors.Wrap(err, "handle full cluster crash")
					}

					// force restart container
					os.Exit(1)
				} else {
					return err
				}
			}

			shell, err = connectToCluster(ctx, peers, mysqlshVer)
			if err != nil {
				return errors.Wrap(err, "connect to the cluster")
			}
		} else {
			log.Printf("Can't connect to any of the peers, we need to reboot")

			if err := handleFullClusterCrash(ctx, mysqlshVer); err != nil {
				return errors.Wrap(err, "handle full cluster crash")
			}

			// force restart container
			os.Exit(1)
		}
	}

	log.Printf("Connected to peer %s", shell.host)

	status, err := shell.clusterStatus(ctx)
	if err != nil {
		return errors.Wrap(err, "get cluster status")
	}

	log.Printf("Cluster status:\n%s", status)

	var primary string
	for _, member := range status.DefaultReplicaSet.Topology {
		if member.MemberRole == innodbcluster.MemberRolePrimary {
			primary = member.Address
			if member.MemberState != innodbcluster.MemberStateOnline {
				log.Printf("Primary (%s) is not ONLINE. Starting full cluster crash recovery...", member.Address)

				if err := handleFullClusterCrash(ctx, mysqlshVer); err != nil {
					return errors.Wrap(err, "handle full cluster crash")
				}

				// force restart container
				os.Exit(1)
			}
		}
	}
	log.Printf("Primary is %s", primary)

	member, ok := findLocalMember(status.DefaultReplicaSet.Topology, advertised, localShell.host)
	if !ok {
		member, ok = findLocalMemberByUUID(ctx, shell, localShell, status.DefaultReplicaSet.Topology)
	}
	if !ok {
		recoveryMethod, err := getRecoveryMethod(ctx, primary, localShell.host)
		if err != nil {
			return errors.Wrap(err, "get recovery method")
		}

		log.Printf("Adding instance (%s) to InnoDB cluster using %s recovery", localShell.host, recoveryMethod)

		if err := shell.addInstance(ctx, localShell.getURI(), recoveryMethod, grLocal); err != nil {
			return err
		}

		log.Printf("Added instance (%s) to InnoDB cluster", localShell.host)
	}

	rescanNeeded := false
	if len(member.InstanceErrors) > 0 {
		log.Printf("Instance (%s) has errors:", localShell.host)
		for i, instErr := range member.InstanceErrors {
			log.Printf("Error %d: %s", i, instErr)
			rescanNeeded = rescanNeeded || strings.Contains(instErr, "rescan()")
		}
	}

	switch member.MemberState {
	case innodbcluster.MemberStateOnline:
		log.Printf("Instance (%s) is already in InnoDB Cluster and its state is %s", localShell.host, member.MemberState)
	case innodbcluster.MemberStateMissing:
		log.Printf("Instance (%s) is in InnoDB Cluster but its state is %s", localShell.host, member.MemberState)
		err := shell.rejoinInstance(ctx, localShell.getURI())
		if err != nil {
			if errors.Is(err, errEmptyGTIDSet) || errors.Is(err, errInstanceMissingPurgedTransactions) {
				log.Printf("Removing instance (%s) from cluster", localShell.host)
				err := shell.removeInstance(ctx, localShell.getURI(), true)
				if err != nil {
					return err
				}

				// we deliberately fail the bootstrap after removing instance to add it back
				os.Exit(1)
			}
			return err
		}

		log.Printf("Instance (%s) rejoined to InnoDB cluster", localShell.host)
	case innodbcluster.MemberStateUnreachable:
		log.Printf("Instance (%s) is in InnoDB Cluster but its state is %s", localShell.host, member.MemberState)
		os.Exit(1)
	}

	if err := updateGroupPeers(ctx, peers, mysqlshVer); err != nil {
		return err
	}

	if rescanNeeded {
		err := retry.OnError(retry.DefaultBackoff, func(err error) bool {
			return strings.Contains(err.Error(), "Another operation requiring access to the member is still in progress")
		}, func() error {
			return shell.rescanCluster(ctx)
		})
		if err != nil {
			return err
		}

		log.Println("Cluster rescanned")
	}

	if upgradeMetadata {
		// upgradeMetadata needs all members to be ONLINE, so we run it after
		// the cluster has rejoined. A freshly rejoined instance may still be RECOVERING,
		// so we retry until all members are ONLINE.
		backoff := wait.Backoff{Steps: 12, Duration: 5 * time.Second, Factor: 1}
		err := retry.OnError(backoff, func(err error) bool {
			return strings.Contains(err.Error(), "requires all the cluster members to be ONLINE")
		}, func() error {
			return upgradeClusterMetadata(ctx, mysqlshVer)
		})
		if err != nil {
			log.Printf("WARNING: failed to upgrade InnoDB Cluster metadata: %v", err)
		} else {
			log.Printf("InnoDB Cluster metadata upgraded")
		}
	}

	return nil
}

// findLocalMember returns the member registered under "advertised:3306", else
// under "fqdn:3306".
func findLocalMember(topology map[string]innodbcluster.Member, advertised, fqdn string) (innodbcluster.Member, bool) {
	for _, host := range []string{advertised, fqdn} {
		key := fmt.Sprintf("%s:%d", host, 3306)
		if member, ok := topology[key]; ok {
			return member, true
		}
	}
	return innodbcluster.Member{}, false
}

var serverUUIDRegexp = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)

// instanceLabelQuery returns the query for the metadata label (the topology key
// in cluster status) of the instance with the given server UUID.
var localAddressRegexp = regexp.MustCompile(`^[a-zA-Z0-9._-]+:[0-9]+$`)

// persistLocalAddressQuery returns the statement that persists the Group
// Replication local address (host:port) on the local instance.
func persistLocalAddressQuery(address string) (string, error) {
	if !localAddressRegexp.MatchString(address) {
		return "", errors.Errorf("invalid group_replication_local_address value %q", address)
	}
	return fmt.Sprintf("SET PERSIST group_replication_local_address = '%s'", address), nil
}

func instanceLabelQuery(uuid string) (string, error) {
	if !serverUUIDRegexp.MatchString(uuid) {
		return "", errors.Errorf("invalid server uuid %q", uuid)
	}
	return fmt.Sprintf("SELECT instance_name FROM mysql_innodb_cluster_metadata.instances WHERE mysql_server_uuid = '%s'", uuid), nil
}

// findLocalMemberByUUID looks the local instance up in the cluster metadata by its server UUID.
func findLocalMemberByUUID(ctx context.Context, shell, localShell *mysqlsh, topology map[string]innodbcluster.Member) (innodbcluster.Member, bool) {
	result, err := localShell.runSQL(ctx, "SELECT @@server_uuid AS uuid")
	if err != nil || len(result.Rows) == 0 {
		log.Printf("WARNING: failed to get local server uuid: %v", err)
		return innodbcluster.Member{}, false
	}
	uuid, _ := result.Rows[0]["uuid"].(string)

	query, err := instanceLabelQuery(uuid)
	if err != nil {
		log.Printf("WARNING: %v", err)
		return innodbcluster.Member{}, false
	}

	result, err = shell.runSQL(ctx, query)
	if err != nil {
		log.Printf("WARNING: failed to look up instance %s in metadata: %v", uuid, err)
		return innodbcluster.Member{}, false
	}
	if len(result.Rows) == 0 {
		return innodbcluster.Member{}, false
	}

	label, _ := result.Rows[0]["instance_name"].(string)
	member, ok := topology[label]
	if ok {
		log.Printf("Instance %s found in metadata as %s", uuid, label)
	}
	return member, ok
}

func getSQLRunners(primary, replica string) (primarySQLRunner *sqlRunner, replicaSQLRunner *sqlRunner, err error) {
	operatorPass, err := utils.GetSecret(apiv1.UserOperator)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "get %s password", apiv1.UserOperator)
	}
	// member.Address is "host:port" (matching the Topology key format).
	// Strip the port before handing to DBParams, which appends its own.
	primaryHost, _, err := net.SplitHostPort(primary)
	if err != nil {
		primaryHost = primary
	}
	primaryParams := database.DBParams{User: apiv1.UserOperator, Pass: operatorPass, Host: primaryHost}
	primaryDB, err := sql.Open("mysql", primaryParams.DSN())
	if err != nil {
		return nil, nil, errors.Wrap(err, "open primary DB")
	}
	localParams := database.DBParams{User: apiv1.UserOperator, Pass: operatorPass, Host: replica}
	localDB, err := sql.Open("mysql", localParams.DSN())
	if err != nil {
		if closeErr := primaryDB.Close(); closeErr != nil {
			log.Printf("Failed to close primary DB: %v", closeErr)
		}
		return nil, nil, errors.Wrap(err, "open local DB")
	}

	return &sqlRunner{db: primaryDB}, &sqlRunner{db: localDB}, nil
}

func errNeedsMetadataUpgrade(err error) bool {
	return strings.Contains(err.Error(), "Metadata version is not compatible")
}

// clusterReachable reports whether any of the peers is a member of a running
// InnoDB cluster.
func clusterReachable(ctx context.Context, version *v.Version) (bool, error) {
	peers, err := utils.Lookup(os.Getenv("SERVICE_NAME"))
	if err != nil {
		return false, errors.Wrap(err, "lookup")
	}

	if _, err := connectToCluster(ctx, peers, version); err != nil {
		log.Printf("Failed to connect to the cluster: %v", err)
		return false, nil
	}

	return true, nil
}

// upgradeClusterMetadata runs dba.upgradeMetadata() against the cluster primary,
// where the metadata is written. It is a no-op if the metadata is already up to
// date.
func upgradeClusterMetadata(ctx context.Context, version *v.Version) error {
	peers, err := utils.Lookup(os.Getenv("SERVICE_NAME"))
	if err != nil {
		return errors.Wrap(err, "lookup")
	}

	shell, err := connectToCluster(ctx, peers, version)
	if err != nil {
		return errors.Wrap(err, "connect to cluster")
	}

	status, err := shell.clusterStatus(ctx)
	if err != nil {
		return errors.Wrap(err, "get cluster status")
	}

	if status.DefaultReplicaSet.Primary == "" {
		return errors.New("cluster has no primary")
	}

	primary, err := newShell(status.DefaultReplicaSet.Primary, version)
	if err != nil {
		return errors.Wrap(err, "new shell for primary")
	}

	return primary.upgradeMetadata(ctx)
}
