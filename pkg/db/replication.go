package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"net"
	"regexp"
	"strings"

	"github.com/gocarina/gocsv"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
	"github.com/percona/percona-server-mysql-operator/pkg/innodbcluster"
	defs "github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

const defaultChannelName = ""

// dns1123Hostname matches RFC-1123 hostnames
var dns1123Hostname = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*$`)

type ReplicationStatus int8

const (
	ReplicationStatusActive ReplicationStatus = iota
	ReplicationStatusError
	ReplicationStatusNotInitiated
	ReplicationStatusStopped
)

type MemberState string

const (
	MemberStateOnline     MemberState = "ONLINE"
	MemberStateOffline    MemberState = "OFFLINE"
	MemberStateError      MemberState = "ERROR"
	MemberStateRecovering MemberState = "RECOVERING"
)

type ReplicationDBManager struct {
	db *db
}

func NewReplicationManager(pod *corev1.Pod, cliCmd clientcmd.Client, user apiv1.SystemUser, pass, host string) *ReplicationDBManager {
	return &ReplicationDBManager{db: newDB(pod, cliCmd, user, pass, host)}
}

func (m *ReplicationDBManager) query(ctx context.Context, query string, out any) error {
	var errb, outb bytes.Buffer
	err := m.db.exec(ctx, query, &outb, &errb)
	if err != nil {
		return err
	}

	if !strings.Contains(errb.String(), "ERROR") && outb.Len() == 0 {
		return sql.ErrNoRows
	}

	r := csv.NewReader(bytes.NewReader(outb.Bytes()))
	r.Comma = '\t'

	if err = gocsv.UnmarshalCSV(r, out); err != nil {
		return err
	}

	return nil
}

func (m *ReplicationDBManager) ChangeReplicationSource(ctx context.Context, host, replicaPass string, port int32, sourceRetryCount, sourceConnectRetry uint32) error {
	if sourceRetryCount == 0 {
		sourceRetryCount = defs.DefaultAsyncSourceRetryCount
	}
	if sourceConnectRetry == 0 {
		sourceConnectRetry = defs.DefaultAsyncSourceConnectRetry
	}

	var errb, outb bytes.Buffer
	q := fmt.Sprintf(`
		CHANGE REPLICATION SOURCE TO
			SOURCE_USER='%s',
			SOURCE_PASSWORD='%s',
			SOURCE_HOST='%s',
			SOURCE_PORT=%d,
			SOURCE_SSL=1,
			SOURCE_CONNECTION_AUTO_FAILOVER=1,
			SOURCE_AUTO_POSITION=1,
			SOURCE_RETRY_COUNT=%d,
			SOURCE_CONNECT_RETRY=%d
		`, apiv1.UserReplication, replicaPass, host, port, sourceRetryCount, sourceConnectRetry)
	err := m.db.exec(ctx, q, &outb, &errb)
	if err != nil {
		return errors.Wrap(err, "exec CHANGE REPLICATION SOURCE TO")
	}

	return nil
}

// ExecutedGTIDSet returns the GTIDs executed on this instance.
func (m *ReplicationDBManager) ExecutedGTIDSet(ctx context.Context) (string, error) {
	var out, stderr bytes.Buffer
	const query = "SELECT @@GLOBAL.gtid_executed"
	// --raw preserves newlines between UUIDs instead of escaping them as \n.
	if err := m.db.execWithArgs(ctx, query, &out, &stderr, "--skip-column-names", "--raw"); err != nil {
		return "", err
	}
	if out.Len() == 0 {
		return "", sql.ErrNoRows
	}
	return strings.TrimSpace(out.String()), nil
}

// ExecutedGTIDSetEquals compares sets without waiting for replication or
// depending on UUID order. A hex literal safely carries the other pod's GTIDs.
func (m *ReplicationDBManager) ExecutedGTIDSetEquals(ctx context.Context, set string) (bool, error) {
	var out, stderr bytes.Buffer
	query := fmt.Sprintf("SET @ref = X'%x'; SELECT GTID_SUBSET(@ref, @@GLOBAL.gtid_executed) AND GTID_SUBSET(@@GLOBAL.gtid_executed, @ref)", set)
	if err := m.db.execValues(ctx, query, &out, &stderr); err != nil {
		return false, err
	}
	switch strings.TrimSpace(out.String()) {
	case "1":
		return true, nil
	case "0":
		return false, nil
	default:
		return false, errors.Errorf("unexpected GTID comparison result: %q", out.String())
	}
}

func (m *ReplicationDBManager) ReplicationStatus(ctx context.Context) (ReplicationStatus, string, error) {
	rows := []*struct {
		IoState  string `csv:"conn_state"`
		SqlState string `csv:"applier_state"`
		Host     string `csv:"host"`
	}{}

	q := fmt.Sprintf(`
        SELECT
	    connection_status.SERVICE_STATE as conn_state,
	    applier_status.SERVICE_STATE as applier_state,
            HOST as host
        FROM replication_connection_status connection_status
        JOIN replication_connection_configuration connection_configuration
            ON connection_status.channel_name = connection_configuration.channel_name
        JOIN replication_applier_status applier_status
            ON connection_status.channel_name = applier_status.channel_name
        WHERE connection_status.channel_name = '%s'
		`, defaultChannelName)
	err := m.query(ctx, q, &rows)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ReplicationStatusNotInitiated, "", nil
		}
		return ReplicationStatusError, "", errors.Wrap(err, "scan replication status")
	}

	if rows[0].IoState == "ON" && rows[0].SqlState == "ON" {
		return ReplicationStatusActive, rows[0].Host, nil
	}
	return ReplicationStatusStopped, rows[0].Host, nil
}

func (m *ReplicationDBManager) GetGroupReplicationPrimary(ctx context.Context) (string, error) {
	rows := []*struct {
		Host string `csv:"host"`
	}{}

	err := m.query(ctx, "SELECT MEMBER_HOST as host FROM replication_group_members WHERE MEMBER_ROLE='PRIMARY' AND MEMBER_STATE='ONLINE'", &rows)
	if err != nil {
		return "", errors.Wrap(err, "query primary member")
	}

	return rows[0].Host, nil
}

// TODO: finish implementation
func (m *ReplicationDBManager) GetGroupReplicationReplicas(ctx context.Context) ([]string, error) {
	rows := []*struct {
		Host string `csv:"host"`
	}{}

	err := m.query(ctx, "SELECT MEMBER_HOST as host FROM replication_group_members WHERE MEMBER_ROLE='SECONDARY' AND MEMBER_STATE='ONLINE'", &rows)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, errors.Wrap(err, "query replicas")
	}

	replicas := make([]string, 0)
	for _, row := range rows {
		replicas = append(replicas, row.Host)
	}

	return replicas, nil
}

func (m *ReplicationDBManager) GetMemberState(ctx context.Context, host string) (MemberState, error) {
	// the host may be pod FQDN or an IP address v4 or v6
	if !dns1123Hostname.MatchString(host) && net.ParseIP(host) == nil {
		return MemberStateError, errors.Errorf("invalid host %q", host)
	}
	rows := []*struct {
		State MemberState `csv:"state"`
	}{}
	q := fmt.Sprintf(`SELECT MEMBER_STATE as state FROM replication_group_members WHERE MEMBER_HOST='%s'`, host)
	err := m.query(ctx, q, &rows)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return MemberStateOffline, nil
		}
		return MemberStateError, errors.Wrap(err, "query member state")
	}
	if len(rows) == 0 {
		return MemberStateOffline, nil
	}

	return rows[0].State, nil
}

func (m *ReplicationDBManager) GetGroupReplicationMembers(ctx context.Context) ([]innodbcluster.Member, error) {
	rows := []*struct {
		Member string `csv:"member"`
		State  string `csv:"state"`
	}{}

	err := m.query(ctx, "SELECT MEMBER_HOST as member, MEMBER_STATE as state FROM replication_group_members", &rows)
	if err != nil {
		return nil, errors.Wrap(err, "query members")
	}

	members := make([]innodbcluster.Member, 0)
	for _, row := range rows {
		state := innodbcluster.MemberState(row.State)
		members = append(members, innodbcluster.Member{Address: row.Member, MemberState: state})
	}

	return members, nil
}

// CheckIfClusterMetadataDBExists reports whether the InnoDB cluster metadata
// schema is present.
func (m *ReplicationDBManager) CheckIfClusterMetadataDBExists(ctx context.Context) (bool, error) {
	rows := []*struct {
		DB string `csv:"db"`
	}{}
	err := m.query(ctx, "SELECT SCHEMA_NAME AS db FROM INFORMATION_SCHEMA.SCHEMATA WHERE SCHEMA_NAME = 'mysql_innodb_cluster_metadata'", &rows)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return len(rows) > 0, nil
}

func (m *ReplicationDBManager) StopReplication(ctx context.Context) error {
	var errb, outb bytes.Buffer
	err := m.db.exec(ctx, "STOP REPLICA", &outb, &errb)
	if err != nil {
		return errors.Wrap(err, "exec STOP REPLICA")
	}
	return nil
}

func (m *ReplicationDBManager) ResetReplication(ctx context.Context) error {
	var errb, outb bytes.Buffer
	err := m.db.exec(ctx, "RESET REPLICA ALL", &outb, &errb)
	if err != nil {
		return errors.Wrap(err, "exec RESET REPLICA ALL")
	}
	return nil
}

// ResetGroupReplicationPersistedVars removes every group_replication_* system
// variable persisted in mysqld-auto.cnf.
func (m *ReplicationDBManager) ResetGroupReplicationPersistedVars(ctx context.Context) error {
	rows := []*struct {
		Name string `csv:"name"`
	}{}

	err := m.query(ctx, "SELECT VARIABLE_NAME as name FROM performance_schema.persisted_variables WHERE VARIABLE_NAME LIKE 'group_replication_%'", &rows)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return errors.Wrap(err, "query persisted group replication variables")
	}

	for _, row := range rows {
		var errb, outb bytes.Buffer
		// Variable names come from performance_schema and are valid identifiers.
		if err := m.db.exec(ctx, fmt.Sprintf("RESET PERSIST IF EXISTS %s", row.Name), &outb, &errb); err != nil {
			return errors.Wrapf(err, "exec RESET PERSIST IF EXISTS %s", row.Name)
		}
	}

	return nil
}

// GTIDState returns the executed GTIDs of a server, the hosts of all its
// replication channels, including stopped or named ones, comma-separated
// (empty for a server without channels), and whether it accepts writes.
func (m *ReplicationDBManager) GTIDState(ctx context.Context) (executed, sources string, writable bool, err error) {
	const query = `SELECT @@hostname, @@global.gtid_executed,
		IFNULL((SELECT GROUP_CONCAT(HOST ORDER BY HOST) FROM replication_connection_configuration), ''),
		NOT (@@global.read_only AND @@global.super_read_only)`

	// --raw preserves the newlines between GTID sources.
	var out, stderr bytes.Buffer
	if err := m.db.execWithArgs(ctx, query, &out, &stderr, "--skip-column-names", "--raw"); err != nil {
		return "", "", false, err
	}
	cols := strings.Split(strings.TrimSpace(out.String()), "\t")
	if len(cols) != 4 || cols[0] != m.db.pod.Name {
		return "", "", false, errors.Errorf("unexpected GTID response for %s", m.db.pod.Name)
	}
	return strings.TrimSpace(cols[1]), strings.TrimSpace(cols[2]), cols[3] == "1", nil
}
