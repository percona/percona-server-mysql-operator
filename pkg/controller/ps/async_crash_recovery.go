package ps

import (
	"bytes"
	"context"
	"strings"
	"time"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/db"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql/gtid"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

func asyncSplitRecoveryAllowed(cr *apiv1.PerconaServerMySQL) (bool, string) {
	spec := cr.MySQLSpec()
	if !cr.AppliedIsAsync() || !spec.IsAsync() {
		return false, "async mode not enabled"
	}
	if !spec.AutoRecovery {
		return false, "auto recovery not enabled"
	}
	if cr.Spec.Pause {
		return false, "cr is paused"
	}
	if _, forced := cr.Annotations[naming.AnnotationForcePromote.String()]; forced {
		return false, "forced promotion in progress"
	}
	if cr.PVCResizeInProgress() {
		return false, "PVC resize in progress"
	}
	if spec.Size < 2 {
		return false, "not enough replicas"
	}
	if spec.VolumeSpec == nil || spec.VolumeSpec.PersistentVolumeClaim == nil {
		return false, "volume spec not configured"
	}
	return true, ""
}

func (r *PerconaServerMySQLReconciler) recoverAsyncSplitTopology(ctx context.Context, cr *apiv1.PerconaServerMySQL, orc *corev1.Pod) error {
	if ok, reason := asyncSplitRecoveryAllowed(cr); !ok {
		logf.FromContext(ctx).Info("Async split recovery not allowed", "reason", reason)
		return nil
	}

	if running, err := r.isBackupRunning(ctx, cr); err != nil || running {
		return err
	}
	if _, err := k8s.GetLease(ctx, r.Client, naming.RestoreLeaseName(cr.Name), cr.Namespace); !k8serrors.IsNotFound(err) {
		return err // Restore in progress or unable to check the lease.
	}

	r.reconcileStaleRecoveries(ctx, cr, orc)
	recoveries, err := orchestrator.UnacknowledgedRecoveries(ctx, r.ClientCmd, orc, cr.ClusterHint())
	if err != nil {
		return err
	}
	for _, rec := range recoveries {
		if rec.IsActive && !rec.Ended() {
			return nil
		}
	}

	pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return err
	}
	if len(pods) != int(cr.MySQLSpec().Size) || !allPodsReady(pods) {
		return nil
	}
	for _, p := range pods {
		// Throttle retries if a restart leaves the same split.
		if time.Since(p.CreationTimestamp.Time) < time.Minute {
			return nil
		}
	}

	members, err := r.splitMembers(ctx, cr, pods)
	if err != nil || members == nil {
		return err
	}

	// Pods that already replicate are left alone: a partial restart has
	// rejoined them, and recovery resumes with the remaining sources.
	// Orchestrator makes a source writable once a replica joins it, so list
	// writable sources first: such a source must be the one kept.
	var sources []int
	for _, writable := range []bool{true, false} {
		for i, m := range members {
			if m.sources == "" && m.writable == writable {
				sources = append(sources, i)
			}
		}
	}
	if len(sources) < 2 {
		return nil
	}
	sets := make([]gtid.Set, len(sources))
	for k, i := range sources {
		sets[k] = members[i].executed
	}

	k := coveringGTIDSet(sets)
	if k < 0 {
		logf.FromContext(ctx).Info("Cannot recover split topology: no single set covers all transactions")
		return nil
	}
	keep := sources[k]

	// A replica of any other source would lose it to the restart, and a
	// writable source other than the kept one may have taken writes.
	keepHost := mysql.PodFQDN(cr, &pods[keep])
	for _, i := range sources {
		if i != keep && members[i].writable {
			logf.FromContext(ctx).Info("Cannot recover split topology: another source is writable",
				"pod", pods[i].Name, "keep", pods[keep].Name)
			return nil
		}
	}
	for i, m := range members {
		if m.sources != "" && m.sources != keepHost {
			logf.FromContext(ctx).Info("Cannot recover split topology: replica follows another source",
				"pod", pods[i].Name, "source", m.sources, "keep", pods[keep].Name)
			return nil
		}
	}

	// Bootstrap leaves a marker naming the source a pod waited for when it
	// stood alone, and a pod with that marker stands alone again for as long
	// as the source is missing. Every pod is up and the kept one holds every
	// transaction, so a source still missing is not part of the cluster any
	// more: remove the markers, or the restarted pods would never rejoin.
	for _, i := range sources {
		if err := r.removeAwaitedSource(ctx, &pods[i]); err != nil {
			return err
		}
	}

	for _, i := range sources {
		if i == keep {
			continue
		}
		pod := &pods[i]
		if err := r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}); err != nil {
			return errors.Wrapf(err, "restart %s after split topology", pod.Name)
		}
		r.Recorder.Eventf(cr, corev1.EventTypeNormal, "AsyncReplicaRestart", "Restarting %s to rejoin %s", pod.Name, pods[keep].Name)
	}
	return nil
}

func (r *PerconaServerMySQLReconciler) removeAwaitedSource(ctx context.Context, pod *corev1.Pod) error {
	var stdout, stderr bytes.Buffer
	cmd := []string{"rm", "-f", naming.AwaitedSourceFile}
	if err := r.ClientCmd.Exec(ctx, pod, mysql.AppName, cmd, nil, &stdout, &stderr, false); err != nil {
		return errors.Wrapf(err, "remove awaited source marker on %s: %s", pod.Name, stderr.String())
	}

	return nil
}

type splitMember struct {
	executed gtid.Set
	sources  string // replication source hosts; empty for an independent source
	writable bool
}

// splitMembers reads the GTID state of every pod, or returns nil if any pod
// is in manual recovery. It checks MySQL directly because Orchestrator's
// poll can lag behind.
func (r *PerconaServerMySQLReconciler) splitMembers(ctx context.Context, cr *apiv1.PerconaServerMySQL, pods []corev1.Pod) ([]splitMember, error) {
	pass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return nil, err
	}
	members := make([]splitMember, len(pods))
	for i := range pods {
		p := &pods[i]
		// The healthcheck reports Ready while these markers exist.
		var markers, stderr bytes.Buffer
		cmd := []string{"sh", "-c", `for file do if test -e "$file"; then echo "$file"; fi; done`, "sh",
			"/var/lib/mysql/no-bootstrap", "/var/lib/mysql/sleep-forever", fullClusterCrashFile, naming.ClusterSetRecoveryFile}
		if err := r.ClientCmd.Exec(ctx, p, mysql.AppName, cmd, nil, &markers, &stderr, false); err != nil {
			return nil, errors.Wrapf(err, "check recovery markers on %s", p.Name)
		}
		if strings.TrimSpace(markers.String()) != "" {
			return nil, nil
		}
		mgr := db.NewReplicationManager(p, r.ClientCmd, apiv1.UserOperator, pass, mysql.PodFQDN(cr, p))
		executed, sources, writable, err := mgr.GTIDState(ctx)
		if err != nil {
			return nil, errors.Wrapf(err, "inspect %s", p.Name)
		}
		members[i].sources, members[i].writable = sources, writable
		if members[i].executed, err = gtid.Parse(executed); err != nil {
			return nil, errors.Wrapf(err, "parse GTIDs of %s", p.Name)
		}
	}
	return members, nil
}

// coveringGTIDSet returns the index of the first set that contains every
// transaction in sets, or -1 if histories diverged.
func coveringGTIDSet(sets []gtid.Set) int {
	all := make(gtid.Set)
	for _, s := range sets {
		all.AddSet(s)
	}
	for i, s := range sets {
		if all.IsSubsetOf(s) {
			return i
		}
	}
	return -1
}
