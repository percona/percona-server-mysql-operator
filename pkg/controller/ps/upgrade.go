package ps

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	k8sretry "k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/mysqlsh"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

const controllerRevisionHash = "controller-revision-hash"

var errPrimaryNotTheLowest = errors.New("appointed primary member is not the lowest version in the group")

func (r *PerconaServerMySQLReconciler) smartUpdate(ctx context.Context, sts *appsv1.StatefulSet, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("SmartUpdate").WithValues("sts", sts.Name)

	if cr.Spec.Pause {
		return nil
	}

	currentSet := new(appsv1.StatefulSet)
	if err := r.Get(ctx, client.ObjectKeyFromObject(sts), currentSet); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return errors.Wrap(err, "failed to get current sts")
	}

	pods := corev1.PodList{}
	if err := r.List(ctx, &pods, &client.ListOptions{
		Namespace:     currentSet.Namespace,
		LabelSelector: labels.SelectorFromSet(currentSet.Spec.Selector.MatchLabels),
	}); err != nil {
		return errors.Wrap(err, "get pod list")
	}

	if !stsChanged(currentSet, pods.Items) {
		return nil
	}

	log.Info("statefulSet was changed, run smart update")

	component := sts.Labels[naming.LabelComponent]

	if component == naming.ComponentDatabase {
		running, err := r.isBackupRunning(ctx, cr)
		if err != nil {
			log.Error(err, "can't start 'SmartUpdate'")
			return nil
		}
		if running {
			log.Info("can't start/continue 'SmartUpdate': backup is running")
			return nil
		}
	}

	if currentSet.Status.ReadyReplicas < currentSet.Status.Replicas {
		err := deleteOutdatedStuckPods(ctx, r.Client, pods.Items, currentSet.Status.UpdateRevision)
		if err != nil {
			return errors.Wrap(err, "delete outdated unready pods")
		}

		log.Info("Can't start/continue 'SmartUpdate': waiting for all replicas to be ready")
		return nil
	}

	var last *corev1.Pod
	var err error
	switch component {
	case naming.ComponentDatabase:
		last, err = r.mysqlPrimaryPod(ctx, cr)
		if errors.Is(err, mysql.ErrNoReadyPods) {
			log.Info("Can't start/continue 'SmartUpdate': no ready pod to identify the primary")
			return nil
		}
		if errors.Is(err, orchestrator.ErrSplitTopology) {
			log.Info("Can't start/continue 'SmartUpdate': waiting for split topology recovery")
			return nil
		}
		if err != nil {
			return errors.Wrap(err, "get primary pod")
		}
		log.Info("MySQL primary pod that will be updated last", "pod", last.Name)
	case naming.ComponentOrchestrator:
		last, err = orchestratorRaftLeader(ctx, r.ClientCmd, pods.Items)
		if err != nil && !errors.Is(err, orchestrator.ErrUnauthorized) {
			return errors.Wrap(err, "get raft leader")
		}
		if last == nil {
			log.Info("Can't start/continue 'SmartUpdate': the Raft leader is unknown")
			return nil
		}
		log.Info("Orchestrator leader pod that will be updated last", "pod", last.Name)
	default:
		return errors.Errorf("smart update is not supported for component %q", component)
	}

	pod := podToUpdate(pods.Items, last.Name, currentSet.Status.UpdateRevision)
	if pod == nil {
		return nil
	}

	if pod.Name == last.Name && component == naming.ComponentDatabase {
		secondaries := slices.DeleteFunc(slices.Clone(pods.Items), func(p corev1.Pod) bool {
			return p.Name == last.Name
		})

		if err := r.switchOverAndWait(ctx, cr, last, secondaries); err != nil {
			return errors.Wrap(err, "switchover")
		}
	}

	log.Info("apply changes to pod", "pod", pod.Name)
	if err := deletePodAndWait(ctx, r.Client, pod, currentSet); err != nil {
		return errors.Wrapf(err, "delete pod %s", pod.Name)
	}

	log.Info("smart update finished")
	return nil
}

func (r *PerconaServerMySQLReconciler) mysqlPrimaryPod(ctx context.Context, cr *apiv1.PerconaServerMySQL) (*corev1.Pod, error) {
	primaryHost, err := r.getPrimaryHost(ctx, cr)
	if err != nil {
		return nil, errors.Wrap(err, "get primary host")
	}

	podName, err := r.memberPodName(ctx, cr, primaryHost)
	if err != nil {
		return nil, errors.Wrap(err, "get pod name from primary host")
	}

	pod := new(corev1.Pod)
	if err := r.Get(ctx, types.NamespacedName{Name: podName, Namespace: cr.Namespace}, pod); err != nil {
		return nil, errors.Wrap(err, "get primary pod")
	}

	return pod, nil
}

func orchestratorRaftLeader(ctx context.Context, cliCmd clientcmd.Client, pods []corev1.Pod) (*corev1.Pod, error) {
	log := logf.FromContext(ctx).WithName("SmartUpdate").WithName("orchestratorRaftLeader")

	var leader *corev1.Pod
	unauthorized := false
	for _, pod := range pods {
		state, err := orchestrator.RaftState(ctx, cliCmd, &pod)
		if err != nil {
			unauthorized = unauthorized || errors.Is(err, orchestrator.ErrUnauthorized)
			log.V(1).Info("Failed to get Raft state", "pod", pod.Name, "error", err.Error())
			continue
		}
		if state != orchestrator.RaftStateLeader {
			continue
		}
		if leader != nil {
			return nil, errors.Errorf("multiple pods report being the Raft leader: %s and %s", leader.Name, pod.Name)
		}
		leader = &pod
	}
	if leader == nil && unauthorized {
		return nil, orchestrator.ErrUnauthorized
	}

	return leader, nil
}

func podToUpdate(pods []corev1.Pod, lastName, updateRevision string) *corev1.Pod {
	var last *corev1.Pod
	for _, pod := range pods {
		if pod.Labels[controllerRevisionHash] == updateRevision {
			continue
		}
		if pod.Name != lastName {
			return &pod
		}
		last = &pod
	}

	return last
}

func stsChanged(sts *appsv1.StatefulSet, pods []corev1.Pod) bool {
	// When https://github.com/kubernetes/kubernetes/issues/73492 bug gets fixed,
	// we can simply compare sts.Status.UpdateRevision with sts.Status.CurrentRevision
	for _, pod := range pods {
		if pod.Labels[controllerRevisionHash] != sts.Status.UpdateRevision {
			return true
		}
	}

	return false
}

func deleteOutdatedStuckPods(ctx context.Context, cli client.Client, pods []corev1.Pod, updateRevision string) error {
	log := logf.FromContext(ctx)

	if updateRevision == "" {
		return nil
	}

	for _, pod := range pods {
		if (pod.Status.Phase != corev1.PodPending && !isPodInCrashLoopBackOff(pod)) ||
			pod.Labels[controllerRevisionHash] == updateRevision ||
			pod.DeletionTimestamp != nil {
			continue
		}

		log.Info("deleting outdated stuck pod", "pod", pod.Name)
		if err := cli.Delete(ctx, &pod); client.IgnoreNotFound(err) != nil {
			return errors.Wrapf(err, "delete pod %s", pod.Name)
		}
	}

	return nil
}

const crashLoopBackOffReason = "CrashLoopBackOff"

func isPodInCrashLoopBackOff(pod corev1.Pod) bool {
	for _, statuses := range [][]corev1.ContainerStatus{
		pod.Status.InitContainerStatuses,
		pod.Status.ContainerStatuses,
	} {
		for _, status := range statuses {
			if status.State.Waiting != nil && status.State.Waiting.Reason == crashLoopBackOffReason {
				return true
			}
		}
	}

	return false
}

func (r *PerconaServerMySQLReconciler) isBackupRunning(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	bcpList := apiv1.PerconaServerMySQLBackupList{}
	if err := r.List(ctx, &bcpList, &client.ListOptions{Namespace: cr.Namespace}); err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, errors.Wrap(err, "failed to get backup object")
	}

	for _, bcp := range bcpList.Items {
		if bcp.Spec.ClusterName != cr.Name {
			continue
		}

		if bcp.Status.State == apiv1.BackupRunning || bcp.Status.State == apiv1.BackupStarting || bcp.Status.State == apiv1.BackupSuspended {
			return true, nil
		}
	}

	return false, nil
}

func selectPrimaryCandidate(pods []corev1.Pod) (*corev1.Pod, error) {
	for i := range pods {
		if k8s.IsPodReady(pods[i]) {
			return &pods[i], nil
		}
	}

	return nil, errors.New("no ready secondaries")
}

func (r *PerconaServerMySQLReconciler) switchOverAndWait(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	primary *corev1.Pod, candidates []corev1.Pod,
) error {
	log := logf.FromContext(ctx)

	var target *corev1.Pod
	switch {
	case cr.AppliedIsAsync():
		var err error
		target, err = r.switchOverAsync(ctx, cr, primary, candidates)
		if err != nil {
			return errors.Wrap(err, "switchover async")
		}
	case cr.AppliedIsGR():
		var err error
		target, err = selectPrimaryCandidate(candidates)
		if err != nil {
			return errors.Wrap(err, "select primary candidate")
		}
		log.Info("switchover", "current", primary.Name, "target", target.Name)
		err = r.switchOverGR(ctx, cr, primary, target)
		if err != nil {
			if errors.Is(err, errPrimaryNotTheLowest) {
				log.Info("MySQL version upgrade is in progress. Falling back to failover.")
				return nil
			}
			return errors.Wrap(err, "switchover group-replication")
		}
	}

	retry := wait.Backoff{
		Duration: 3 * time.Second,
		Steps:    10,
		Factor:   1.0,
		Jitter:   0.1,
	}
	errPrimaryNotChanged := errors.New("primary not changed")
	err := k8sretry.OnError(retry, func(err error) bool {
		return errors.Is(err, errPrimaryNotChanged)
	}, func() error {
		primHost, err := r.getPrimaryHost(ctx, cr)
		if err != nil {
			return err
		}

		primName, err := r.memberPodName(ctx, cr, primHost)
		if err != nil || primName != target.Name {
			return errPrimaryNotChanged
		}

		return nil
	})
	if err != nil {
		return errors.Wrap(err, "wait for new primary")
	}
	log.Info("target is primary", "target", target.Name)

	// in async clusters primary is labelled by orchestrator
	if cr.AppliedIsGR() {
		if err := r.reconcileGRMySQLPrimaryLabel(ctx, cr); err != nil {
			return errors.Wrap(err, "reconcile primary label")
		}
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) switchOverAsync(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	primary *corev1.Pod,
	candidates []corev1.Pod,
) (*corev1.Pod, error) {
	log := logf.FromContext(ctx)

	orcPod, err := getOrcLeaderPod(ctx, r.Client, r.ClientCmd, cr)
	if err != nil {
		return nil, errors.Wrap(err, "get orchestrator raft leader")
	}

	cluster, err := orchestrator.ResolveCluster(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		return nil, errors.Wrap(err, "resolve cluster")
	}

	catchUp, err := orchestrator.SwitchoverCatchUp(cr)
	if err != nil {
		return nil, errors.Wrap(err, "switchover catch-up")
	}

	instances, err := orchestrator.Cluster(ctx, r.ClientCmd, orcPod, cluster)
	if err != nil {
		return nil, errors.Wrap(err, "get cluster instances")
	}

	r.repointStrayReplicasOf(ctx, orcPod, primary.Name, instances)

	target, err := asyncSwitchoverTarget(primary.Name, candidates, instances, catchUp)
	if err != nil {
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, eventSwitchoverRefused,
			"Not switching over from %s: %s", primary.Name, err)
		return nil, err
	}

	log.Info("switchover", "current", primary.Name, "target", target.Name)

	if err := r.markSwitchover(ctx, cr); err != nil {
		log.Error(err, "failed to report the switchover")
	}
	// a failed switchover ends the reconcile before the observer runs
	defer func() {
		if err := r.reconcileFailoverConditions(ctx, cr); err != nil {
			log.Error(err, "failed to report the failover state after the switchover")
		}
	}()

	// A recovery left active blocks the takeover. reconcileAsyncFailover
	// would acknowledge it, but it runs after smartUpdate.
	r.reconcileStaleRecoveries(ctx, cr, orcPod)
	err = orchestrator.EnsureNodeIsPrimary(ctx, r.ClientCmd, orcPod, cluster, target.GetName(), mysql.DefaultPort, catchUp)
	if err != nil {
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, eventSwitchoverFailed,
			"Switchover from %s to %s failed: %s", primary.Name, target.Name, err)
		return nil, errors.Wrap(err, "ensure node is primary")
	}

	return target, nil
}

const (
	eventSwitchoverRefused = "SwitchoverRefused"
	eventSwitchoverFailed  = "SwitchoverFailed"
)

var errNoFitReplica = errors.New("no replica is fit to take over")

func asyncSwitchoverTarget(primary string, candidates []corev1.Pod, instances []*orchestrator.Instance, maxLag time.Duration) (*corev1.Pod, error) {
	byAlias := make(map[string]*orchestrator.Instance, len(instances))
	for _, inst := range instances {
		byAlias[inst.Alias] = inst
	}
	primaryInst, primaryKnown := byAlias[primary]

	pods := slices.Clone(candidates)
	slices.SortFunc(pods, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })

	var target *corev1.Pod
	var targetLag int64
	reasons := make([]string, 0, len(pods))
	for i := range pods {
		pod := &pods[i]
		inst, ok := byAlias[pod.Name]
		switch {
		case !k8s.IsPodReady(*pod):
			reasons = append(reasons, pod.Name+": pod is not ready")
			continue
		case !ok:
			reasons = append(reasons, pod.Name+": unknown to orchestrator")
			continue
		case primaryKnown && inst.MasterKey != primaryInst.Key:
			reasons = append(reasons, pod.Name+": replicates from "+inst.MasterKey.Hostname+", not the primary")
			continue
		}
		if reason := inst.SwitchoverUnfitReason(maxLag); reason != "" {
			reasons = append(reasons, pod.Name+": "+reason)
			continue
		}
		if target == nil || inst.ReplicationLagSeconds.Int64 < targetLag {
			target, targetLag = pod, inst.ReplicationLagSeconds.Int64
		}
	}

	if target == nil {
		return nil, fmt.Errorf("%w: %s", errNoFitReplica, strings.Join(reasons, "; "))
	}
	return target, nil
}

func isErrPrimaryNotTheLowest(err error) bool {
	errStrings := []string{
		"The appointed primary member is not the lowest version in the group.",                                         // 8.4
		"The appointed primary member has a version that is greater than the one of some of the members in the group.", // 8.0
	}
	for _, errStr := range errStrings {
		if strings.Contains(err.Error(), errStr) {
			return true
		}
	}

	return false
}

func (r *PerconaServerMySQLReconciler) switchOverGR(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	primary *corev1.Pod, target *corev1.Pod,
) error {
	operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return errors.Wrap(err, "get operator password")
	}

	primaryUri := getMySQLURI(apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, primary))
	mysh, err := mysqlsh.NewWithExec(primaryUri, &mysqlsh.ExecOptions{
		Pod:           primary,
		ContainerName: "mysql",
		Client:        r.ClientCmd,
	})
	if err != nil {
		return err
	}

	targetFQDN := mysql.PodFQDN(cr, target)
	if err := mysh.SetPrimaryInstanceWithExec(ctx, cr.InnoDBClusterName(), targetFQDN); err != nil {
		if isErrPrimaryNotTheLowest(err) {
			return errPrimaryNotTheLowest
		}
		return errors.Wrap(err, "set primary instance")
	}

	return nil
}

// deletePodAndWait deletes the pod and waits for pod to be updated and get ready
func deletePodAndWait(ctx context.Context, cli client.Client, pod *corev1.Pod, sts *appsv1.StatefulSet) error {
	err := cli.Delete(ctx, pod)
	if err != nil {
		return err
	}

	retriable := func(err error) bool {
		return err != nil
	}

	retry := wait.Backoff{
		Duration: 10 * time.Second,
		Steps:    15,
		Factor:   1.0,
		Jitter:   0.1,
	}

	return k8sretry.OnError(retry, retriable, func() error {
		p := &corev1.Pod{}
		err := cli.Get(ctx, types.NamespacedName{
			Name:      pod.Name,
			Namespace: pod.Namespace,
		}, p)
		if err != nil {
			return errors.Wrap(err, "failed to get pod")
		}

		if p.Labels[controllerRevisionHash] != sts.Status.UpdateRevision {
			return errors.New("pod is not updated")
		}

		if !k8s.IsPodReady(*p) {
			return errors.New("pod is not ready")
		}

		return nil
	})
}
