package orchestrator

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
)

type orcResponse struct {
	Code    string `json:"Code"`
	Message string `json:"Message"`
	Details any    `json:"Details,omitempty"`
}

func (r *orcResponse) Error() error {
	if r.Code != "ERROR" {
		return nil
	}
	if strings.Contains(r.Message, "Unable to determine cluster name") {
		return ErrUnableToGetClusterName
	}
	if r.Message == "Unauthorized" {
		return ErrUnauthorized
	}
	if r.Message == driver.ErrBadConn.Error() {
		return ErrBadConn
	}
	if strings.Contains(r.Message, "no such host") {
		return ErrNoSuchHost
	}
	if strings.Contains(r.Message, "i/o timeout") {
		return ErrTimeout
	}
	if strings.Contains(r.Message, "recovery not attempted") {
		return ErrRecoveryNotAttempted
	}
	return errors.New(r.Message)
}

type InstanceKey struct {
	Hostname string `json:"Hostname"`
	Port     int32  `json:"Port"`
}

type BinlogCoordinates struct {
	LogFile string `json:"LogFile"`
	LogPos  int64  `json:"LogPos"`
}

type Instance struct {
	Key                   InstanceKey       `json:"Key"`
	Alias                 string            `json:"InstanceAlias"`
	ClusterName           string            `json:"ClusterName"`
	MasterKey             InstanceKey       `json:"MasterKey"`
	Replicas              []InstanceKey     `json:"Replicas"`
	ReadOnly              bool              `json:"ReadOnly"`
	IsLastCheckValid      bool              `json:"IsLastCheckValid"`
	Problems              []string          `json:"Problems"`
	IsDowntimed           bool              `json:"IsDowntimed"`
	DowntimeReason        string            `json:"DowntimeReason"`
	DowntimeOwner         string            `json:"DowntimeOwner"`
	DowntimeEndTimestamp  string            `json:"DowntimeEndTimestamp"`
	ElapsedDowntime       time.Duration     `json:"ElapsedDowntime"`
	ExecBinlogCoordinates BinlogCoordinates `json:"ExecBinlogCoordinates"`
	ExecutedGtidSet       string            `json:"ExecutedGtidSet"`
	ReplicationLagSeconds sql.NullInt64     `json:"ReplicationLagSeconds"`

	// orchestrator's own spelling
	ReplicationIOThreadRunning  bool `json:"ReplicationIOThreadRuning"`
	ReplicationSQLThreadRunning bool `json:"ReplicationSQLThreadRuning"`
}

// SwitchoverUnfitReason says why a graceful takeover to this replica would
// leave the primary read-only, or returns "" when it is fit. Orchestrator's
// own check reads Seconds_Behind_Source, which is NULL on a stopped replica and
// passes as no lag, so we check the heartbeat lag and the threads ourselves.
func (i *Instance) SwitchoverUnfitReason(maxLag time.Duration) string {
	switch {
	case !i.IsLastCheckValid:
		return "orchestrator cannot reach it"
	case !i.ReplicationIOThreadRunning || !i.ReplicationSQLThreadRunning:
		return "replication is not running"
	case !i.ReplicationLagSeconds.Valid:
		return "replication lag is unknown"
	case time.Duration(i.ReplicationLagSeconds.Int64)*time.Second > maxLag:
		return fmt.Sprintf("replication lag %ds exceeds %s", i.ReplicationLagSeconds.Int64, maxLag)
	}
	return ""
}

const (
	PromotionRulePrefer  = "prefer"
	PromotionRuleNeutral = "neutral"
	PromotionRuleMustNot = "must_not"
)

// ProblemReplicationLag is reported for a replica lagging more than
// ReasonableReplicationLagSeconds.
const ProblemReplicationLag = "replication_lag"

var masterFailoverAnalyses = map[string]bool{
	"DeadMaster":                true,
	"DeadMasterAndSomeReplicas": true,
}

func IsMasterFailover(analysis string) bool {
	return masterFailoverAnalyses[analysis]
}

func IsPlannedTakeover(command string) bool {
	return slices.Contains([]string{"graceful-master-takeover", "force-master-takeover"}, command)
}

var (
	ErrEmptyResponse          = errors.New("empty response")
	ErrUnableToGetClusterName = errors.New("unable to determine cluster name")
	ErrUnauthorized           = errors.New("unauthorized")
	ErrBadConn                = errors.New("bad connection")
	ErrNoSuchHost             = errors.New("mysql host not found")
	ErrTimeout                = errors.New("timeout")
	ErrContainerNotFound      = errors.New("orchestrator container not found")

	// ErrRecoveryNotAttempted is orchestrator turning a takeover away because
	// another recovery of the same instance holds its place in the audit
	ErrRecoveryNotAttempted = errors.New("recovery not attempted")

	// ErrInstanceUnreachable is orchestrator's own answer that it could not
	// read the instance when asked to refresh it.
	ErrInstanceUnreachable = errors.New("instance unreachable")
)

func exec(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, endpoint string, outb, errb *bytes.Buffer) error {
	// Read the password in-pod and always send it: it is harmless when the
	// API has no auth and required when it does. The raft reverse proxy
	// forwards the Authorization header from a follower to the leader.
	credsFile := filepath.Join(CredsMountPath, string(apiv1.UserOrchestrator))
	curl := fmt.Sprintf(`curl -s -u "%s:$(cat %s)" "localhost:%d/%s"`,
		apiv1.UserOrchestrator, credsFile, defaultWebPort, endpoint)
	c := []string{"sh", "-c", curl}
	err := cliCmd.Exec(ctx, pod, AppName, c, nil, outb, errb, false)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unable to upgrade connection: container not found") ||
			strings.Contains(err.Error(), "failed to exec in container") {
			return ErrContainerNotFound
		}
		return errors.Wrapf(err, "run %s, stdout: %s, stderr: %s", c, outb, errb)
	}

	return nil
}

const RaftStateLeader = "Leader"

func RaftState(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod) (string, error) {
	var res, errb bytes.Buffer
	if err := exec(ctx, cliCmd, pod, "api/raft-state", &res, &errb); err != nil {
		return "", err
	}

	var state string
	if err := json.Unmarshal(res.Bytes(), &state); err != nil {
		return "", errors.Wrap(err, "unmarshal raft state")
	}
	if state == "" {
		return "", ErrEmptyResponse
	}

	return state, nil
}

func ClusterPrimary(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, clusterHint string) (*Instance, error) {
	url := fmt.Sprintf("api/master/%s", clusterHint)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return nil, err
	}

	body := res.Bytes()

	primary := &Instance{}
	if err := json.Unmarshal(body, primary); err == nil {
		return primary, nil
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(body, orcResp); err != nil {
		return nil, err
	}

	if err := orcResp.Error(); err != nil {
		return nil, err
	}

	return primary, nil
}

func StopReplication(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, host string, port int32) error {
	url := fmt.Sprintf("api/stop-replica/%s/%d", host, port)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

func StartReplication(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, host string, port int32) error {
	url := fmt.Sprintf("api/start-replica/%s/%d", host, port)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

func AddPeer(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, peer string) error {
	url := fmt.Sprintf("api/raft-add-peer/%s", peer)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return err
	}

	body := res.Bytes()

	// Orchestrator returns peer IP as string on success
	o := ""
	if err := json.Unmarshal(body, &o); err == nil {
		return nil
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(body, orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

func RemovePeer(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, peer string) error {
	url := fmt.Sprintf("api/raft-remove-peer/%s", peer)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return err
	}

	body := res.Bytes()

	// Orchestrator returns peer IP as string on success
	o := ""
	if err := json.Unmarshal(body, &o); err == nil {
		return nil
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(body, orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

const (
	DowntimeOwner            = "percona-server-mysql-operator"
	DowntimeReasonSwitchover = "graceful-switchover"

	DowntimeReasonForcePromote = "force-promote"

	// DowntimeReasonLostInRecovery is the downtime orchestrator puts on the
	// failed primary at the end of every master recovery, for a year, whether
	// it promoted a replica or not. Orchestrator does not recover a downtimed
	// instance, so after a failed promotion it never retries
	DowntimeReasonLostInRecovery = "lost-in-recovery"

	// switchoverDowntimeFactor scales the takeover's own catch-up wait, which
	// orchestrator bounds by ReasonableMaintenanceReplicationLagSeconds. A
	// downtime that merely matched it would expire just as the promotion starts,
	// which is the case it is there to protect. It still expires on its own, so
	// an operator that dies mid-switchover cannot leave behind an instance
	// orchestrator won't recover.
	switchoverDowntimeFactor = 2
)

// SwitchoverDowntime is how long the old primary is kept downtimed during a
// graceful switchover, derived from the catch-up wait so the two cannot drift
// apart.
func SwitchoverDowntime(catchUp time.Duration) int {
	return int(catchUp.Seconds()) * switchoverDowntimeFactor
}

func EnsureNodeIsPrimary(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, clusterHint, host string, port int, catchUp time.Duration) (err error) {
	primary, err := ClusterPrimary(ctx, cliCmd, pod, clusterHint)
	if err != nil {
		return errors.Wrap(err, "get cluster primary")
	}

	if primary.Alias == host {
		return nil
	}

	// Graceful takeover sets the primary read-only while the candidate catches
	// up. With RecoverNonWriteableMaster enabled, orchestrator treats that as a
	// problem and makes it writable again, so downtime the primary to keep
	// orchestrator from running any recovery on it during the switchover.
	if err := BeginDowntime(ctx, cliCmd, pod, primary.Key.Hostname, int(primary.Key.Port),
		DowntimeOwner, DowntimeReasonSwitchover, SwitchoverDowntime(catchUp)); err != nil {
		return errors.Wrapf(err, "begin downtime on %s", primary.Key.Hostname)
	}
	answered := false
	defer func() {
		// Without an answer from orchestrator we do not know whether the
		// takeover still runs. The downtime expires on its own, and until then
		// orchestrator does not treat the read-only primary as a failure.
		if !answered {
			return
		}
		endErr := EndDowntime(ctx, cliCmd, pod, primary.Key.Hostname, int(primary.Key.Port))
		if endErr != nil && err == nil {
			err = errors.Wrapf(endErr, "end downtime on %s", primary.Key.Hostname)
		}
	}()

	url := fmt.Sprintf("api/graceful-master-takeover-auto/%s/%s/%d", clusterHint, host, port)

	var res, errb bytes.Buffer
	if err := exec(ctx, cliCmd, pod, url, &res, &errb); err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}
	answered = true
	takeoverErr := orcResp.Error()
	if takeoverErr == nil {
		return nil
	}

	return errors.Wrap(restoreWritable(ctx, cliCmd, pod, primary, host, port, takeoverErr), "graceful takeover")
}

// restoreWritable makes the old primary writable again only when the takeover
// failed before promotion, the one case where orchestrator leaves it read-only.
// Orchestrator also reports errors that happen after the target was promoted,
// so we require the target to still replicate from the old primary.
func restoreWritable(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, oldPrimary *Instance, host string, port int, takeoverErr error) error {
	target, err := RefreshInstance(ctx, cliCmd, pod, host, port)
	if err != nil {
		return errors.Wrapf(takeoverErr, "refresh %s after the failed takeover: %v", host, err)
	}
	if target.MasterKey.Hostname != oldPrimary.Key.Hostname {
		return takeoverErr
	}

	old, err := RefreshInstance(ctx, cliCmd, pod, oldPrimary.Key.Hostname, int(oldPrimary.Key.Port))
	if err != nil {
		return errors.Wrapf(takeoverErr, "refresh %s after the failed takeover: %v", oldPrimary.Key.Hostname, err)
	}
	if old.MasterKey.Hostname != "" || !old.ReadOnly {
		return takeoverErr
	}

	if err := SetWriteable(ctx, cliCmd, pod, old.Key.Hostname, int(old.Key.Port)); err != nil {
		return errors.Wrapf(takeoverErr, "set %s writable after the failed takeover: %v", old.Key.Hostname, err)
	}
	return takeoverErr
}

func Discover(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, host string, port int) error {
	url := fmt.Sprintf("api/discover/%s/%d", host, port)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

func SetWriteable(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, host string, port int) error {
	url := fmt.Sprintf("api/set-writeable/%s/%d", host, port)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

// ForceMasterTakeover promotes host even though orchestrator sees no reason to.
// It is the break-glass path for a cluster left without a writable primary
// because the pre-failover hook could not recover the transactions stranded on
// the dead one, so it gives those transactions up.
func ForceMasterTakeover(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, clusterHint, host string, port int32) error {
	url := fmt.Sprintf("api/force-master-takeover/%s/%s/%d", clusterHint, host, port)

	var res, errb bytes.Buffer
	if err := exec(ctx, cliCmd, pod, url, &res, &errb); err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

// RegisterCandidate sets the promotion rule orchestrator applies to an instance
// when it picks a replica to promote. The registration expires on its own after
// CandidateInstanceExpireMinutes.
func RegisterCandidate(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, host string, port int32, promotionRule string) error {
	url := fmt.Sprintf("api/register-candidate/%s/%d/%s", host, port, promotionRule)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

// AckRecovery acknowledges the recovery orchestrator identifies by uid, which
// ends the active period it holds on the cluster and on the instance it
// promoted. Until then orchestrator starts no other recovery for either. The
// comment is what the audit shows as the reason.
func AckRecovery(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, uid, comment string) error {
	var res, errb bytes.Buffer
	if err := exec(ctx, cliCmd, pod, ackRecoveryEndpoint(uid, comment), &res, &errb); err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

// ackRecoveryEndpoint is the API path that acknowledges the recovery uid.
// Orchestrator refuses an acknowledgement that carries no comment.
func ackRecoveryEndpoint(uid, comment string) string {
	return fmt.Sprintf("api/ack-recovery/uid/%s?comment=%s", uid, url.QueryEscape(comment))
}

func Cluster(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, clusterHint string) ([]*Instance, error) {
	url := fmt.Sprintf("api/cluster/%s", clusterHint)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return nil, err
	}

	body := res.Bytes()
	if len(body) == 0 {
		return nil, ErrEmptyResponse
	}

	instances := []*Instance{}
	if err := json.Unmarshal(body, &instances); err == nil {
		return instances, nil
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(body, orcResp); err != nil {
		return nil, err
	}

	if err := orcResp.Error(); err != nil {
		return nil, err
	}

	return instances, nil
}

func GetInstance(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, host string, port int) (*Instance, error) {
	url := fmt.Sprintf("api/instance/%s/%d", host, port)

	var res, errb bytes.Buffer
	if err := exec(ctx, cliCmd, pod, url, &res, &errb); err != nil {
		return nil, err
	}

	body := res.Bytes()
	if len(body) == 0 {
		return nil, ErrEmptyResponse
	}

	// an ERROR answer decodes into an empty instance
	instance := &Instance{}
	if err := json.Unmarshal(body, instance); err == nil && instance.Key.Hostname != "" {
		return instance, nil
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(body, orcResp); err != nil {
		return nil, err
	}

	if err := orcResp.Error(); err != nil {
		return nil, err
	}

	return instance, nil
}

// RefreshInstance has orchestrator read the instance now rather than answer
// from its last poll. It fails when orchestrator can't reach the instance.
func RefreshInstance(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, host string, port int) (*Instance, error) {
	url := fmt.Sprintf("api/refresh/%s/%d", host, port)

	var res, errb bytes.Buffer
	if err := exec(ctx, cliCmd, pod, url, &res, &errb); err != nil {
		return nil, err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return nil, err
	}
	if err := orcResp.Error(); err != nil {
		return nil, errors.Wrap(ErrInstanceUnreachable, err.Error())
	}

	instance, err := GetInstance(ctx, cliCmd, pod, host, port)
	if err != nil {
		return nil, err
	}

	// an OK answer without an instance
	if instance.Key.Hostname == "" {
		return nil, ErrEmptyResponse
	}

	return instance, nil
}

func ForgetInstance(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, host string, port int) error {
	url := fmt.Sprintf("api/forget/%s/%d", host, port)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

func BeginDowntime(
	ctx context.Context,
	cliCmd clientcmd.Client,
	pod *corev1.Pod,
	host string,
	port int,
	owner string,
	reason string,
	durationSeconds int,
) error {
	url := fmt.Sprintf("api/begin-downtime/%s/%d/%s/%s/%ds", host, port, owner, reason, durationSeconds)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

func EndDowntime(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, host string, port int) error {
	url := fmt.Sprintf("api/end-downtime/%s/%d", host, port)

	var res, errb bytes.Buffer
	err := exec(ctx, cliCmd, pod, url, &res, &errb)
	if err != nil {
		return err
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return err
	}

	return orcResp.Error()
}

func unmarshalOrcResponse(body []byte, v any) error {
	if len(body) == 0 {
		return ErrEmptyResponse
	}
	if err := json.Unmarshal(body, v); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || err.Error() == "unexpected end of JSON input" {
			return ErrEmptyResponse
		}
		return errors.Wrapf(err, "json decode %q", string(body))
	}
	return nil
}
