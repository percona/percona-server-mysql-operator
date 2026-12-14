package mysqlsh

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/pkg/errors"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
	"github.com/percona/percona-server-mysql-operator/pkg/clusterset"
	"github.com/percona/percona-server-mysql-operator/pkg/innodbcluster"
	"github.com/percona/percona-server-mysql-operator/pkg/mysqlsh/scripts"
	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

var sensitiveRegexp = regexp.MustCompile(":.*@")

func URI(user, password, host string) string {
	return fmt.Sprintf("%s:%s@%s", user, url.QueryEscape(password), host)
}

type MysqlshExec struct {
	pod           *corev1.Pod
	containerName string
	client        clientcmd.Client
	uri           string
	stdout        io.Writer
	stderr        io.Writer
}

type ExecOptions struct {
	Pod           *corev1.Pod
	ContainerName string
	Client        clientcmd.Client
	Stdout        io.Writer
	Stderr        io.Writer
}

func (o *ExecOptions) Defaults() {
	if o.Stdout == nil {
		o.Stdout = &bytes.Buffer{}
	}
	if o.Stderr == nil {
		o.Stderr = &bytes.Buffer{}
	}
}

func (o *ExecOptions) Validate() error {
	if o.Pod == nil {
		return errors.New("pod is required")
	}
	if o.ContainerName == "" {
		return errors.New("container name is required")
	}
	if o.Client == nil {
		return errors.New("client is required")
	}
	return nil
}

func NewWithExec(uri string, opts *ExecOptions) (*MysqlshExec, error) {
	opts.Defaults()
	if err := opts.Validate(); err != nil {
		return nil, errors.Wrap(err, "validate options")
	}

	return &MysqlshExec{
		client:        opts.Client,
		pod:           opts.Pod,
		uri:           uri,
		containerName: opts.ContainerName,
		stdout:        opts.Stdout,
		stderr:        opts.Stderr,
	}, nil
}

func (m *MysqlshExec) runWithExec(ctx context.Context, cmd string) error {
	var outb, errb bytes.Buffer
	stdout := util.NewSensitiveWriter(io.MultiWriter(m.stdout, &outb), sensitiveRegexp)
	stderr := util.NewSensitiveWriter(io.MultiWriter(m.stderr, &errb), sensitiveRegexp)

	c := []string{"mysqlsh", "--js", "--no-wizard", "--uri", m.uri, "-e", cmd}
	err := m.client.Exec(ctx, m.pod, m.containerName, c, nil, stdout, stderr, false)
	if err != nil {
		return errors.Wrapf(err, "stdout: %s, stderr: %s", outb.String(), errb.String())
	}

	return nil
}

func (m *MysqlshExec) RemoveInstanceWithExec(ctx context.Context, clusterName, instance string) error {
	cmd := fmt.Sprintf("dba.getCluster('%s').removeInstance('%s', {'force': true})", clusterName, instance)

	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "remove instance")
	}

	return nil
}

func (m *MysqlshExec) DissolveWithExec(ctx context.Context) error {
	cmd := "dba.getCluster().dissolve({'force': true})"

	if err := m.runWithExec(ctx, cmd); err != nil {
		// The cluster is already dissolved and the instance is now standalone.
		if strings.Contains(err.Error(), "not available through a session to a standalone instance") {
			return nil
		}
		return errors.Wrap(err, "dissolve cluster")
	}

	return nil
}

func (m *MysqlshExec) DoesClusterExistWithExec(ctx context.Context, clusterName string) bool {
	log := logf.FromContext(ctx)

	cmd := fmt.Sprintf("dba.getCluster('%s').status()", clusterName)
	err := m.runWithExec(ctx, cmd)
	if err != nil {
		log.Error(err, "failed to get cluster status")
	}

	return err == nil
}

func (m *MysqlshExec) ClusterStatusWithExec(ctx context.Context) (innodbcluster.Status, error) {
	status := innodbcluster.Status{}

	stdoutBuffer := bytes.Buffer{}
	stderrBuffer := bytes.Buffer{}

	c := []string{"mysqlsh", "--result-format", "json", "--js", "--uri", m.uri, "--cluster", "--", "cluster", "status"}
	err := m.client.Exec(ctx, m.pod, m.containerName, c, nil, &stdoutBuffer, &stderrBuffer, false)
	if err != nil {
		sout := sensitiveRegexp.ReplaceAllString(stdoutBuffer.String(), ":*****@")
		serr := sensitiveRegexp.ReplaceAllString(stderrBuffer.String(), ":*****@")
		return status, errors.Wrapf(err, "stdout: %s, stderr: %s", sout, serr)
	}

	if err := json.Unmarshal(stdoutBuffer.Bytes(), &status); err != nil {
		return status, errors.Wrap(err, "unmarshal status")
	}

	return status, nil
}

func (m *MysqlshExec) RebootClusterFromCompleteOutageWithExec(ctx context.Context, clusterName string) error {
	cmd := fmt.Sprintf("dba.rebootClusterFromCompleteOutage('%s')", clusterName)

	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "reboot cluster from complete outage")
	}

	return nil
}

// UpgradeMetadataWithExec upgrades the InnoDB Cluster metadata to the version
// the mysql-shell in the pod supports. It is a no-op if the metadata is up to date.
func (m *MysqlshExec) UpgradeMetadataWithExec(ctx context.Context) error {
	if err := m.runWithExec(ctx, "dba.upgradeMetadata()"); err != nil {
		return errors.Wrap(err, "upgrade metadata")
	}

	return nil
}

func (m *MysqlshExec) SetPrimaryInstanceWithExec(ctx context.Context, clusterName, instance string) error {
	cmd := fmt.Sprintf("dba.getCluster('%s').setPrimaryInstance('%s')", clusterName, instance)

	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "set primary instance")
	}

	return nil
}

func (m *MysqlshExec) Rescan80WithExec(ctx context.Context, clusterName string) error {
	cmd := fmt.Sprintf(
		"dba.getCluster('%s').rescan({'addInstances': 'auto', 'removeInstances': 'auto', 'repairMetadata': true})",
		clusterName,
	)

	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "8.0: rescan cluster")
	}

	return nil
}

func (m *MysqlshExec) Rescan84WithExec(ctx context.Context, clusterName string) error {
	cmd := fmt.Sprintf(
		"dba.getCluster('%s').rescan({'addUnmanaged': true, 'removeObsolete': true, 'repairMetadata': true})",
		clusterName,
	)

	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "8.4: rescan cluster")
	}

	return nil
}

type CreateClusterSetOptions struct {
	SSLMode apiv1.ClusterSetSSLMode
}

func (o *CreateClusterSetOptions) Default() {
	if o.SSLMode == "" {
		o.SSLMode = apiv1.ClusterSetSSLModeAuto
	}
}

func (m *MysqlshExec) CreateClusterSetWithExec(ctx context.Context, name string, opts *CreateClusterSetOptions) error {
	if opts == nil {
		opts = &CreateClusterSetOptions{}
	}

	opts.Default()
	cmd := fmt.Sprintf(`
var cluster = dba.getCluster()
try {
	cluster.getClusterSet()
} catch (err) {
	cluster.createClusterSet('%s', {clusterSetReplicationSslMode: '%s'})
}
`, name, opts.SSLMode)
	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "create cluster set")
	}
	return nil
}

func (m *MysqlshExec) CreateReplicaClusterWithExec(
	ctx context.Context,
	clusterName, recoveryMethod, endpoint string, port int32) error {
	cmd := createReplicaClusterCmd(m.uri, endpoint, port, clusterName, recoveryMethod)
	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "create replica cluster")
	}
	return nil
}

// createReplicaClusterCmd builds the mysqlsh script that adds the instance at
// endpoint:port to the ClusterSet as a new replica cluster. uri is the
// session's URI; its credentials are reused to connect to the new instance.
func createReplicaClusterCmd(uri, endpoint string, port int32, clusterName, recoveryMethod string) string {
	target := fmt.Sprintf("%s:%d", endpoint, port)
	targetURI := target
	if i := strings.LastIndex(uri, "@"); i >= 0 {
		targetURI = uri[:i+1] + target
	}
	return scripts.NewCreateReplica(target, targetURI, clusterName, recoveryMethod)
}

func (m *MysqlshExec) RemoveReplicaClusterWithExec(ctx context.Context, clusterName string, force bool) error {
	cmd := fmt.Sprintf("dba.getCluster().getClusterSet().removeCluster('%s', {'force': %t})", clusterName, force)
	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "remove replica cluster")
	}
	return nil
}

func (m *MysqlshExec) SetPrimaryClusterWithExec(ctx context.Context, clusterName string) error {
	cmd := fmt.Sprintf("dba.getCluster().getClusterSet().setPrimaryCluster('%s')", clusterName)
	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "set primary cluster")
	}
	return nil
}

func (m *MysqlshExec) ForcePrimaryClusterWithExec(ctx context.Context, clusterName string) error {
	cmd := fmt.Sprintf("dba.getCluster().getClusterSet().forcePrimaryCluster('%s')", clusterName)
	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "force primary cluster")
	}
	return nil
}

func (m *MysqlshExec) RejoinClusterWithExec(ctx context.Context, clusterName string) error {
	cmd := fmt.Sprintf("dba.getCluster().getClusterSet().rejoinCluster('%s')", clusterName)
	if err := m.runWithExec(ctx, cmd); err != nil {
		return errors.Wrap(err, "rejoin cluster")
	}
	return nil
}

func (m *MysqlshExec) ClusterSetStatusWithExec(ctx context.Context) (clusterset.Status, error) {
	status := clusterset.Status{}

	stdoutBuffer := bytes.Buffer{}
	stderrBuffer := bytes.Buffer{}

	c := []string{"mysqlsh", "--result-format", "json", "--js", "--uri", m.uri, "-e", "print(JSON.stringify(dba.getCluster().getClusterSet().status({extended: 1})))"}
	err := m.client.Exec(ctx, m.pod, m.containerName, c, nil, &stdoutBuffer, &stderrBuffer, false)
	if err != nil {
		sout := sensitiveRegexp.ReplaceAllString(stdoutBuffer.String(), ":*****@")
		serr := sensitiveRegexp.ReplaceAllString(stderrBuffer.String(), ":*****@")
		return status, errors.Wrapf(err, "stdout: %s, stderr: %s", sout, serr)
	}

	if err := json.Unmarshal(stdoutBuffer.Bytes(), &status); err != nil {
		return status, errors.Wrap(err, "unmarshal status")
	}

	return status, nil
}

var (
	ErrEndpointUnreachable = errors.New("endpoint unreachable")
	ErrAccessDenied        = errors.New("access denied")
)

func (m *MysqlshExec) Ping(ctx context.Context) error {
	var outb, errb bytes.Buffer
	stdout := util.NewSensitiveWriter(io.MultiWriter(m.stdout, &outb), sensitiveRegexp)
	stderr := util.NewSensitiveWriter(io.MultiWriter(m.stderr, &errb), sensitiveRegexp)

	c := []string{"mysqlsh", "--sql", "--no-wizard", "--uri", m.uri, "-e", "SELECT 1"}
	if err := m.client.Exec(ctx, m.pod, m.containerName, c, nil, stdout, stderr, false); err != nil {
		if isEndpointUnreachable(err, outb.String(), errb.String()) {
			return ErrEndpointUnreachable
		}
		if isAccessDenied(err, outb.String(), errb.String()) {
			return ErrAccessDenied
		}
		return errors.Wrapf(err, "ping, stdout: %s, stderr: %s", outb.String(), errb.String())
	}
	return nil
}

func isAccessDenied(err error, stdout, stderr string) bool {
	msg := strings.ToLower(strings.Join([]string{err.Error(), stdout, stderr}, "\n"))
	accessDeniedMessages := []string{
		"MySQL Error 1045",
	}
	for _, text := range accessDeniedMessages {
		if strings.Contains(msg, strings.ToLower(text)) {
			return true
		}
	}
	return false
}

func isEndpointUnreachable(err error, stdout, stderr string) bool {
	msg := strings.ToLower(strings.Join([]string{err.Error(), stdout, stderr}, "\n"))
	unreachableMessages := []string{
		"mysql error (2002)",
		"mysql error (2003)",
		"mysql error (2005)",
		"can't connect to mysql server",
		"connection refused connecting to",
		"unknown mysql server host",
	}
	for _, text := range unreachableMessages {
		if strings.Contains(msg, text) {
			return true
		}
	}
	return false
}
