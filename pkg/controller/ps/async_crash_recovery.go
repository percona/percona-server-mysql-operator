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

func asyncSplitRecoveryAllowed(cr *apiv1.PerconaServerMySQL) bool {
	spec := cr.MySQLSpec()
	_, forced := cr.Annotations[naming.AnnotationForcePromote.String()]
	return cr.AppliedIsAsync() && spec.IsAsync() && spec.AutoRecovery && !cr.Spec.Pause && !forced &&
		!cr.PVCResizeInProgress() && spec.Size >= 2 && spec.VolumeSpec != nil && spec.VolumeSpec.PersistentVolumeClaim != nil
}

// OrderedReady can bring back successively more advanced pods, each of
// which bootstraps as an independent read-only source. Keep the pod whose
// GTID set covers all the others and restart the rest, so they find it as
// a donor when they bootstrap again.
func (r *PerconaServerMySQLReconciler) recoverAsyncSplitTopology(ctx context.Context, cr *apiv1.PerconaServerMySQL, orc *corev1.Pod) error {
	if !asyncSplitRecoveryAllowed(cr) {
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

	sets, err := r.independentGTIDs(ctx, cr, pods)
	if err != nil || sets == nil {
		return err
	}

	keep := coveringGTIDSet(sets)
	if keep < 0 {
		logf.FromContext(ctx).Info("Cannot recover split topology: no single set covers all transactions")
		return nil
	}

	for i := range pods {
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

// independentGTIDs reads gtid_executed from every pod, or returns nil if
// any pod is in manual recovery or still replicating. It checks MySQL
// directly because Orchestrator's poll can lag behind.
func (r *PerconaServerMySQLReconciler) independentGTIDs(ctx context.Context, cr *apiv1.PerconaServerMySQL, pods []corev1.Pod) ([]gtid.Set, error) {
	pass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return nil, err
	}
	sets := make([]gtid.Set, len(pods))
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
		executed, independent, err := mgr.IndependentGTID(ctx)
		if err != nil {
			return nil, errors.Wrapf(err, "inspect %s", p.Name)
		}
		if !independent {
			return nil, nil
		}
		if sets[i], err = gtid.Parse(executed); err != nil {
			return nil, errors.Wrapf(err, "parse GTIDs of %s", p.Name)
		}
	}
	return sets, nil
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
