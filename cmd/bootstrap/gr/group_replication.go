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
	"strconv"
	"strings"

	"github.com/go-ini/ini"
	_ "github.com/go-sql-driver/mysql"
	v "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
	"github.com/sjmudd/stopwatch"
	"k8s.io/apimachinery/pkg/util/sets"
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
	errRestartToClearGroupName           = errors.New("restart to clear persisted group_replication_group_name")
	errEmptyGTIDSet                      = errors.New("The target instance has an empty GTID set so it cannot be safely rejoined to the cluster. Please remove it and add it back to the cluster.")
	errInstanceMissingPurgedTransactions = errors.New("The instance is missing transactions that were purged from all cluster members.")
)

// mysqlsh 26.10 configureInstance requires metadata 2.4.0 and rejects any older
// installed schema. Missing metadata is allowed. Older shells still accept 2.2.0.
func metadataTooOldForShell(shellVer, metadataVer *v.Version) bool {
	if shellVer == nil || metadataVer == nil {
		return false
	}
	if shellVer.Compare(v.Must(v.NewVersion("26.10.0"))) < 0 {
		return false
	}
	return metadataVer.Compare(v.Must(v.NewVersion("2.4.0"))) < 0
}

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

// runSQLScript runs statements in one mysqlsh session. runSQL starts a new
// process per call, so session settings such as sql_log_bin would not apply
// to a following statement.
func (m *mysqlsh) runSQLScript(ctx context.Context, script string) error {
	var stdoutb, stderrb bytes.Buffer

	args := []string{"--uri", m.getURI(), "--sql", "--quiet-start", "2", "-e", script}
	c := exec.CommandContext(ctx, "mysqlsh", args...)
	c.Stdout = &stdoutb
	c.Stderr = &stderrb
	if err := c.Run(); err != nil {
		return errors.Wrapf(err, "run sql script, stdout: %s, stderr: %s", stdoutb.String(), stderrb.String())
	}
	return nil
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

// upgradeMetadata runs dba.upgradeMetadata() against an online cluster member.
// mysqlsh 26.10+ rejects configureInstance when installed metadata is older
// than the shell (for example 2.2.0 from a backup vs required 2.4.0).
func (m *mysqlsh) upgradeMetadata(ctx context.Context) error {
	if _, _, err := m.run(ctx, "dba.upgradeMetadata()"); err != nil {
		return errors.Wrap(err, "upgrade metadata")
	}
	return nil
}

func (m *mysqlsh) discardForeignMetadata(ctx context.Context) (bool, error) {
	present, err := m.metadataPresent(ctx)
	if err != nil || !present {
		return false, err
	}
	member, err := m.recordedInMetadata(ctx)
	if err != nil || member {
		return false, err
	}

	log.Printf("Local server_uuid is not in mysql_innodb_cluster_metadata.instances; dropping stale metadata")
	if _, err := m.runSQL(ctx, "SET GLOBAL super_read_only = OFF"); err != nil {
		return false, errors.Wrap(err, "disable super_read_only")
	}
	if _, err := m.runSQL(ctx, "SET GLOBAL read_only = OFF"); err != nil {
		return false, errors.Wrap(err, "disable read_only")
	}
	// A cloned member can already be in the group when the startup probe runs
	// again. STOP first, and do not write the DROP to the binary log: that
	// statement replicates and deletes the primary's metadata.
	if _, err := m.runSQL(ctx, "STOP GROUP_REPLICATION"); err != nil {
		log.Printf("WARNING: stop group replication before dropping metadata: %v", err)
	}
	// sql_log_bin is session scoped, so the DROP must run in this same script.
	// A separate mysqlsh process would binlog it and replicate the drop.
	if err := m.runSQLScript(ctx, "SET SESSION sql_log_bin = 0; DROP DATABASE IF EXISTS mysql_innodb_cluster_metadata; RESET PERSIST IF EXISTS group_replication_group_name"); err != nil {
		return false, errors.Wrap(err, "drop metadata schema without binary logging")
	}
	configured, err := isGRConfigured(ctx, m)
	if err != nil {
		return false, err
	}
	if configured {
		return false, errRestartToClearGroupName
	}
	return true, nil
}

func (m *mysqlsh) forgetPersistedGroupName(ctx context.Context) error {
	if _, err := m.runSQL(ctx, "RESET PERSIST IF EXISTS group_replication_group_name"); err != nil {
		return errors.Wrap(err, "reset persisted group_replication_group_name")
	}
	return nil
}

func podOrdinal(host string) (int, bool) {
	name := host
	if before, _, ok := strings.Cut(host, "."); ok {
		name = before
	}
	i := strings.LastIndex(name, "-")
	if i < 0 || i == len(name)-1 {
		return 0, false
	}
	n, err := strconv.Atoi(name[i+1:])
	if err != nil {
		return 0, false
	}
	return n, true
}

// isLowestOrdinal reports whether host should create the cluster. After a
// restore every pod can see the others, and only mysql-0 still has the data.
func isLowestOrdinal(host string, peers sets.Set[string]) bool {
	local, ok := podOrdinal(host)
	if !ok {
		return false
	}
	for _, peer := range peers.UnsortedList() {
		n, ok := podOrdinal(peer)
		if ok && n < local {
			return false
		}
	}
	return true
}

func metadataAbsent(ctx context.Context, shell *mysqlsh) (bool, error) {
	present, err := shell.metadataPresent(ctx)
	if err != nil {
		return false, err
	}
	return !present, nil
}

func createInnoDBCluster(ctx context.Context, localShell *mysqlsh, myCnf *ini.Section) error {
	createOpts, err := getCreateClusterOpts(myCnf)
	if err != nil {
		return errors.Wrap(err, "get createCluster options")
	}
	log.Printf("Creating InnoDB cluster: %s", localShell.clusterName)
	if err := localShell.createCluster(ctx, createOpts); err != nil {
		if errors.Is(err, errRebootClusterFromCompleteOutage) {
			return errors.Wrap(err, "create cluster without metadata")
		}
		return err
	}
	return nil
}

func (m *mysqlsh) countGreaterThanZero(ctx context.Context, query, what string) (bool, error) {
	result, err := m.runSQL(ctx, query)
	if err != nil {
		return false, errors.Wrap(err, what)
	}
	if len(result.Rows) != 1 {
		return false, errors.Errorf("unexpected %s output: %+v", what, result)
	}
	n, err := sqlCount(result.Rows[0]["cnt"])
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (m *mysqlsh) metadataPresent(ctx context.Context) (bool, error) {
	return m.countGreaterThanZero(ctx,
		"SELECT COUNT(*) AS cnt FROM information_schema.schemata WHERE schema_name = 'mysql_innodb_cluster_metadata'",
		"check metadata schema")
}

func (m *mysqlsh) installedMetadataVersion(ctx context.Context) (*v.Version, error) {
	result, err := m.runSQL(ctx, "SELECT major, minor, patch FROM mysql_innodb_cluster_metadata.schema_version")
	if err != nil {
		return nil, errors.Wrap(err, "read metadata schema version")
	}
	if len(result.Rows) == 0 {
		return nil, nil
	}
	major, err := sqlCount(result.Rows[0]["major"])
	if err != nil {
		return nil, err
	}
	minor, err := sqlCount(result.Rows[0]["minor"])
	if err != nil {
		return nil, err
	}
	patch, err := sqlCount(result.Rows[0]["patch"])
	if err != nil {
		return nil, err
	}
	ver, err := v.NewVersion(fmt.Sprintf("%d.%d.%d", major, minor, patch))
	if err != nil {
		return nil, errors.Wrap(err, "parse metadata schema version")
	}
	return ver, nil
}

func (m *mysqlsh) recordedInMetadata(ctx context.Context) (bool, error) {
	present, err := m.metadataPresent(ctx)
	if err != nil || !present {
		return false, err
	}
	return m.countGreaterThanZero(ctx,
		"SELECT COUNT(*) AS cnt FROM mysql_innodb_cluster_metadata.instances WHERE mysql_server_uuid = @@server_uuid",
		"check metadata membership")
}

func sqlCount(v any) (int64, error) {
	switch n := v.(type) {
	case float64:
		return int64(n), nil
	case int64:
		return n, nil
	case json.Number:
		return n.Int64()
	case string:
		var parsed int64
		_, err := fmt.Sscan(n, &parsed)
		return parsed, err
	default:
		return 0, errors.Errorf("unexpected count type %T", v)
	}
}

func (m *mysqlsh) createCluster(ctx context.Context, opts *createClusterOpts) error {
	_, stderr, err := m.run(ctx, fmt.Sprintf("dba.createCluster('%s', %s)", m.clusterName, opts))
	if err != nil {
		if strings.Contains(stderr.String(), "dba.rebootClusterFromCompleteOutage") {
			return errRebootClusterFromCompleteOutage
		}
		return errors.Wrap(err, "create InnoDB cluster")
	}

	return nil
}

func (m *mysqlsh) addInstance(ctx context.Context, instanceDef string, method innodbcluster.RecoveryMethod) error {
	var cmd string

	if m.compareVersionWith("8.4") >= 0 {
		cmd = fmt.Sprintf(
			"dba.getCluster('%s').addInstance('%s', {'recoveryMethod': '%s', 'recoveryProgress': 1})",
			m.clusterName,
			instanceDef,
			method,
		)
	} else {
		cmd = fmt.Sprintf(
			"dba.getCluster('%s').addInstance('%s', {'recoveryMethod': '%s', 'waitRecovery': 2})",
			m.clusterName,
			instanceDef,
			method,
		)
	}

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

	peers, err := utils.Lookup(os.Getenv("SERVICE_NAME"))
	if err != nil {
		return errors.Wrap(err, "lookup")
	}
	log.Printf("peers: %v", sets.List(peers))

	// A restored datadir keeps the donor's metadata but gets a new server_uuid.
	// Drop that schema only on the pod that will create the cluster. A cloned
	// member has the same mismatch until it catches up, and dropping there
	// replicates to the primary.
	dropped := false
	joiningExisting := false
	present, err := localShell.metadataPresent(ctx)
	if err != nil {
		return err
	}
	if present {
		member, err := localShell.recordedInMetadata(ctx)
		if err != nil {
			return err
		}
		if !member {
			others := peers.Clone()
			others.Delete(localShell.host)
			if peer, err := connectToCluster(ctx, others, mysqlshVer); err == nil {
				log.Printf("Local server_uuid is not in metadata, but %s already has a cluster; keeping the schema", peer.host)
				joiningExisting = true
			} else if !shouldDropForeignMetadata(false, isLowestOrdinal(localShell.host, peers)) {
				log.Printf("Local server_uuid is not in metadata; waiting for the lowest ordinal to create the cluster")
				os.Exit(1)
			} else {
				dropped, err = localShell.discardForeignMetadata(ctx)
				if errors.Is(err, errRestartToClearGroupName) {
					log.Printf("%v", err)
					os.Exit(1)
				}
				if err != nil {
					return errors.Wrap(err, "drop stale InnoDB Cluster metadata")
				}
			}
		}
	}

	metadataUpgradePending := false
	if !dropped && !joiningExisting {
		present, err := localShell.metadataPresent(ctx)
		if err != nil {
			return err
		}
		if present {
			mdVer, err := localShell.installedMetadataVersion(ctx)
			if err != nil {
				return err
			}
			if metadataTooOldForShell(mysqlshVer, mdVer) {
				log.Printf("Installed InnoDB Cluster metadata %s is older than mysqlsh %s supports; skipping configureInstance", mdVer, mysqlshVer)
				metadataUpgradePending = true
			}
		}
	}
	if !metadataUpgradePending && !joiningExisting {
		if err := localShell.configureInstance(ctx, configureOpts); err != nil {
			return err
		}
		log.Printf("Instance (%s) configured to join to the InnoDB cluster", localShell.host)
	}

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

				log.Printf("Manual bootstrap mode: skipping cluster creation")
				return nil
			}

			member, err := localShell.recordedInMetadata(ctx)
			if err != nil {
				return err
			}
			if member {
				log.Printf("Instance is already recorded in InnoDB Cluster metadata; rebooting instead of creating a cluster")
				if err := handleFullClusterCrash(ctx, mysqlshVer); err != nil {
					return errors.Wrap(err, "handle full cluster crash")
				}
				os.Exit(1)
			}

			createOpts, err := getCreateClusterOpts(myCnf)
			if err != nil {
				return errors.Wrap(err, "get createCluster options")
			}

			log.Printf("Creating InnoDB cluster: %s", localShell.clusterName)
			err = localShell.createCluster(ctx, createOpts)
			if err != nil {
				if errors.Is(err, errRebootClusterFromCompleteOutage) {
					absent, absentErr := metadataAbsent(ctx, localShell)
					if absentErr != nil {
						return absentErr
					}
					if absent {
						return errors.Wrap(err, "create cluster without metadata")
					}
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
		} else if absent, err := metadataAbsent(ctx, localShell); err != nil {
			return err
		} else if absent {
			// Restore drops the donor schema and gives this pod a new server_uuid.
			// rebootClusterFromCompleteOutage cannot run without that schema.
			// mysql-0 still has the data; the other pods wait and join.
			if !isLowestOrdinal(localShell.host, peers) {
				log.Printf("No InnoDB Cluster metadata; waiting for the lowest ordinal to create the cluster")
				os.Exit(1)
			}
			log.Printf("No InnoDB Cluster metadata; creating a cluster instead of rebooting")
			if err := createInnoDBCluster(ctx, localShell, myCnf); err != nil {
				return err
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

	member, ok := status.DefaultReplicaSet.Topology[fmt.Sprintf("%s:%d", localShell.host, 3306)]
	if !ok {
		recoveryMethod, err := getRecoveryMethod(ctx, primary, localShell.host)
		if err != nil {
			return errors.Wrap(err, "get recovery method")
		}

		log.Printf("Adding instance (%s) to InnoDB cluster using %s recovery", localShell.host, recoveryMethod)

		if err := shell.addInstance(ctx, localShell.getURI(), recoveryMethod); err != nil {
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

	if metadataUpgradePending {
		log.Printf("Upgrading InnoDB Cluster metadata on %s", shell.host)
		if err := shell.upgradeMetadata(ctx); err != nil {
			// Not fatal. rejoin and reboot still accept metadata >= 2.0.0.
			log.Printf("WARNING: failed to upgrade InnoDB Cluster metadata: %v", err)
		}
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

	return nil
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

// shouldDropForeignMetadata reports whether this pod should delete a schema
// whose instances table does not contain the local server_uuid. That schema is
// the donor copy after restore. After clone recovery the same check is true
// until the primary's metadata insert is applied, but another peer already has
// the cluster, so the copy must be kept.
func shouldDropForeignMetadata(otherPeerHasCluster, lowestOrdinal bool) bool {
	return !otherPeerHasCluster && lowestOrdinal
}
