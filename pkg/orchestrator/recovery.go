package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
)

// RecoveryClaimIdle is how long the pre-failover hook's claim on a source
// outlives its last heartbeat. A claim idle for longer belongs to a recovery
// whose hook is gone, and both the hook's gate and the operator treat that
// recovery as over.
const RecoveryClaimIdle = 5 * time.Minute

const (
	// SourcePodWait is how long the pre-failover hook waits for a deleted
	// primary's pod to be rescheduled before it starts fetching the binary logs.
	SourcePodWait = 2 * time.Minute
	// ProbeTimeout bounds the hook's look at the source before it promotes.
	ProbeTimeout = time.Minute
	// CandidateTimeout bounds each of the hook's picking and registering of
	// the replica to promote.
	CandidateTimeout = 10 * time.Second
	// HookExecSlack is the margin on top of everything the hook is known to
	// wait for: connecting, the orchestrator API calls, the execs themselves.
	HookExecSlack = 10 * time.Second
	// promotionSlack is how long orchestrator may take to promote after a
	// successful hook
	promotionSlack = 30 * time.Second
)

// HookOverrun is how long past its timeout the hook may still succeed: the
// worker fetches the binary logs until the timeout, then the hook probes the
// source and registers the candidate. Everything before the worker is spent
// from the timeout. The hook enforces it as a deadline.
const HookOverrun = ProbeTimeout + CandidateTimeout + HookExecSlack

// FailoverOverrun is how long past its timeout a failover may still succeed:
// the hook's overrun, then orchestrator promotes the candidate.
const FailoverOverrun = HookOverrun + promotionSlack

// Recovery is an entry of orchestrator's recovery audit.
type Recovery struct {
	UID      string `json:"UID"`
	Analysis struct {
		FailedKey   InstanceKey `json:"AnalyzedInstanceKey"`
		Analysis    string      `json:"Analysis"`
		CommandHint string      `json:"CommandHint"`
	} `json:"AnalysisEntry"`
	IsActive             bool   `json:"IsActive"`
	IsSuccessful         bool   `json:"IsSuccessful"`
	Acknowledged         bool   `json:"Acknowledged"`
	RecoveryEndTimestamp string `json:"RecoveryEndTimestamp"`
}

// Ended reports whether orchestrator got as far as resolving the recovery,
// promoted or not. A recovery abandoned by its pre-failover hook never does.
func (r Recovery) Ended() bool {
	return r.RecoveryEndTimestamp != ""
}

// Started returns when orchestrator registered the recovery. The uid carries
// it: the audit's own start timestamp is rewritten whenever an orchestrator
// rebuilds its database from the raft log.
func (r Recovery) Started() (time.Time, bool) {
	nanos, _, ok := strings.Cut(r.UID, ":")
	if !ok {
		return time.Time{}, false
	}

	n, err := strconv.ParseInt(nanos, 10, 64)
	if err != nil {
		return time.Time{}, false
	}

	return time.Unix(0, n), true
}

// UnacknowledgedRecoveries returns the cluster's recoveries nobody has
// acknowledged yet, newest first.
func UnacknowledgedRecoveries(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod, clusterHint string) ([]Recovery, error) {
	var res, errb bytes.Buffer
	if err := exec(ctx, cliCmd, pod, unacknowledgedRecoveriesEndpoint(clusterHint), &res, &errb); err != nil {
		return nil, err
	}

	var recs []Recovery
	if err := json.Unmarshal(res.Bytes(), &recs); err == nil {
		return recs, nil
	}

	orcResp := new(orcResponse)
	if err := unmarshalOrcResponse(res.Bytes(), orcResp); err != nil {
		return nil, err
	}

	return nil, orcResp.Error()
}

// unacknowledgedRecoveriesEndpoint looks the cluster up by alias: its name is
// the primary's address, and a recovery keeps the name the cluster had when it
// started.
func unacknowledgedRecoveriesEndpoint(clusterHint string) string {
	return fmt.Sprintf("api/audit-recovery/alias/%s?unacknowledged=true", clusterHint)
}

// LiveClaims returns the recoveries whose pre-failover hook is still in flight
// on the orchestrator in pod.
func LiveClaims(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod) ([]string, error) {
	var outb, errb bytes.Buffer
	c := []string{handlerBinary, "claims"}
	if err := cliCmd.Exec(ctx, pod, AppName, c, nil, &outb, &errb, false); err != nil {
		return nil, errors.Wrapf(err, "run %s, stdout: %s, stderr: %s", c, outb.String(), errb.String())
	}

	return parseClaims(outb.String()), nil
}

func parseClaims(out string) []string {
	var uids []string
	for line := range strings.SplitSeq(out, "\n") {
		if uid := strings.TrimSpace(line); uid != "" {
			uids = append(uids, uid)
		}
	}

	return uids
}

// Failover is what the pre-failover hook reports about a source it is timing.
type Failover struct {
	// FirstSeen is when the hook first saw the source fail.
	FirstSeen time.Time
	// Timeout and Policy are what the failover runs under: the hook pins
	// them at its first attempt, so they can differ from the current spec
	Timeout time.Duration
	Policy  apiv1.FailoverPolicy
	// Candidate is the replica the latest attempt picked to promote, empty
	// until one got that far.
	Candidate string
}

// Failovers returns the failovers whose timeout is still running, by source,
// as the orchestrator running in pod reports them.
func Failovers(ctx context.Context, cliCmd clientcmd.Client, pod *corev1.Pod) (map[string]Failover, error) {
	var outb, errb bytes.Buffer
	c := []string{handlerBinary, "failovers"}
	if err := cliCmd.Exec(ctx, pod, AppName, c, nil, &outb, &errb, false); err != nil {
		return nil, errors.Wrapf(err, "run %s, stdout: %s, stderr: %s", c, outb.String(), errb.String())
	}

	return ParseFailovers(outb.String())
}

// ParseFailovers reads what `orc-handler failovers` prints.
func ParseFailovers(out string) (map[string]Failover, error) {
	failovers := make(map[string]Failover)
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) > 5 || len(fields) < 4 {
			return nil, errors.Errorf("unexpected line %q", line)
		}

		first, err := time.Parse(time.RFC3339Nano, fields[1])
		if err != nil {
			return nil, errors.Wrapf(err, "parse first seen of %s", fields[0])
		}

		timeout, err := time.ParseDuration(fields[2])
		if err != nil {
			return nil, errors.Wrapf(err, "parse timeout of %s", fields[0])
		}

		policy := apiv1.FailoverPolicy(fields[3])
		if !policy.Valid() {
			return nil, errors.Errorf("unknown policy %q of %s", policy, fields[0])
		}

		f := Failover{FirstSeen: first, Timeout: timeout, Policy: policy}
		if len(fields) == 5 {
			f.Candidate = fields[4]
		}
		failovers[fields[0]] = f
	}

	return failovers, nil
}
