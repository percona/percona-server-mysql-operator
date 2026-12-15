package gr

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/go-ini/ini"
	"github.com/percona/percona-server-mysql-operator/pkg/config"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/pkg/errors"
)

// readMyCnf returns the [mysqld] section of the first path that exists, given
// in priority order, or nil when none do.
func readMyCnf(paths ...string) (*ini.Section, error) {
	for _, path := range paths {
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, errors.Wrapf(err, "open %s", path)
		}
		defer f.Close() //nolint

		section, err := config.ParseSection(f, "mysqld")
		if err != nil {
			return nil, errors.Wrapf(err, "failed to parse %s", path)
		}
		return section, nil
	}
	return nil, nil
}

// these are options that mysql-shell overwrites
// without taking my.cnf into consideration
type createClusterOpts struct {
	force              bool
	multiPrimary       bool
	paxosSingleLeader  bool
	communicationStack string
	// localAddress is set only when report_host is not the pod's internal
	// name, so Group Replication traffic keeps using the internal name.
	// Group Replication refuses a localAddress that isn't a local IP, such as
	// a LoadBalancer address.
	localAddress string
}

func (o *createClusterOpts) String() string {
	localAddress := ""
	if o.localAddress != "" {
		localAddress = fmt.Sprintf(`, "localAddress": "%s"`, o.localAddress)
	}

	return fmt.Sprintf(
		`{"force": %s, "multiPrimary": %s, "paxosSingleLeader": %s, "communicationStack": "%s"%s}`,
		strconv.FormatBool(o.force), strconv.FormatBool(o.multiPrimary),
		strconv.FormatBool(o.paxosSingleLeader), o.communicationStack, localAddress,
	)
}

// grLocalAddress returns the Group Replication local address for host. The
// MYSQL communication stack uses the server port, XCOM its own port.
func grLocalAddress(host, communicationStack string) string {
	if strings.EqualFold(communicationStack, "XCOM") {
		return fmt.Sprintf("%s:%d", host, mysql.DefaultGRPort)
	}
	return fmt.Sprintf("%s:%d", host, mysql.DefaultPort)
}

type configureInstanceOpts struct {
	applierWorkerThreads int32
}

func (o *configureInstanceOpts) String() string {
	return fmt.Sprintf(`{"applierWorkerThreads": %d}`, o.applierWorkerThreads)
}

func setMultiPrimary(opts *createClusterOpts, myCnf *ini.Section) error {
	option := "group_replication_single_primary_mode"

	value, err := config.GetKeyValue(myCnf, option)
	if err != nil {
		return errors.Wrapf(err, "get %s", option)
	}

	switch strings.ToUpper(value) {
	case "OFF", "FALSE", "0":
		opts.force = true
		opts.multiPrimary = true
	default:
		opts.multiPrimary = false
	}

	return nil
}

func setPaxosSingleLeader(opts *createClusterOpts, myCnf *ini.Section) error {
	option := "group_replication_paxos_single_leader"

	value, err := config.GetKeyValue(myCnf, option)
	if err != nil {
		return errors.Wrapf(err, "get %s", option)
	}

	switch strings.ToUpper(value) {
	case "", "ON", "TRUE", "1":
		opts.paxosSingleLeader = true
	default:
		opts.paxosSingleLeader = false
	}

	return nil
}

func setCommunicationStack(opts *createClusterOpts, myCnf *ini.Section) error {
	option := "group_replication_communication_stack"

	value, err := config.GetKeyValue(myCnf, option)
	if err != nil {
		return errors.Wrapf(err, "get %s", option)
	}

	switch {
	case value != "":
		opts.communicationStack = value
	default:
		opts.communicationStack = "MYSQL"
	}

	return nil
}

func getCreateClusterOpts(myCnf *ini.Section) (*createClusterOpts, error) {
	// defaults
	opts := &createClusterOpts{
		multiPrimary:       false,
		paxosSingleLeader:  true,
		communicationStack: "MYSQL",
	}

	if myCnf == nil {
		return opts, nil
	}

	if err := setMultiPrimary(opts, myCnf); err != nil {
		return opts, errors.Wrap(err, "multiPrimary")
	}

	if err := setPaxosSingleLeader(opts, myCnf); err != nil {
		return opts, errors.Wrap(err, "paxosSingleLeader")
	}

	if err := setCommunicationStack(opts, myCnf); err != nil {
		return opts, errors.Wrap(err, "communicationStack")
	}

	return opts, nil
}

func setApplierWorkThreads(opts *configureInstanceOpts, myCnf *ini.Section) error {
	option := "replica_parallel_workers"

	value, err := config.GetKeyValue(myCnf, option)
	if err != nil {
		return errors.Wrapf(err, "get %s", option)
	}

	value = strings.TrimSpace(value)
	if value == "" {
		// keep defaults
		return nil
	}

	workers, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return errors.Wrapf(err, "parse value %q", value)
	}

	opts.applierWorkerThreads = int32(workers)

	return nil
}

func getConfigureInstanceOpts(myCnf *ini.Section) (*configureInstanceOpts, error) {
	opts := &configureInstanceOpts{
		applierWorkerThreads: 4,
	}

	if myCnf == nil {
		return opts, nil
	}

	if err := setApplierWorkThreads(opts, myCnf); err != nil {
		return opts, errors.Wrap(err, "applierWorkerThreads")
	}

	return opts, nil
}
