package ps

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	k8sretry "k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
	database "github.com/percona/percona-server-mysql-operator/pkg/db"
	"github.com/percona/percona-server-mysql-operator/pkg/haproxy"
	"github.com/percona/percona-server-mysql-operator/pkg/innodbcluster"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/mysqlsh"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
	"github.com/percona/percona-server-mysql-operator/pkg/router"
)

// reconcileCRStatus does not apply any changes made to the status in the provided
// cr *apiv1.PerconaServerMySQL, due to an issue described in this PR:
// https://github.com/percona/percona-server-mysql-operator/pull/1102
//
// Use the writeStatus function to apply status changes outside of this function.
func (r *PerconaServerMySQLReconciler) reconcileCRStatus(ctx context.Context, cr *apiv1.PerconaServerMySQL, reconcileErr error) error {
	if cr == nil || cr.ObjectMeta.DeletionTimestamp != nil {
		return nil
	}
	cr = cr.DeepCopy()
	if err := r.Get(ctx, client.ObjectKeyFromObject(cr), cr); err != nil {
		return errors.Wrap(err, "get cluster")
	}

	if reconcileErr != nil {
		condition := meta.FindStatusCondition(cr.Status.Conditions, apiv1.StateError.String())
		if cr.Status.State == apiv1.StateError && condition != nil && condition.Message == reconcileErr.Error() {
			return nil
		}
		return writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), func(status *apiv1.PerconaServerMySQLStatus) error {
			clusterCondition := metav1.Condition{
				Status:             metav1.ConditionTrue,
				Type:               apiv1.StateError.String(),
				Message:            reconcileErr.Error(),
				Reason:             naming.ConditionReasonErrorReconcile,
				ObservedGeneration: cr.Generation,
			}

			meta.SetStatusCondition(&status.Conditions, clusterCondition)

			status.State = apiv1.StateError

			r.Recorder.Event(cr, corev1.EventTypeWarning, naming.ConditionReasonErrorReconcile, "Failed to reconcile cluster")
			return nil
		})
	}

	log := logf.FromContext(ctx).WithName("reconcileCRStatus")

	updateStatusF := func(status *apiv1.PerconaServerMySQLStatus) error {
		initialState := status.State
		status.InnoDBClusterName = cr.InnoDBClusterName()

		clusterCondition := metav1.Condition{
			Status: metav1.ConditionTrue,
			Type:   apiv1.StateInitializing.String(),
		}

		if status.Conditions != nil {
			meta.RemoveStatusCondition(&status.Conditions, apiv1.StateError.String())
		}

		mysqlStatus, err := r.appStatus(ctx, cr, mysql.Name(cr), cr.MySQLSpec().Size, mysql.MatchLabels(cr), status.MySQL.Version)
		if err != nil {
			return errors.Wrap(err, "get MySQL status")
		}
		mysqlStatus.ImageID = status.MySQL.ImageID

		if mysqlStatus.State == apiv1.StateReady {
			if cr.AppliedIsGR() {
				ready, err := r.isGRReady(ctx, cr)
				if err != nil {
					return errors.Wrap(err, "check if GR is ready")
				}

				if !ready {
					mysqlStatus.State = apiv1.StateInitializing
				}
			}

			if cr.AppliedIsAsync() && cr.OrchestratorEnabled() {
				ready, msg, lagging, err := r.isAsyncReady(ctx, cr)
				if err != nil {
					return errors.Wrap(err, "check if async is ready")
				}
				// lagging is nil when orchestrator could not list the cluster,
				// which says nothing about the lag.
				if lagging != nil {
					cond := replicationLagCondition(cr, lagging)
					if cond.Status == metav1.ConditionTrue && !meta.IsStatusConditionTrue(status.Conditions, apiv1.ConditionReplicationLagging) {
						r.Recorder.Event(cr, corev1.EventTypeWarning, apiv1.ConditionReplicationLagging, cond.Message)
					}
					meta.SetStatusCondition(&status.Conditions, cond)
				}
				if !ready {
					mysqlStatus.State = apiv1.StateInitializing

					log.Info(fmt.Sprintf("Async replication not ready: %s", msg))
					r.Recorder.Event(cr, corev1.EventTypeNormal, "AsyncReplicationNotReady", msg)
				}
			}
		}
		if !cr.AppliedIsAsync() || !cr.OrchestratorEnabled() {
			meta.RemoveStatusCondition(&status.Conditions, apiv1.ConditionReplicationLagging)
		}
		status.MySQL = mysqlStatus

		orcStatus := apiv1.StatefulAppStatus{}
		if cr.OrchestratorEnabled() && cr.AppliedIsAsync() {
			orcStatus, err = r.appStatus(ctx, cr, orchestrator.Name(cr), cr.OrchestratorSpec().Size, orchestrator.MatchLabels(cr), status.Orchestrator.Version)
			if err != nil {
				return errors.Wrap(err, "get Orchestrator status")
			}
		}
		status.Orchestrator = orcStatus

		routerStatus := apiv1.StatefulAppStatus{}
		if cr.RouterEnabled() {
			routerStatus, err = r.appStatus(ctx, cr, router.Name(cr), cr.Spec.Proxy.Router.Size, router.MatchLabels(cr), status.Router.Version)
			if err != nil {
				return errors.Wrap(err, "get Router status")
			}
		}
		status.Router = routerStatus

		haproxyStatus := apiv1.StatefulAppStatus{}
		if cr.HAProxyEnabled() {
			haproxyStatus, err = r.appStatus(ctx, cr, haproxy.Name(cr), cr.Spec.Proxy.HAProxy.Size, haproxy.MatchLabels(cr), status.HAProxy.Version)
			if err != nil {
				return errors.Wrap(err, "get HAProxy status")
			}
			haproxyStatus.ImageID = status.HAProxy.ImageID
		}
		status.HAProxy = haproxyStatus

		binlogServerStatus := apiv1.StatefulAppStatus{}
		if cr.PiTREnabled() {
			binlogServerStatus, err = r.appStatus(ctx, cr, binlogserver.Name(cr), 1, binlogserver.MatchLabels(cr), status.BinlogServer.Version)
			if err != nil {
				return errors.Wrap(err, "get binlog server status")
			}
		}
		status.BinlogServer = binlogServerStatus

		status.State = apiv1.StateReady
		if cr.AppliedIsAsync() {
			if cr.OrchestratorEnabled() && status.Orchestrator.State != apiv1.StateReady {
				status.State = status.Orchestrator.State
			}
			if cr.HAProxyEnabled() && status.HAProxy.State != apiv1.StateReady {
				status.State = status.HAProxy.State
			}
		} else if cr.AppliedIsGR() {
			if cr.RouterEnabled() && status.Router.State != apiv1.StateReady {
				status.State = status.Router.State
			}
			if cr.HAProxyEnabled() && status.HAProxy.State != apiv1.StateReady {
				status.State = status.HAProxy.State
			}
		}

		if cr.PiTREnabled() && !cr.BinlogPurgeInProgress() && status.BinlogServer.State != apiv1.StateReady {
			status.State = apiv1.StateInitializing
		}

		if status.MySQL.State != apiv1.StateReady {
			status.State = status.MySQL.State
		}

		if cr.AppliedIsGR() {
			pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
			if err != nil {
				return errors.Wrap(err, "get pods")
			}

			var outb, errb bytes.Buffer
			cmd := []string{"cat", "/var/lib/mysql/full-cluster-crash"}
			fullClusterCrash := false
			for _, pod := range pods {
				if !k8s.IsPodReady(pod) {
					continue
				}

				err = r.ClientCmd.Exec(ctx, &pod, "mysql", cmd, nil, &outb, &errb, false)
				if err != nil {
					if strings.Contains(errb.String(), "No such file or directory") {
						continue
					}
					return errors.Wrapf(err, "run %s, stdout: %s, stderr: %s", cmd, outb.String(), errb.String())
				}

				fullClusterCrash = true
			}

			if fullClusterCrash {
				clusterCondition.Type = apiv1.StateError.String()
				clusterCondition.Reason = "FullClusterCrashDetected"
				clusterCondition.Message = "Full cluster crash detected"

				meta.SetStatusCondition(&status.Conditions, clusterCondition)

				status.State = apiv1.StateError

				r.Recorder.Event(cr, corev1.EventTypeWarning, "FullClusterCrashDetected", "Full cluster crash detected")
			}

			if podName, failure := mysqlBootstrapFailure(pods); failure != nil {
				msg := fmt.Sprintf("pod %s failed to bootstrap: %s", podName, failure.Message)
				if !meta.IsStatusConditionTrue(status.Conditions, apiv1.ConditionBootstrapFailed) {
					log.Info("MySQL bootstrap failed", "pod", podName, "reason", failure.Reason, "message", failure.Message)
					r.Recorder.Event(cr, corev1.EventTypeWarning, apiv1.ConditionBootstrapFailed, msg)
				}
				meta.SetStatusCondition(&status.Conditions, metav1.Condition{
					Type:               apiv1.ConditionBootstrapFailed,
					Status:             metav1.ConditionTrue,
					Reason:             failure.Reason,
					Message:            msg,
					ObservedGeneration: cr.Generation,
				})
				status.State = apiv1.StateError
			} else {
				meta.RemoveStatusCondition(&status.Conditions, apiv1.ConditionBootstrapFailed)
			}

			if ok, err := r.isAwaitingExtBootstrap(ctx, cr); err != nil {
				return errors.Wrap(err, "check if awaiting external bootstrap")
			} else if ok {
				meta.SetStatusCondition(&status.Conditions, metav1.Condition{
					Type:    apiv1.ConditionAwaitingExternalBootstrap,
					Status:  metav1.ConditionTrue,
					Reason:  "ManualBootstrapRequested",
					Message: "Awaiting external bootstrap",
				})
			} else {
				meta.RemoveStatusCondition(&status.Conditions, apiv1.ConditionAwaitingExternalBootstrap)
			}
		} else {
			meta.RemoveStatusCondition(&status.Conditions, apiv1.ConditionBootstrapFailed)
		}

		status.Host, err = appHost(ctx, r.Client, cr)
		if err != nil {
			return errors.Wrap(err, "get app host")
		}

		loadBalancersReady, err := r.allLoadBalancersReady(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "check load balancers")
		}

		if !loadBalancersReady {
			log.Info("Not all load balancers are ready, setting state to initializing")
			status.State = apiv1.StateInitializing
		}

		switch status.State {
		case apiv1.StateInitializing, apiv1.StateReady:
			for _, appState := range []apiv1.StatefulAppState{apiv1.StateInitializing, apiv1.StateReady} {
				clusterCondition.Type = appState.String()
				clusterCondition.Reason = appState.String()
				if status.State == appState {
					clusterCondition.Status = metav1.ConditionTrue
				} else {
					clusterCondition.Status = metav1.ConditionFalse
				}
				meta.SetStatusCondition(&status.Conditions, clusterCondition)
			}
		}

		if err := r.setClusterSetMemberCondition(ctx, cr, status); err != nil {
			return errors.Wrap(err, "check ClusterSet status")
		}

		if status.State != initialState {
			log.Info("Cluster state changed", "previous", initialState, "current", status.State)
			r.Recorder.Event(cr, corev1.EventTypeNormal, "ClusterStateChanged", fmt.Sprintf("%s -> %s", initialState, status.State))
		}
		return nil
	}

	return writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), updateStatusF)
}

func (r *PerconaServerMySQLReconciler) setClusterSetMemberCondition(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	status *apiv1.PerconaServerMySQLStatus,
) error {
	cond, err := r.getClusterSetMemberCondition(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get clusterset member condition")
	}

	if cond != nil {
		meta.SetStatusCondition(&status.Conditions, *cond)
		if err := k8s.SetFinalizers(ctx, r.Client, cr, naming.FinalizerClusterSetProtection); err != nil {
			return errors.Wrap(err, "set finalizers")
		}
		return nil
	}

	// No condition existed before, this cluster was never a part of any ClusterSet, return early.
	prevCond := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionClusterSetMember)
	if prevCond == nil {
		return nil
	}

	log := logf.FromContext(ctx)

	meta.RemoveStatusCondition(&status.Conditions, apiv1.ConditionClusterSetMember)
	if err := k8s.RemoveFinalizers(ctx, r.Client, cr, naming.FinalizerClusterSetProtection); err != nil {
		return errors.Wrap(err, "remove finalizer")
	}

	// Only a former replica is left read-only and dissolved by mysqlshell on removal.
	// A primary that simply outlived its replicas is already read-write and needs no recovery.
	if prevCond.Reason == apiv1.ClusterSetMemberReasonPrimary {
		return nil
	}

	log.Info("Former ClusterSet member, recovery is needed")
	if err := k8s.AnnotateObject(ctx, r.Client, cr, map[naming.AnnotationKey]string{
		naming.AnnotationClusterSetRecoveryNeeded: "true",
	}); err != nil {
		return errors.Wrap(err, "add clusterset recovery annotation")
	}
	return nil
}

func (r *PerconaServerMySQLReconciler) isAwaitingExtBootstrap(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	if cr.BootstrapMode() != apiv1.BootstrapModeManual {
		return false, nil
	}

	cond := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionInnoDBClusterBootstrapped)

	_, err := mysql.GetReadyPod(ctx, r.Client, cr)
	if err != nil {
		if errors.Is(err, mysql.ErrNoReadyPods) {
			return true && (cond == nil || cond.Status == metav1.ConditionFalse), nil
		}
		return false, errors.Wrap(err, "get ready mysql pod")
	}

	return false, nil
}

func (r *PerconaServerMySQLReconciler) isGRReady(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	log := logf.FromContext(ctx).WithName("groupReplicationStatus")
	if cr.Status.MySQL.Ready != cr.Spec.MySQL.Size {
		log.Info("Not all MySQL pods are ready", "ready", cr.Status.MySQL.Ready, "expected", cr.Spec.MySQL.Size)
		return false, nil
	}

	operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return false, errors.Wrap(err, "get operator password")
	}

	pod, err := mysql.GetReadyPod(ctx, r.Client, cr)
	if err != nil {
		return false, errors.Wrap(err, "get ready mysql pod")
	}

	db := database.NewReplicationManager(pod, r.ClientCmd, apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, pod))

	dbExists, err := db.CheckIfClusterMetadataDBExists(ctx)
	if err != nil {
		return false, err
	}

	if !dbExists {
		return false, nil
	}

	uri := getMySQLURI(apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, pod))

	opts := &mysqlsh.ExecOptions{
		Pod:           pod,
		ContainerName: "mysql",
		Client:        r.ClientCmd,
		Stdout:        &bytes.Buffer{},
	}
	msh, err := mysqlsh.NewWithExec(uri, opts)
	if err != nil {
		return false, errors.Wrap(err, "new mysqlsh")
	}

	status, err := msh.ClusterStatusWithExec(ctx)
	if err != nil {
		return false, errors.Wrapf(err, "check cluster status from %s", pod.Name)
	}

	rescanNeeded := false
	var onlineMembers int32
	for _, member := range status.DefaultReplicaSet.Topology {
		for _, instErr := range member.InstanceErrors {
			log.WithName(member.Address).Info(instErr)
			if strings.Contains(instErr, "rescan") {
				log.Info("Cluster rescan is needed")
				rescanNeeded = true
			}
		}

		if member.MemberState != innodbcluster.MemberStateOnline {
			log.WithName(member.Address).Info("Member is not ONLINE", "state", member.MemberState)
			continue
		}

		onlineMembers++
	}

	if rescanNeeded {
		err := k8s.AnnotateObject(ctx, r.Client, cr, map[naming.AnnotationKey]string{
			naming.AnnotationRescanNeeded: "true",
		})
		if err != nil {
			return false, errors.Wrap(err, "add rescan-needed annotation")
		}
	}

	if onlineMembers < cr.Spec.MySQL.Size {
		log.Info("Not all members are online", "online", onlineMembers, "size", cr.Spec.MySQL.Size)
		return false, nil
	}

	switch status.DefaultReplicaSet.Status {
	case innodbcluster.ClusterStatusOK,
		innodbcluster.ClusterStatusOKPartial,
		innodbcluster.ClusterStatusOKNoTolerance,
		innodbcluster.ClusterStatusOKNoTolerancePartial:
	default:
		log.Info("Cluster status is not OK", "status", status.DefaultReplicaSet.Status)
		return false, nil
	}

	log.V(1).Info("Group replication is ready", "primary", status.DefaultReplicaSet.Primary, "status", status.DefaultReplicaSet.Status)

	return true, nil

}

// formatProblems formats a map of problems, sorted by instance, to a message like
// 'ps-cluster1-mysql-1: [not_replicating, replication_lag], ps-cluster1-mysql-2: [not_replicating]'
func formatProblems(problems map[string][]string) (string, error) {
	var sb strings.Builder

	for _, k := range slices.Sorted(maps.Keys(problems)) {
		joinedValues := strings.Join(problems[k], ", ")
		_, err := fmt.Fprintf(&sb, "%s: [%s], ", k, joinedValues)
		if err != nil {
			return "", err
		}
	}

	return strings.TrimRight(sb.String(), ", "), nil
}

// isAsyncReady also returns the replicas orchestrator reports as lagging,
// sorted by alias. A lagging replica is still replicating, so it does not
// make the cluster unready.
func (r *PerconaServerMySQLReconciler) isAsyncReady(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, string, []*orchestrator.Instance, error) {
	log := logf.FromContext(ctx)

	pod, err := getReadyOrcPod(ctx, r.Client, cr)
	if err != nil {
		return false, "", nil, err
	}

	cluster, err := orchestrator.ResolveCluster(ctx, r.ClientCmd, pod, cr.ClusterHint())
	if err != nil {
		if errors.Is(err, orchestrator.ErrSplitTopology) || errors.Is(err, orchestrator.ErrEmptyResponse) {
			return false, errors.Wrap(err, "orchestrator").Error(), nil, nil
		}
		return false, "", nil, err
	}

	instances, err := orchestrator.Cluster(ctx, r.ClientCmd, pod, cluster)
	if err != nil {
		if errors.Is(err, orchestrator.ErrEmptyResponse) || errors.Is(err, orchestrator.ErrUnableToGetClusterName) {
			return false, errors.Wrap(err, "orchestrator").Error(), nil, nil
		}
		return false, "", nil, err
	}

	problems := make(map[string][]string)
	lagging := []*orchestrator.Instance{}

	for _, i := range instances {
		if i.IsDowntimed {
			log.Info("MySQL instance is downtimed",
				"instance", i.Alias,
				"owner", i.DowntimeOwner,
				"reason", i.DowntimeReason,
				"elapsedDowntime", i.ElapsedDowntime,
				"downtimeEndTs", i.DowntimeEndTimestamp)
			continue
		}
		var instanceProblems []string
		for _, p := range i.Problems {
			if cr.CompareVersion("1.3.0") >= 0 && p == orchestrator.ProblemReplicationLag {
				// The primary's lag comes from a stale heartbeat row, e.g.
				// one restored from a backup, not from replication.
				if i.MasterKey.Hostname != "" {
					lagging = append(lagging, i)
				}
				continue
			}
			instanceProblems = append(instanceProblems, p)
		}
		if len(instanceProblems) > 0 {
			problems[i.Alias] = instanceProblems
		}
	}
	slices.SortFunc(lagging, func(a, b *orchestrator.Instance) int {
		return strings.Compare(a.Alias, b.Alias)
	})

	msg, err := formatProblems(problems)
	return msg == "", msg, lagging, err
}

const (
	reasonReplicationLagDetected = "ReplicationLagDetected"
	reasonNoReplicationLag       = "NoReplicationLag"
)

func replicationLagCondition(cr *apiv1.PerconaServerMySQL, lagging []*orchestrator.Instance) metav1.Condition {
	if len(lagging) == 0 {
		return metav1.Condition{
			Type:               apiv1.ConditionReplicationLagging,
			Status:             metav1.ConditionFalse,
			Reason:             reasonNoReplicationLag,
			Message:            "No replica lags behind the primary",
			ObservedGeneration: cr.Generation,
		}
	}

	replicas := make([]string, 0, len(lagging))
	for _, i := range lagging {
		if i.ReplicationLagSeconds.Valid {
			replicas = append(replicas, fmt.Sprintf("%s (%ds)", i.Alias, i.ReplicationLagSeconds.Int64))
			continue
		}
		replicas = append(replicas, i.Alias)
	}

	return metav1.Condition{
		Type:   apiv1.ConditionReplicationLagging,
		Status: metav1.ConditionTrue,
		Reason: reasonReplicationLagDetected,
		Message: "Replicas lag behind the primary by more than orchestrator's ReasonableReplicationLagSeconds: " +
			strings.Join(replicas, ", "),
		ObservedGeneration: cr.Generation,
	}
}

func (r *PerconaServerMySQLReconciler) allLoadBalancersReady(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	opts := &client.ListOptions{Namespace: cr.Namespace, LabelSelector: labels.SelectorFromSet(cr.Labels("", ""))}
	svcList := &corev1.ServiceList{}
	if err := r.Client.List(ctx, svcList, opts); err != nil {
		return false, errors.Wrap(err, "list services")
	}
	for _, svc := range svcList.Items {
		if svc.Spec.Type != corev1.ServiceTypeLoadBalancer || !metav1.IsControlledBy(&svc, cr) {
			continue
		}

		if svc.Status.LoadBalancer.Ingress == nil {
			return false, nil
		}
	}
	return true, nil
}

func proxyServiceName(cr *apiv1.PerconaServerMySQL) string {
	if cr.RouterEnabled() {
		return router.ServiceName(cr)
	}
	if cr.HAProxyEnabled() {
		return haproxy.ServiceName(cr)
	}
	return ""
}

func proxyServicePort(cr *apiv1.PerconaServerMySQL) string {
	if cr.RouterEnabled() {
		return strconv.Itoa(router.ServicePort())
	}
	if cr.HAProxyEnabled() {
		return strconv.Itoa(haproxy.ServicePort())
	}
	return ""
}

func proxyServicePortReadOnly(cr *apiv1.PerconaServerMySQL) string {
	if cr.RouterEnabled() {
		return strconv.Itoa(router.ServicePortReplicas())
	}
	if cr.HAProxyEnabled() {
		return strconv.Itoa(haproxy.ServicePortReplicas())
	}
	return ""
}

func proxyHost(ctx context.Context, cr *apiv1.PerconaServerMySQL, withSuffix bool) string {
	var svcFQDN string
	switch {
	case cr.RouterEnabled():
		svcFQDN = router.ServiceFQDN(cr)
	case cr.HAProxyEnabled():
		svcFQDN = haproxy.ServiceFQDN(cr)
	default:
		return ""
	}

	if !withSuffix {
		return svcFQDN
	}
	return svcFQDN + ".svc." + k8s.KubernetesClusterDomain(ctx, cr.Spec.ClusterServiceDNSSuffix)
}

func mysqlHost(ctx context.Context, cr *apiv1.PerconaServerMySQL, withSuffix bool) string {
	if !withSuffix {
		return mysql.ServiceFQDN(cr)
	}

	return mysql.ServiceFQDN(cr) + ".svc." + k8s.KubernetesClusterDomain(ctx, cr.Spec.ClusterServiceDNSSuffix)
}

func mysqlPrimaryHost(ctx context.Context, cr *apiv1.PerconaServerMySQL, withSuffix bool) string {
	primaryFQDN := mysql.PrimaryServiceName(cr) + "." + cr.Namespace
	if !withSuffix {
		return primaryFQDN
	}

	return primaryFQDN + ".svc." + k8s.KubernetesClusterDomain(ctx, cr.Spec.ClusterServiceDNSSuffix)
}

func loadBalancerHost(ctx context.Context, cl client.Reader, cr *apiv1.PerconaServerMySQL) (string, error) {
	if !cr.Spec.Proxy.LoadBalancerExposed() {
		return "", nil
	}

	svc := &corev1.Service{
		Name:      proxyServiceName(cr),
		Namespace: cr.Namespace,
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
		if k8serrors.IsNotFound(err) {
			return "", nil
		}
		return "", errors.Wrapf(err, "get %s service", svc.Name)
	}

	var host string
	for _, i := range svc.Status.LoadBalancer.Ingress {
		host = i.IP
		if len(i.Hostname) > 0 {
			host = i.Hostname
		}
	}
	return host, nil
}

func appHost(ctx context.Context, cl client.Reader, cr *apiv1.PerconaServerMySQL) (string, error) {
	proxyHostStr := proxyHost(ctx, cr, false)

	if proxyHostStr == "" {
		return mysqlHost(ctx, cr, false), nil
	}
	if !cr.Spec.Proxy.LoadBalancerExposed() {
		return proxyHostStr, nil
	}

	lbHost, err := loadBalancerHost(ctx, cl, cr)
	if err != nil {
		return "", errors.Wrap(err, "load balancer host")
	}
	return lbHost, nil
}

func (r *PerconaServerMySQLReconciler) appStatus(ctx context.Context, cr *apiv1.PerconaServerMySQL, compName string, size int32, selector map[string]string, version string) (apiv1.StatefulAppStatus, error) {
	status := apiv1.StatefulAppStatus{
		Size:  size,
		State: apiv1.StateInitializing,
	}

	sfsObj := &appsv1.StatefulSet{}
	err := r.Client.Get(ctx, types.NamespacedName{Name: compName, Namespace: cr.Namespace}, sfsObj)
	if err != nil && !k8serrors.IsNotFound(err) {
		return status, err
	}

	pods, err := k8s.PodsByLabels(ctx, r.Client, selector, cr.Namespace)
	if err != nil {
		return status, errors.Wrap(err, "get pod list")
	}

	for i := range pods {
		if k8s.IsPodReady(pods[i]) {
			status.Ready++
		}
	}

	switch {
	case cr.Spec.Pause && status.Ready > 0:
		status.State = apiv1.StateStopping
	case cr.Spec.Pause && status.Ready == 0:
		status.State = apiv1.StatePaused
	case sfsObj.Status.Replicas > sfsObj.Status.UpdatedReplicas:
		status.State = apiv1.StateInitializing
	case status.Ready == status.Size:
		status.State = apiv1.StateReady
	}

	status.Version = version

	return status, nil
}

func writeStatus(ctx context.Context, cl client.Client, nn types.NamespacedName, updateFunc func(status *apiv1.PerconaServerMySQLStatus) error) error {
	return k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		cr := new(apiv1.PerconaServerMySQL)
		if err := cl.Get(ctx, nn, cr); err != nil {
			return errors.Wrapf(err, "get %v", nn.String())
		}

		if err := updateFunc(&cr.Status); err != nil {
			return errors.Wrap(err, "update status func")
		}
		return cl.Status().Update(ctx, cr)
	})
}
