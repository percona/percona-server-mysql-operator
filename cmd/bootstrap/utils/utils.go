package utils

import (
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	state "github.com/percona/percona-server-mysql-operator/cmd/internal/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func GetFQDN(svcName string) (string, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return "", errors.Wrap(err, "get hostname")
	}

	namespace, err := k8s.DefaultAPINamespace()
	if err != nil {
		return "", errors.Wrap(err, "get namespace")
	}

	return fmt.Sprintf("%s.%s.%s", hostname, svcName, namespace), nil
}

// GetAdvertisedAddress returns the address this pod announces as report_host.
// When ADVERTISED_ADDRESS_DIR is set it is the trimmed content of
// $ADVERTISED_ADDRESS_DIR/$HOSTNAME, and a missing or empty file is an error;
// otherwise it is fqdn.
func GetAdvertisedAddress(fqdn string) (string, error) {
	dir := os.Getenv(naming.EnvMySQLAdvertisedAddressDir)
	if dir == "" {
		return fqdn, nil
	}

	hostname := os.Getenv("HOSTNAME")
	if hostname == "" {
		var err error
		hostname, err = os.Hostname()
		if err != nil {
			return "", errors.Wrap(err, "get hostname")
		}
	}

	path := filepath.Join(dir, hostname)
	content, err := os.ReadFile(path)
	if err != nil {
		return "", errors.Wrapf(err, "read advertised address from %s", path)
	}

	addr := strings.TrimSpace(string(content))
	if addr == "" {
		return "", errors.Errorf("advertised address in %s is empty", path)
	}

	return addr, nil
}

func GetReadTimeout() (uint32, error) {
	s, ok := os.LookupEnv(naming.EnvBootstrapReadTimeout)
	if !ok {
		return 0, nil
	}
	readTimeout, err := strconv.Atoi(s)
	if err != nil {
		return 0, errors.Wrap(err, "failed to parse BOOTSTRAP_READ_TIMEOUT")
	}
	if readTimeout < 0 {
		return 0, errors.New("BOOTSTRAP_READ_TIMEOUT should be a positive value")
	}

	return uint32(readTimeout), nil
}

func GetCloneTimeout() (uint32, error) {
	s, ok := os.LookupEnv(naming.EnvBootstrapCloneTimeout)
	if !ok {
		return 0, nil // Will use default from DBParams
	}
	cloneTimeout, err := strconv.Atoi(s)
	if err != nil {
		return 0, errors.Wrap(err, "failed to parse BOOTSTRAP_CLONE_TIMEOUT")
	}
	if cloneTimeout < 0 {
		return 0, errors.New("BOOTSTRAP_CLONE_TIMEOUT should be a positive value")
	}

	return uint32(cloneTimeout), nil
}

// GetCloneStallTimeout reads BOOTSTRAP_CLONE_STALL_TIMEOUT. The bool return
// reports whether the env is set at all: the operator sets it only from
// crVersion 1.3.0, so its presence is what switches on the progress watchdog.
// A value of 0 means "watchdog disabled" (clone runs with no progress check).
func GetCloneStallTimeout() (uint32, bool, error) {
	s, ok := os.LookupEnv(naming.EnvBootstrapCloneStallTimeout)
	if !ok {
		return 0, false, nil
	}
	stall, err := strconv.Atoi(s)
	if err != nil {
		return 0, true, errors.Wrap(err, "failed to parse BOOTSTRAP_CLONE_STALL_TIMEOUT")
	}
	if stall < 0 {
		return 0, true, errors.New("BOOTSTRAP_CLONE_STALL_TIMEOUT should be a non-negative value")
	}

	return uint32(stall), true, nil
}

func GetSourceRetryCount() (uint32, error) {
	s, ok := os.LookupEnv(naming.EnvAsyncSourceRetryCount)
	if !ok {
		return 0, nil
	}
	sourceRetryCount, err := strconv.Atoi(s)
	if err != nil {
		return 0, errors.Wrap(err, "failed to parse ASYNC_SOURCE_RETRY_COUNT")
	}
	if sourceRetryCount < 0 {
		return 0, errors.New("ASYNC_SOURCE_RETRY_COUNT should be a positive value")
	}

	return uint32(sourceRetryCount), nil
}

func GetSourceConnectRetry() (uint32, error) {
	s, ok := os.LookupEnv(naming.EnvAsyncSourceConnectRetry)
	if !ok {
		return 0, nil
	}
	sourceConnectRetry, err := strconv.Atoi(s)
	if err != nil {
		return 0, errors.Wrap(err, "failed to parse ASYNC_SOURCE_CONNECT_RETRY")
	}
	if sourceConnectRetry < 0 {
		return 0, errors.New("ASYNC_SOURCE_CONNECT_RETRY should be a positive value")
	}

	return uint32(sourceConnectRetry), nil
}

func GetSecret(username apiv1.SystemUser) (string, error) {
	if !username.IsKnown() {
		return "", errors.Errorf("unknown system user %q", string(username))
	}
	path := filepath.Join(naming.CredsMountPath, string(username))
	sBytes, err := os.ReadFile(path)
	if err != nil {
		return "", errors.Wrapf(err, "read %s", path)
	}

	return strings.TrimSpace(string(sBytes)), nil
}

func GetPodIP(hostname string) (string, error) {
	addrs, err := net.LookupHost(hostname)
	if err != nil {
		return "", errors.Wrapf(err, "lookup %s", hostname)
	}
	log.Println("lookup", hostname, addrs)

	return addrs[0], nil
}

func Lookup(svcName string) (sets.Set[string], error) {
	endpoints := sets.New[string]()
	_, srvRecords, err := net.LookupSRV("", "", svcName)
	if err != nil {
		return endpoints, err
	}
	for _, srvRecord := range srvRecords {
		// The SRV records have the pattern $HOSTNAME.$SERVICE.$.NAMESPACE.svc.$CLUSTER_DNS_SUFFIX
		// We only want $HOSTNAME.$SERVICE.$NAMESPACE because in the `selectDonor` function we
		// compare the list generated here with the output of the `getFQDN` function
		srv := strings.Split(srvRecord.Target, ".")
		ep := strings.Join(srv[:3], ".")
		endpoints.Insert(ep)
	}
	return endpoints, nil
}

const (
	noBootstrapFile      = "/var/lib/mysql/no-bootstrap"
	manualRecoveryFile   = "/var/lib/mysql/sleep-forever"
	fullClusterCrashFile = "/var/lib/mysql/full-cluster-crash"
)

var recoveryFiles = []string{
	noBootstrapFile,
	manualRecoveryFile,
	fullClusterCrashFile,
	naming.ClusterSetRecoveryFile,
}

func CheckClustersetRecovery() error {
	return checkClustersetRecovery(naming.ClusterSetRecoveryFile, recoveryFiles)
}

func checkClustersetRecovery(clusterSetRecoveryFile string, recoveryFiles []string) error {
	res, err := fileExists(clusterSetRecoveryFile)
	if err != nil {
		return errors.Wrap(err, "file exists")
	}

	if !res {
		return nil
	}

	for _, f := range recoveryFiles {
		if err := RemoveFileIfExists(f); err != nil {
			return errors.Wrap(err, "remove file")
		}
	}
	return nil
}

func ManualRecoveryRequested() (bool, string) {
	for _, rFile := range recoveryFiles {
		exists, err := fileExists(rFile)
		if err == nil && exists {
			return true, rFile
		}
	}

	return false, ""
}

func LockExists(lockName string) (bool, error) {
	return fileExists(fmt.Sprintf("/var/lib/mysql/%s.lock", lockName))
}

// RemoveFileIfExists removes file, and does nothing if it does not exist.
func RemoveFileIfExists(file string) error {
	err := os.Remove(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return errors.Wrapf(err, "remove %s", file)
}

// ReadFileIfExists returns the trimmed contents of file, or "" if it does not exist.
func ReadFileIfExists(file string) (string, error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", errors.Wrapf(err, "read %s", file)
	}

	return strings.TrimSpace(string(b)), nil
}

// WriteFileDurably writes data to file and returns once the contents and the
// directory entry are on disk. It is not atomic: a crash before it returns can
// leave the file empty or partially written.
func WriteFileDurably(file string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return errors.Wrapf(err, "open %s", file)
	}
	if _, err := f.Write(data); err != nil {
		f.Close() //nolint:errcheck
		return errors.Wrapf(err, "write %s", file)
	}
	if err := f.Sync(); err != nil {
		f.Close() //nolint:errcheck
		return errors.Wrapf(err, "sync %s", file)
	}
	if err := f.Close(); err != nil {
		return errors.Wrapf(err, "close %s", file)
	}

	// Syncing the file does not persist its name in a newly created entry.
	dir := filepath.Dir(file)
	d, err := os.Open(dir)
	if err != nil {
		return errors.Wrapf(err, "open %s", dir)
	}
	defer d.Close() //nolint:errcheck

	return errors.Wrapf(d.Sync(), "sync %s", dir)
}

func fileExists(name string) (bool, error) {
	_, err := os.Stat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, errors.Wrap(err, "os stat")
	}
	return true, nil
}

func WaitLockRemoval(lockName string) error {
	for {
		exists, err := LockExists(lockName)
		if err != nil {
			return err
		}
		time.Sleep(time.Second)
		if !exists {
			return nil
		}
	}
}

func WaitForMySQLReadyState() error {
	stateFilePath, ok := os.LookupEnv(naming.EnvMySQLStateFile)
	if !ok {
		return errors.New("env var MYSQL_STATE_FILE is required")
	}

	return waitForMySQLReadyState(stateFilePath, time.Second)
}

// waitForMySQLReadyState polls the state file until MySQL reports ready.
// A missing file means MySQL hasn't started yet, not an error: the entrypoint
// can wait before starting MySQL and the state monitor (for example, for the
// pod's advertised address), and this runs as the startup probe, which allows
// a single failure, so failing here would restart the container while it is
// still waiting.
func waitForMySQLReadyState(stateFilePath string, interval time.Duration) error {
	for {
		mysqlState, err := os.ReadFile(stateFilePath)
		if err != nil && !os.IsNotExist(err) {
			return errors.Wrap(err, "read mysql state")
		}
		if err == nil && string(mysqlState) == string(state.MySQLReady) {
			return nil
		}
		time.Sleep(interval)
	}
}

func createFile(name, content string) error {
	f, err := os.Create(name)
	if err != nil {
		return errors.Wrapf(err, "create %s", name)
	}

	_, err = f.WriteString(content)
	if err != nil {
		return errors.Wrapf(err, "write to %s", name)
	}

	return nil
}

func CreateFullClusterCrashFile(gtidExecuted string) error {
	return createFile(fullClusterCrashFile, gtidExecuted)
}
