package ps

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// OrderedReady can bring back successively more advanced pods, each of
// which bootstraps as an independent read-only source. Leave the complete
// source running so the other pods find it when they bootstrap again.
func (r *PerconaServerMySQLReconciler) recoverAsyncSplitTopology(ctx context.Context,
	cr *apiv1.PerconaServerMySQL, orc *corev1.Pod, instances []*orchestrator.Instance,
) error {
	spec := cr.MySQLSpec()
	_, forced := cr.Annotations[naming.AnnotationForcePromote.String()]
	if !cr.AppliedIsAsync() || !spec.IsAsync() || !spec.AutoRecovery || cr.Spec.Pause || forced ||
		cr.PVCResizeInProgress() || spec.Size < 2 || spec.VolumeSpec == nil || spec.VolumeSpec.PersistentVolumeClaim == nil {
		return nil
	}

	if running, err := r.isBackupRunning(ctx, cr); err != nil || running {
		return err
	}
	if _, err := k8s.GetLease(ctx, r.Client, naming.RestoreLeaseName(cr.Name), cr.Namespace); !k8serrors.IsNotFound(err) {
		return err // Restore in progress or unable to check the lease.
	}
	recoveries, err := orchestrator.UnacknowledgedRecoveries(ctx, r.ClientCmd, orc, cr.ClusterHint())
	if err != nil {
		return err
	}
	for _, rec := range recoveries {
		if rec.IsActive && !rec.Ended() {
			return nil
		}
	}

	pods, err := r.asyncRecoveryPods(ctx, cr, orc, instances)
	if err != nil || len(pods) == 0 {
		return err
	}

	sets, err := r.independentGTIDs(ctx, cr, pods)
	if err != nil || len(sets) == 0 {
		return err
	}

	primaryGTID, ok := coveringGTIDSet(sets)
	if !ok {
		logf.FromContext(ctx).Info("Cannot recover split topology: no single set covers all transactions")
		return nil
	}

	primaryIdx := slices.IndexFunc(sets, func(s gtid.Set) bool {
		return primaryGTID.IsSubsetOf(s)
	})

	primary := pods[primaryIdx]

	for _, pod := range pods {
		if pod.Name == primary.Name {
			continue
		}
		if err := r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}); err != nil {
			return errors.Wrapf(err, "restart %s after split topology", pod.Name)
		}
		r.Recorder.Eventf(cr, corev1.EventTypeNormal, "AsyncReplicaRestart", "Restarting %s to rejoin %s", pod.Name, primary.Name)
	}
	return nil
}

// asyncRecoveryPods returns the whole StatefulSet in ordinal order, or nil
// while pods are starting, being upgraded or absent from Orchestrator.
func (r *PerconaServerMySQLReconciler) asyncRecoveryPods(ctx context.Context,
	cr *apiv1.PerconaServerMySQL, orc *corev1.Pod, instances []*orchestrator.Instance,
) ([]*corev1.Pod, error) {
	pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return nil, err
	}
	if len(pods) != int(cr.MySQLSpec().Size) || !allPodsReady(pods) {
		return nil, nil
	}
	sts := new(appsv1.StatefulSet)
	if err := r.Get(ctx, mysql.NamespacedName(cr), sts); err != nil {
		return nil, err
	}
	if sts.Status.ObservedGeneration != sts.Generation || sts.Status.UpdateRevision == "" || stsChanged(sts, pods) {
		return nil, nil
	}

	byName := make(map[string]*corev1.Pod, len(pods))
	for i := range pods {
		p := &pods[i]
		// Allow discovery to settle and throttle retries if a restart
		// leaves the same split. No recovery state is persisted.
		if !metav1.IsControlledBy(p, sts) || !bootstrapped(*p) || time.Since(p.CreationTimestamp.Time) < time.Minute {
			return nil, nil
		}
		byName[p.Name] = p
	}
	live := make(map[string]bool)
	for _, inst := range instances {
		if !inst.IsLastCheckValid {
			continue
		}
		if byName[inst.Alias] == nil || live[inst.Alias] || !inst.ReadOnly || inst.IsDowntimed || inst.MasterKey.Hostname != "" {
			return nil, nil
		}
		live[inst.Alias] = true
	}
	if len(live) != len(pods) {
		r.discoverMissingInstances(ctx, cr, orc, instances, pods)
		return nil, nil
	}
	ordered := make([]*corev1.Pod, len(pods))
	for i := range ordered {
		ordered[i] = byName[mysql.PodName(cr, i)]
		if ordered[i] == nil {
			return nil, nil
		}
	}
	return ordered, nil
}

// Check MySQL directly before deleting anything. Orchestrator's poll can
// predate a promotion or a replica connecting to its source.
func (r *PerconaServerMySQLReconciler) independentGTIDs(ctx context.Context,
	cr *apiv1.PerconaServerMySQL, pods []*corev1.Pod,
) ([]gtid.Set, error) {
	pass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return nil, err
	}
	sets := make([]gtid.Set, len(pods))
	for i := range sets {
		p := pods[i]
		// Manual recovery can bypass the startup and readiness checks.
		var markers, stderr bytes.Buffer
		cmd := []string{"sh", "-c", `for file do if test -e "$file"; then echo "$file"; fi; done`, "sh",
			"/var/lib/mysql/no-bootstrap", "/var/lib/mysql/sleep-forever", fullClusterCrashFile, naming.ClusterSetRecoveryFile}
		if err := r.ClientCmd.Exec(ctx, p, mysql.AppName, cmd, nil, &markers, &stderr, false); err != nil {
			return nil, errors.Wrapf(err, "check recovery markers on %s", p.Name)
		}
		if markers.Len() != 0 {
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
		sets[i], err = gtid.Parse(executed)
		if err != nil {
			return nil, errors.Wrapf(err, "parse GTIDs of %s", p.Name)
		}
	}

	return sets, nil
}

// coveringGTIDSet returns the set that contains every transaction in sets.
// It returns false if histories diverged and no single set covers the union.
func coveringGTIDSet(sets []gtid.Set) (gtid.Set, bool) {
	all := make(gtid.Set)
	for _, executed := range sets {
		all.AddSet(executed)
	}

	for _, executed := range sets {
		if all.IsSubsetOf(executed) {
			return executed, true
		}
	}
	return gtid.Set{}, false
}
