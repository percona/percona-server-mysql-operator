/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ps

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	cm "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	k8sretry "k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
	"github.com/percona/percona-server-mysql-operator/pkg/controller/psrestore"
	database "github.com/percona/percona-server-mysql-operator/pkg/db"
	"github.com/percona/percona-server-mysql-operator/pkg/haproxy"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/logcollector"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/mysqlsh"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
	"github.com/percona/percona-server-mysql-operator/pkg/router"
	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

// PerconaServerMySQLReconciler reconciles a PerconaServerMySQL object
type PerconaServerMySQLReconciler struct {
	client.Client
	Scheme        *runtime.Scheme
	ServerVersion *platform.ServerVersion
	Recorder      record.EventRecorder
	ClientCmd     clientcmd.Client
	Crons         CronRegistry
	// APIReader reads directly from the API server, bypassing the cache.
	// It is used where a stale read is unsafe and must be set.
	APIReader client.Reader

	CertWaitPoll    time.Duration
	CertWaitTimeout time.Duration
}

//+kubebuilder:rbac:groups="",resources=configmaps;services;secrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=events,verbs=get;list;watch;create;patch
//+kubebuilder:rbac:groups="",resources=pods;pods/exec,verbs=get;list;watch;create;update;patch;delete;deletecollection
//+kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;patch;delete
//+kubebuilder:rbac:groups="events.k8s.io",resources=events,verbs=get;list;watch;create;patch
//+kubebuilder:rbac:groups="rbac.authorization.k8s.io",resources=rolebindings,verbs=get;list;watch;create;patch;delete
//+kubebuilder:rbac:groups="rbac.authorization.k8s.io",resources=roles,verbs=get;list;watch;create;patch;delete
//+kubebuilder:rbac:groups=apps,resources=statefulsets;deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets;poddisruptionbudgets/finalizers,verbs=create;get;list;patch;update;watch;delete
//+kubebuilder:rbac:groups=certmanager.k8s.io;cert-manager.io,resources=issuers;certificates,verbs=get;list;watch;create;update;patch;delete;deletecollection
//+kubebuilder:rbac:groups=ps.percona.com,resources=perconaservermysqls;perconaservermysqls/status;perconaservermysqls/finalizers,verbs=get;list;watch;create;update;patch;delete

// SetupWithManager sets up the controller with the Manager.
func (r *PerconaServerMySQLReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := setupFieldIndexers(mgr); err != nil {
		return errors.Wrap(err, "setup field indexers")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&apiv1.PerconaServerMySQL{}).
		Watches(&corev1.Secret{}, enqueueClusterFromSecretsName(r.Client)).
		Watches(&corev1.Secret{}, enqueueClusterFromEncryptionKeySecret(r.Client)).
		Watches(&corev1.ConfigMap{}, enqueueClusterFromLogRotateExtraConfig(r.Client)).
		Named("ps-controller").
		Complete(r)
}

const (
	fieldSecretsName             = ".spec.secretsName"
	fieldEncryptionKeySecretName = ".spec.backup.encryptionKeySecret.name"
)

func setupFieldIndexers(mgr ctrl.Manager) error {
	// Index cluster secrets field
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &apiv1.PerconaServerMySQL{}, fieldSecretsName, func(o client.Object) []string {
		cluster, ok := o.(*apiv1.PerconaServerMySQL)
		if !ok {
			return nil
		}

		if cluster.Spec.SecretsName == "" {
			return []string{cluster.DefaultSecretName()}
		}
		return []string{cluster.Spec.SecretsName}
	}); err != nil {
		return errors.Wrapf(err, "index field %s", fieldSecretsName)
	}

	// Index cluster backup encryption key secrets field
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&apiv1.PerconaServerMySQL{},
		fieldEncryptionKeySecretName,
		func(rawObj client.Object) []string {
			cluster := rawObj.(*apiv1.PerconaServerMySQL)
			if cluster.Spec.Backup == nil {
				return nil
			}
			result := []string{}

			if cluster.Spec.Backup.EncryptionKeySecret != nil {
				result = append(result, cluster.Spec.Backup.EncryptionKeySecret.Name)
			}

			for _, storage := range cluster.Spec.Backup.Storages {
				if storage == nil || storage.EncryptionKeySecret == nil {
					continue
				}
				result = append(result, storage.EncryptionKeySecret.Name)
			}
			return result
		},
	); err != nil {
		return errors.Wrapf(err, "unable to index field %s", fieldEncryptionKeySecretName)
	}

	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&apiv1.PerconaServerMySQL{},
		apiv1.IndexFieldLogRotateExtraConfig,
		apiv1.LogRotateExtraConfigIndexerFunc,
	); err != nil {
		return errors.Wrapf(err, "unable to index field %s", apiv1.IndexFieldLogRotateExtraConfig)
	}

	return nil
}

func enqueueClusterFromLogRotateExtraConfig(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		log := logf.FromContext(ctx).WithName("enqueueClusterFromLogRotateExtraConfig")

		cm, ok := o.(*corev1.ConfigMap)
		if !ok {
			return nil
		}

		clusters := new(apiv1.PerconaServerMySQLList)
		if err := c.List(ctx, clusters,
			client.InNamespace(cm.Namespace),
			client.MatchingFields{apiv1.IndexFieldLogRotateExtraConfig: cm.Name},
		); err != nil {
			log.Error(err, "failed to list clusters by logRotate extra config index", "configMap", client.ObjectKeyFromObject(cm).String())
			return nil
		}

		reqs := make([]reconcile.Request, 0, len(clusters.Items))
		for i := range clusters.Items {
			reqs = append(reqs, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(&clusters.Items[i]),
			})
		}
		return reqs
	})
}

func enqueueClusterFromSecretsName(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		secret, ok := o.(*corev1.Secret)
		if !ok {
			return nil
		}
		clusters := &apiv1.PerconaServerMySQLList{}
		log := logf.FromContext(ctx)
		if err := c.List(ctx, clusters, client.InNamespace(secret.Namespace), client.MatchingFields{
			fieldSecretsName: secret.Name,
		}); err != nil {
			log.Error(err, "failed to list clusters for secret", "secret", secret.Name)
			return nil
		}

		var requests []reconcile.Request
		for _, cluster := range clusters.Items {
			requests = append(requests, reconcile.Request{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			})
		}
		return requests
	})
}

// enqueueClusterFromEncryptionKeySecret enqueues a request for all clusters that have an encryption key secret set to the given secret.
func enqueueClusterFromEncryptionKeySecret(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		secret, ok := o.(*corev1.Secret)
		if !ok {
			return nil
		}
		clusters := &apiv1.PerconaServerMySQLList{}
		log := logf.FromContext(ctx)
		if err := c.List(ctx, clusters, client.InNamespace(secret.Namespace), client.MatchingFields{
			fieldEncryptionKeySecretName: secret.Name,
		}); err != nil {
			log.Error(err, "failed to list clusters")
			return nil
		}

		var requests []reconcile.Request
		for _, cluster := range clusters.Items {
			requests = append(requests, reconcile.Request{
				Name:      cluster.Name,
				Namespace: cluster.Namespace,
			})
		}
		return requests
	})
}

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the PerconaServerMySQL object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.9.2/pkg/reconcile
func (r *PerconaServerMySQLReconciler) Reconcile(
	ctx context.Context,
	req ctrl.Request,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	rr := ctrl.Result{RequeueAfter: 5 * time.Second}

	var cr *apiv1.PerconaServerMySQL
	var err error

	defer func() {
		if err := util.WrapWithDeepestStack(r.reconcileCRStatus(ctx, cr, err), ""); err != nil {
			log.Error(err, "failed to update status")
		}
	}()

	cr, err = k8s.GetCRWithDefaults(ctx, r.Client, req.NamespacedName, r.ServerVersion)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, errors.Wrap(err, "get CR")
	}

	if !cr.GetDeletionTimestamp().IsZero() {
		log.Info("CR marked for deletion, handling finalizers", "name", cr.Name)
		if err := r.handleFinalizers(ctx, cr); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "handle finalizers")
		}
		return rr, nil
	}

	if err = util.WrapWithDeepestStack(r.doReconcile(ctx, cr), "reconcile"); err != nil {
		return ctrl.Result{}, err
	}

	return rr, nil
}

// orderedFinalizers is a list of finalizers in the order that they must be handled.
var orderedFinalizers = []string{
	naming.FinalizerClusterSetProtection,
	naming.FinalizerDeletePodsInOrder,
	naming.FinalizerDeleteSSL,
	naming.FinalizerDeleteMySQLPvc,
}

func (r *PerconaServerMySQLReconciler) handleFinalizers(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("Finalizer")

	var err error
	for _, finalizer := range orderedFinalizers {
		if !controllerutil.ContainsFinalizer(cr, finalizer) {
			continue
		}

		switch finalizer {
		case naming.FinalizerClusterSetProtection:
			if ok, err := r.handleClusterSetProtectionFinalizer(ctx, cr); err != nil {
				return errors.Wrap(err, "handle cluster set protection finalizer")
			} else if !ok {
				log.Info("Cluster is a member of ClusterSet, cannot delete")
				return nil
			}
		case naming.FinalizerDeletePodsInOrder:
			err = r.deleteMySQLPods(ctx, cr)
		case naming.FinalizerDeleteSSL:
			err = r.deleteCerts(ctx, cr)
		case naming.FinalizerDeleteMySQLPvc:
			err = r.deleteMySQLPvc(ctx, cr)
		}
		if err != nil {
			return err
		}
	}

	return k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		c := new(apiv1.PerconaServerMySQL)
		err := r.Client.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, c)
		if err != nil {
			return errors.Wrap(err, "get cr")
		}

		c.SetFinalizers([]string{})
		return r.Client.Update(ctx, c)
	})
}

func (r *PerconaServerMySQLReconciler) handleClusterSetProtectionFinalizer(ctx context.Context, cr *apiv1.PerconaServerMySQL) (bool, error) {
	clusterSetStatus, err := r.getClusterSetMemberCondition(ctx, cr)
	if err != nil {
		return false, errors.Wrap(err, "get clusterset member condition")
	}
	if clusterSetStatus != nil {
		return false, nil
	}
	if err := k8s.RemoveFinalizers(ctx, r.Client, cr, naming.FinalizerClusterSetProtection); err != nil {
		return false, errors.Wrap(err, "remove cluster set protection finalizer")
	}
	return true, nil
}

// orchestratorTopologyUnavailable reports whether Orchestrator has no usable
// topology for the cluster (not discovered, no raft leader, or mid-teardown).
// These are non-fatal on the deletion path.
func orchestratorTopologyUnavailable(err error) bool {
	return errors.Is(err, orchestrator.ErrUnableToGetClusterName) ||
		errors.Is(err, orchestrator.ErrEmptyResponse) ||
		errors.Is(err, orchestrator.ErrUnauthorized) ||
		errors.Is(err, orchestrator.ErrSplitTopology)
}

func (r *PerconaServerMySQLReconciler) ensureNodeIsPrimary(ctx context.Context, cr *apiv1.PerconaServerMySQL, orcPod *corev1.Pod, host string) error {
	catchUp, err := orchestrator.SwitchoverCatchUp(cr)
	if err != nil {
		return errors.Wrap(err, "switchover catch-up")
	}
	cluster, err := orchestrator.ResolveCluster(ctx, r.ClientCmd, orcPod, cr.ClusterHint())
	if err != nil {
		return err
	}
	return orchestrator.EnsureNodeIsPrimary(ctx, r.ClientCmd, orcPod, cluster, host, mysql.DefaultPort, catchUp)
}

func (r *PerconaServerMySQLReconciler) deleteMySQLPods(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("deleteMySQLPods")

	pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return errors.Wrap(err, "get pods")
	}
	log.Info("Deleting MySQL pods", "pods", len(pods))

	// the last pod left - we can leave it for the stateful set
	if len(pods) <= 1 {
		time.Sleep(time.Second * 3)
		log.Info("Cluster deleted")
		return nil
	}

	var firstPod corev1.Pod
	for _, p := range pods {
		if p.GetName() == mysql.PodName(cr, 0) {
			firstPod = p
			break
		}
	}

	if cr.AppliedIsAsync() {
		orcPod, err := getOrcLeaderPod(ctx, r.Client, r.ClientCmd, cr)
		if errors.Is(err, mysql.ErrNoReadyPods) {
			log.Info("No ready orchestrator pod, skipping primary switchover")
			return nil
		}
		if err != nil && !orchestratorTopologyUnavailable(err) {
			// a ready orchestrator fails its health check without a raft leader,
			// so this only lasts until the election ends
			log.Info("Could not find the orchestrator raft leader, retrying", "reason", err.Error())
			return psrestore.ErrWaitingTermination
		}

		if err == nil {
			log.Info("Ensuring oldest mysql node is the primary")
			err = r.ensureNodeIsPrimary(ctx, cr, orcPod, firstPod.GetName())
		}
		if err != nil {
			if orchestratorTopologyUnavailable(err) {
				log.Info("Could not ensure primary via Orchestrator, proceeding with deletion", "reason", err.Error())
			} else {
				return errors.Wrap(err, "ensure node is primary")
			}
		}
	} else {
		operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
		if err != nil {
			return errors.Wrap(err, "get operator password")
		}

		firstPodUri := getMySQLURI(apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, &firstPod))

		um := database.NewReplicationManager(&firstPod, r.ClientCmd, apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, &firstPod))

		opts := &mysqlsh.ExecOptions{
			Pod:           &firstPod,
			ContainerName: "mysql",
			Client:        r.ClientCmd,
			Stdout:        &bytes.Buffer{},
		}
		mysh, err := mysqlsh.NewWithExec(firstPodUri, opts)
		if err != nil {
			return err
		}

		clusterStatus, err := mysh.ClusterStatusWithExec(ctx)
		if err != nil {
			// The cluster was deleted while it was a part of ClusterSet
			if strings.Contains(err.Error(), "GR is not active") &&
				meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionClusterSetMember) != nil {
				return nil
			}
			return errors.Wrap(err, "get cluster status")
		}

		log.Info("Cluster primary detected", "primary", clusterStatus.DefaultReplicaSet.Primary)

		advertised, err := r.advertisedAddresses(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "get advertised addresses")
		}

		if name, _ := mysql.PodNameFromMemberAddress(cr, clusterStatus.DefaultReplicaSet.Primary, advertised); name != firstPod.Name {
			log.Info("Primary is not pod-0", "primary", clusterStatus.DefaultReplicaSet.Primary)

			log.Info("Ensuring pod-0 is the primary")
			podFQDN := mysql.PodFQDN(cr, &firstPod)
			err := mysh.SetPrimaryInstanceWithExec(ctx, cr.InnoDBClusterName(), podFQDN)
			if err != nil {
				return errors.Wrap(err, "set primary instance")
			}
			log.Info("Setting primary instance", "pod", podFQDN)
			return psrestore.ErrWaitingTermination
		}

		log.Info("Removing instances from GR")
		for _, pod := range pods {
			if pod.Name == firstPod.Name {
				continue
			}

			podFQDN := fmt.Sprintf("%s.%s.%s", pod.Name, mysql.ServiceName(cr), cr.Namespace)

			// The member may be registered under its advertised address or its
			// internal name; use the first one Group Replication knows.
			state := database.MemberStateOffline
			for _, addr := range mysql.MemberAddressCandidates(cr, &pod, advertised) {
				state, err = um.GetMemberState(ctx, addr)
				if err != nil {
					return errors.Wrapf(err, "get member state of %s from performance_schema", pod.Name)
				}
				if state != database.MemberStateOffline {
					break
				}
			}

			if state == database.MemberStateOffline {
				log.Info("Member is not part of GR or already removed", "member", pod.Name, "memberState", state)
				continue
			}

			podUri := getMySQLURI(apiv1.UserOperator, operatorPass, podFQDN)

			log.Info("Removing member from GR", "member", pod.Name, "memberState", state)
			err = mysh.RemoveInstanceWithExec(ctx, cr.InnoDBClusterName(), podUri)
			if err != nil {
				// member already removed from metadata
				if strings.Contains(err.Error(), "MYSQLSH 51104") {
					continue
				}
				return errors.Wrapf(err, "remove instance %s", pod.Name)
			}
			log.Info("Member removed from GR", "member", pod.Name)
		}
	}

	sts := &appsv1.StatefulSet{}
	if err := r.Client.Get(ctx, mysql.NamespacedName(cr), sts); err != nil {
		return errors.Wrap(err, "get MySQL statefulset")
	}

	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 1 {
		log.Info("Downscaling StatefulSet to 1 replica", "sts", sts.Name)
		dscaleTo := int32(1)
		sts.Spec.Replicas = &dscaleTo
		err = r.Client.Update(ctx, sts)
		if err != nil {
			return errors.Wrap(err, "downscale StatefulSet")
		}
		log.Info("StatefulSet downscaled", "sts", sts.Name)
	}
	log.Info("MySQL pod deletion finished. Waiting for termination")
	return psrestore.ErrWaitingTermination
}

func (r *PerconaServerMySQLReconciler) deleteCerts(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx)
	log.Info("Deleting SSL certificates")

	issuers := []string{
		cr.Name + "-ps-ca-issuer",
		cr.Name + "-ps-issuer",
	}
	for _, issuerName := range issuers {
		issuer := &cm.Issuer{}
		err := r.Client.Get(ctx, types.NamespacedName{
			Namespace: cr.Namespace,
			Name:      issuerName,
		}, issuer)
		if err != nil {
			continue
		}
		err = r.Client.Delete(ctx, issuer, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &issuer.UID}})
		if err != nil {
			return errors.Wrapf(err, "delete issuer %s", issuerName)
		}
		log.Info("Issuer deleted", "name", issuerName)
	}

	certs := []string{
		cr.Name + "-ssl",
		cr.Name + "-ca-cert",
	}
	for _, certName := range certs {
		cert := &cm.Certificate{}
		err := r.Client.Get(ctx, types.NamespacedName{
			Namespace: cr.Namespace,
			Name:      certName,
		}, cert)
		if err != nil {
			continue
		}

		err = r.Client.Delete(ctx, cert,
			&client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &cert.UID}})
		if err != nil {
			return errors.Wrapf(err, "delete certificate %s", certName)
		}
		log.Info("Certificate deleted", "name", certName)
	}

	secretNames := []string{
		cr.Name + "-ca-cert",
		cr.Spec.SSLSecretName,
	}
	for _, secretName := range secretNames {
		secret := &corev1.Secret{}
		err := r.Get(ctx, types.NamespacedName{
			Namespace: cr.Namespace,
			Name:      secretName,
		}, secret)
		if err != nil {
			continue
		}

		err = r.Client.Delete(ctx, secret,
			&client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &secret.UID}})
		if err != nil {
			return errors.Wrapf(err, "delete secret %s", secretName)
		}
		log.Info("Secret deleted", "name", secretName)
	}
	log.V(1).Info("Finished deletion of SSL-related resources")
	return nil
}

func (r *PerconaServerMySQLReconciler) deleteMySQLPvc(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx)
	log.Info("Starting PVC and secret deletion for MySQL cluster", "cluster", cr.Name, "finilizer", naming.FinalizerDeleteMySQLPvc)

	exposer := mysql.Exposer(*cr)

	list := corev1.PersistentVolumeClaimList{}

	err := r.List(
		ctx,
		&list,
		&client.ListOptions{
			Namespace:     cr.Namespace,
			LabelSelector: labels.SelectorFromSet(exposer.MatchLabels()),
		},
	)
	if err != nil {
		return errors.Wrap(err, "get PVC list")
	}

	if list.Size() == 0 {
		return nil
	}

	for _, pvc := range list.Items {
		err := r.Client.Delete(ctx, &pvc, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pvc.UID}})
		if err != nil {
			return errors.Wrapf(err, "delete PVC %s", pvc.Name)
		}
		log.Info("Removed MySQL PVC", "pvc", pvc.Name)
	}

	secretNames := []string{
		cr.Spec.SecretsName,
		cr.InternalSecretName(),
	}
	err = k8s.DeleteSecrets(ctx, r.Client, cr, secretNames)
	if err != nil {
		return errors.Wrap(err, "delete secrets")
	}
	log.Info("Removed secrets", "secrets", secretNames)

	return nil
}

func (r *PerconaServerMySQLReconciler) doReconcile(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
) error {
	log := logf.FromContext(ctx).WithName("doReconcile")

	if err := r.validate(ctx, cr); err != nil {
		return errors.Wrap(err, "failed to validate")
	}
	if err := r.reconcileFullClusterCrash(ctx, cr); err != nil {
		return errors.Wrap(err, "failed to check full cluster crash")
	}
	if err := r.reconcileClusterSetRecovery(ctx, cr); err != nil {
		return errors.Wrap(err, "failed to reconcile cross cluster replication")
	}
	if err := r.reconcileVersions(ctx, cr); err != nil {
		log.Error(err, "failed to reconcile versions")
	}
	if err := r.reconcileClusterTypeChange(ctx, cr); err != nil {
		// log and swallow the error here, otherwise the status
		// moves to error and reconcileClusterTypeChange returns early
		// in the next pass.
		log.Error(err, "failed to reconcile cluster type change")
		return nil
	}

	// Do not apply GR configuration while async replication is still catching up.
	// This also holds off pause: scaling the async StatefulSet to zero would leave
	// teardownAsync waiting for pods that nothing scales back up after unpause.
	if cr.AppliedIsAsync() && cr.MySQLSpec().IsGR() &&
		meta.IsStatusConditionTrue(cr.Status.Conditions, apiv1.ConditionClusterTypeSwitchInProgress) {
		if cr.Spec.Pause {
			log.Info("Deferring pause until the clusterType switch from async to GR completes")
		}
		return nil
	}
	if err := r.reconcileStaleAdvertisedAddresses(ctx, cr); err != nil {
		return errors.Wrap(err, "restart pods with stale advertised address")
	}
	userSecret, err := r.ensureUserSecrets(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "users secret")
	}
	if err := r.ensureClusterUserSecret(ctx, cr, userSecret); err != nil {
		return errors.Wrap(err, "cluster user secret")
	}
	if err := r.reconcileUsers(ctx, cr, userSecret); err != nil {
		return errors.Wrap(err, "users")
	}
	if err := r.reconcileCustomUsers(ctx, cr); err != nil {
		return errors.Wrap(err, "custom users")
	}
	if err := r.ensureTLSSecret(ctx, cr); err != nil {
		return errors.Wrap(err, "TLS secret")
	}
	if err := r.reconcileInternalEncryptionKeySecret(ctx, cr); err != nil {
		return errors.Wrap(err, "internal encryption key secret")
	}
	if err := r.reconcileServices(ctx, cr); err != nil {
		return errors.Wrap(err, "services")
	}
	if err := r.reconcileStorageAutoscaling(ctx, cr); err != nil {
		return errors.Wrap(err, "storage autoscaling")
	}
	if err := r.reconcilePersistentVolumes(ctx, cr); err != nil {
		return errors.Wrap(err, "persistent volumes")
	}
	if err := logcollector.Reconcile(ctx, r.Client, cr); err != nil {
		return errors.Wrap(err, "log collector")
	}
	if err := r.reconcileDatabase(ctx, cr); err != nil {
		return errors.Wrap(err, "database")
	}
	if err := r.reconcileGRMySQLPrimaryLabel(ctx, cr); err != nil {
		return errors.Wrap(err, "failed to reconcile MySQL primary")
	}
	if err := r.reconcileOrchestrator(ctx, cr); err != nil {
		return errors.Wrap(err, "orchestrator")
	}
	// before replication, which fails on the same orchestrator lookups
	if err := r.reconcileFailoverConditions(ctx, cr); err != nil {
		return errors.Wrap(err, "failover conditions")
	}
	if err := r.reconcileReplication(ctx, cr); err != nil {
		return errors.Wrap(err, "replication")
	}
	if err := r.reconcileAsyncFailover(ctx, cr); err != nil {
		return errors.Wrap(err, "async failover")
	}
	if err := r.reconcileHAProxy(ctx, cr); err != nil {
		return errors.Wrap(err, "HAProxy")
	}
	if err := r.reconcileMySQLRouter(ctx, cr); err != nil {
		return errors.Wrap(err, "MySQL router")
	}
	if err := r.reconcileBinlogPurge(ctx, cr); err != nil {
		return errors.Wrap(err, "binlog purge")
	}
	if err := r.reconcileBinlogServer(ctx, cr); err != nil {
		return errors.Wrap(err, "binlog server")
	}
	if err := r.reconcileScheduledBackup(ctx, cr); err != nil {
		return errors.Wrap(err, "scheduled backup")
	}
	if err := r.reconcileScheduledTelemetrySending(ctx, cr); err != nil {
		return errors.Wrap(err, "scheduled telemetry sending")
	}
	if err := r.cleanupOutdated(ctx, cr); err != nil {
		return errors.Wrap(err, "cleanup outdated")
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) validate(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if err := validateVaultSecret(ctx, r.Client, cr); err != nil {
		return errors.Wrap(err, "validate vault secret")
	}
	return nil
}

// validateVaultSecret validates the vault secret if specified.
func validateVaultSecret(ctx context.Context, cl client.Client, cr *apiv1.PerconaServerMySQL) error {
	// Get the actual CR since our local copy contains the default vault secret name when unspecified.
	actual := &apiv1.PerconaServerMySQL{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(cr), actual); err != nil {
		return errors.Wrap(err, "get cluster")
	}

	vaultSecretName := actual.Spec.MySQL.VaultSecretName
	if vaultSecretName == "" {
		return nil
	}

	vaultSecret := &corev1.Secret{
		Name:      vaultSecretName,
		Namespace: cr.GetNamespace(),
	}

	if err := cl.Get(ctx, client.ObjectKeyFromObject(vaultSecret), vaultSecret); err != nil {
		return errors.Wrapf(err, "get vault secret '%s'", vaultSecretName)
	}

	data, ok := vaultSecret.Data["keyring_vault.cnf"]
	if !ok || len(data) == 0 {
		return errors.Errorf("vault secret '%s' is missing keyring_vault.cnf", vaultSecretName)
	}

	return nil
}

// getObservedClusterType returns the MySQL cluster type the operator has
// applied to the cluster. It is read from the status, which only advances once
// a switch completes. Clusters created before that field existed have an empty
// status, so it falls back to the CLUSTER_TYPE env var in the StatefulSet's pod
// template; that fallback is only safe until reconcileDatabase re-applies the
// StatefulSet, which is why reconcileClusterTypeChange records the type in the
// status before anything else in doReconcile can overwrite it.
func (r *PerconaServerMySQLReconciler) getObservedClusterType(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
) (apiv1.ClusterType, error) {
	if cr.Status.ClusterType != "" {
		return cr.Status.ClusterType, nil
	}

	sts := &appsv1.StatefulSet{
		Name:      mysql.Name(cr),
		Namespace: cr.GetNamespace(),
	}

	if err := r.Get(ctx, client.ObjectKeyFromObject(sts), sts); err != nil {
		return "", errors.Wrap(err, "get statefulset")
	}

	// Find the mysql container
	containerName := mysql.AppName
	var container *corev1.Container
	for i, c := range sts.Spec.Template.Spec.Containers {
		if c.Name != containerName {
			continue
		}

		container = &sts.Spec.Template.Spec.Containers[i]
		break
	}
	if container == nil {
		return "", errors.New("failed to get mysql container")
	}

	currentClusterType := ""
	for _, e := range container.Env {
		if e.Name != naming.EnvMySQLClusterType {
			continue
		}

		currentClusterType = e.Value
		break
	}

	if currentClusterType == "" {
		return "", errors.New("failed to get mysql cluster type")
	}

	return apiv1.ClusterType(currentClusterType), nil
}

const asyncReplicationReset = "AsyncReplicationReset"

func (r *PerconaServerMySQLReconciler) reconcileClusterTypeChange(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
) error {
	log := logf.FromContext(ctx)

	desiredType := cr.Spec.MySQL.ClusterType
	observedType, err := r.getObservedClusterType(ctx, cr)
	if err != nil {
		return client.IgnoreNotFound(err)
	}

	if cr.Status.ClusterType == "" {
		if err := r.updateClusterTypeStatus(ctx, cr, observedType); err != nil {
			return errors.Wrap(err, "record observed cluster type")
		}
	}

	switchInProgress := meta.IsStatusConditionTrue(cr.Status.Conditions, apiv1.ConditionClusterTypeSwitchInProgress)

	if desiredType == observedType {
		// If a switch is in progress, clear the condition only when the cluster is ready.
		// This way the switch may be reverted if the cluster fails to become ready under the new type.
		if switchInProgress && cr.Status.State == apiv1.StateReady {
			if err := r.clearClusterTypeSwitchInProgress(ctx, cr); err != nil {
				return errors.Wrap(err, "clear cluster type switch marker")
			}
		}
		return nil
	}

	// Pause scales the MySQL pods to zero, so no teardown can run at all.
	if cr.Spec.Pause {
		log.Info("Deferring clusterType switch while the cluster is paused",
			"from", observedType, "to", desiredType)
		return nil
	}

	// Switching requires tearing down the existing setup, and that needs the cluster
	// to be ready.
	// But once a cluster is already reported to be in the middle of switching, we ignore
	// any unready status as it could have been caused due to the switch itself and must be retried.
	if !switchInProgress && cr.Status.State != apiv1.StateReady {
		log.Info("Deferring clusterType switch until the cluster is ready",
			"from", observedType, "to", desiredType, "state", cr.Status.State)
		return nil
	}

	log.Info("Switching clusterType", "from", observedType, "to", desiredType)

	// Mark before the first destructive step so a teardown that fails partway is
	// retried regardless of the state the half-torn-down cluster reports.
	if !switchInProgress || observedType == apiv1.ClusterTypeGR {
		if err := r.markClusterTypeSwitchInProgress(ctx, cr, observedType, desiredType, "TeardownStarted"); err != nil {
			return errors.Wrap(err, "mark cluster type switch in progress")
		}
	}

	switch observedType {
	case apiv1.ClusterTypeAsync:
		// orchestrator might start replication again that we'll stop
		// in teardownAsync, so get rid of it first
		orcRemoved, err := r.ensureOrchestratorRemoved(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "remove orchestrator")
		}
		if !orcRemoved {
			log.Info("Waiting for Orchestrator to go away before tearing down async replication")
			return nil
		}

		// Once the StatefulSet has been deleted a retry can no longer query
		// all the pods. Record successful teardown before deleting it.
		cond := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionClusterTypeSwitchInProgress)
		if cond.Reason == asyncReplicationReset {
			break
		}
		done, err := r.teardownAsync(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "teardown async")
		}
		if !done {
			return nil
		}
		if err := r.markClusterTypeSwitchInProgress(ctx, cr, observedType, desiredType, asyncReplicationReset); err != nil {
			return errors.Wrap(err, "record async replication reset")
		}
	case apiv1.ClusterTypeGR:
		if err := r.teardownGR(ctx, cr); err != nil {
			return errors.Wrap(err, "teardown GR")
		}
	default:
		return errors.Errorf("unsupported cluster type: %s", observedType)
	}

	// Delete mysql pods
	if err := r.Delete(ctx, &appsv1.StatefulSet{
		Name:      mysql.Name(cr),
		Namespace: cr.GetNamespace(),
	}); client.IgnoreNotFound(err) != nil {
		return errors.Wrap(err, "delete mysql statefulset")
	}

	// Delete haproxy (if set)
	if cr.Spec.Proxy.HAProxy.Enabled {
		if err := r.Delete(ctx, &appsv1.StatefulSet{
			Name:      haproxy.Name(cr),
			Namespace: cr.GetNamespace(),
		}); client.IgnoreNotFound(err) != nil {
			return errors.Wrap(err, "delete haproxy statefulset")
		}
	}

	// Delete router (if set)
	if cr.Spec.Proxy.Router.Enabled {
		if err := r.Delete(ctx, &appsv1.Deployment{
			Name:      router.Name(cr),
			Namespace: cr.GetNamespace(),
		}); client.IgnoreNotFound(err) != nil {
			return errors.Wrap(err, "delete router deployment")
		}
	}

	if err := r.updateClusterTypeStatus(ctx, cr, desiredType); err != nil {
		return errors.Wrap(err, "record applied cluster type")
	}

	log.Info("Cluster type switch initiated", "to", desiredType)
	return nil
}

// updateClusterTypeStatus records the cluster type the operator has applied. The
// type only ever advances when a switch finishes.
func (r *PerconaServerMySQLReconciler) updateClusterTypeStatus(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	clusterType apiv1.ClusterType,
) error {
	mutate := func(status *apiv1.PerconaServerMySQLStatus) error {
		status.ClusterType = clusterType
		return nil
	}
	if err := writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), mutate); err != nil {
		return errors.Wrap(err, "write cluster type status")
	}
	mutate(&cr.Status) //nolint:errcheck
	return nil
}

func (r *PerconaServerMySQLReconciler) markClusterTypeSwitchInProgress(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	from, to apiv1.ClusterType,
	reason string,
) error {
	cond := metav1.Condition{
		Type:    apiv1.ConditionClusterTypeSwitchInProgress,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: fmt.Sprintf("Switching clusterType from %s to %s", from, to),
	}

	mutate := func(status *apiv1.PerconaServerMySQLStatus) error {
		meta.SetStatusCondition(&status.Conditions, cond)
		return nil
	}

	if err := writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), mutate); err != nil {
		return errors.Wrap(err, "write cluster type switch condition")
	}

	mutate(&cr.Status) //nolint:errcheck
	return nil
}

// setClusterTypeSwitchMessage shows in status what an in-progress switch is
// waiting on. It writes only when the message changes.
func (r *PerconaServerMySQLReconciler) setClusterTypeSwitchMessage(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	message string,
) error {
	cond := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionClusterTypeSwitchInProgress)
	if cond == nil || cond.Message == message {
		return nil
	}
	updated := *cond
	updated.Message = message

	mutate := func(status *apiv1.PerconaServerMySQLStatus) error {
		meta.SetStatusCondition(&status.Conditions, updated)
		return nil
	}
	if err := writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), mutate); err != nil {
		return errors.Wrap(err, "write cluster type switch message")
	}

	mutate(&cr.Status) //nolint:errcheck
	return nil
}

func (r *PerconaServerMySQLReconciler) clearClusterTypeSwitchInProgress(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
) error {
	mutate := func(status *apiv1.PerconaServerMySQLStatus) error {
		meta.RemoveStatusCondition(&status.Conditions, apiv1.ConditionClusterTypeSwitchInProgress)
		return nil
	}

	if err := writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), mutate); err != nil {
		return errors.Wrap(err, "clear cluster type switch condition")
	}

	mutate(&cr.Status) //nolint:errcheck
	return nil
}

func (r *PerconaServerMySQLReconciler) teardownGR(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
) error {
	observed := cr
	cr = cr.DeepCopy()
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR

	operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return errors.Wrap(err, "get operator password")
	}

	// Only a bootstrapped cluster has InnoDB cluster metadata to dissolve. The
	// condition is dropped as soon as the dissolve succeeds, so a teardown that
	// fails further down is not retried against a cluster that is already gone:
	// after the dissolve there is no ONLINE primary left to connect to.
	if meta.IsStatusConditionTrue(cr.Status.Conditions, apiv1.ConditionInnoDBClusterBootstrapped) {
		primary, err := r.getPrimaryPod(ctx, cr)
		if err != nil {
			return errors.Wrap(err, "get primary pod")
		}

		podFQDN := mysql.PodFQDN(cr, primary)
		podUri := mysqlsh.URI(string(apiv1.UserOperator), operatorPass, podFQDN)

		opts := &mysqlsh.ExecOptions{
			Pod:           primary,
			ContainerName: mysql.AppName,
			Client:        r.ClientCmd,
			Stdout:        &bytes.Buffer{},
		}
		mysh, err := mysqlsh.NewWithExec(podUri, opts)
		if err != nil {
			return err
		}

		if err := mysh.DissolveWithExec(ctx); err != nil {
			return errors.Wrap(err, "dissolve GR")
		}

		mutate := func(status *apiv1.PerconaServerMySQLStatus) error {
			meta.RemoveStatusCondition(&status.Conditions, apiv1.ConditionInnoDBClusterBootstrapped)
			return nil
		}
		if err := writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), mutate); err != nil {
			return errors.Wrap(err, "clear innodb cluster bootstrapped condition")
		}
		mutate(&observed.Status) //nolint:errcheck
	}

	pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return errors.Wrap(err, "get pods")
	}

	for i := range pods {
		pod := &pods[i]

		db := database.NewReplicationManager(pod, r.ClientCmd, apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, pod))
		if err := db.ResetGroupReplicationPersistedVars(ctx); err != nil {
			return errors.Wrapf(err, "reset persisted group replication variables on pod %s", pod.Name)
		}
	}

	return nil
}

// ensureOrchestratorRemoved deletes the Orchestrator StatefulSet and reports
// whether its pods are gone. reconcileClusterTypeChange marks the switch in
// progress first, which keeps OrchestratorEnabled false so nothing recreates it
// in between.
func (r *PerconaServerMySQLReconciler) ensureOrchestratorRemoved(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
) (bool, error) {
	if err := r.Delete(ctx, &appsv1.StatefulSet{
		Name:      orchestrator.Name(cr),
		Namespace: cr.GetNamespace(),
	}); client.IgnoreNotFound(err) != nil {
		return false, errors.Wrap(err, "delete orchestrator statefulset")
	}

	pods, err := k8s.PodsByLabels(ctx, r.Client, orchestrator.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return false, errors.Wrap(err, "get orchestrator pods")
	}

	return len(pods) == 0, nil
}

func (r *PerconaServerMySQLReconciler) teardownAsync(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
) (bool, error) {
	if cr.Spec.Orchestrator.Enabled {
		return false, errors.New("cannot switch clusterType from async while orchestrator is enabled; set spec.orchestrator.enabled=false first")
	}

	cr = cr.DeepCopy()
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync

	// A switch can also resize the cluster. The requested size applies to the
	// new GR StatefulSet, so wait for all members of the existing async one.
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: cr.Namespace, Name: mysql.Name(cr)}, sts); err != nil {
		return false, errors.Wrap(err, "get async MySQL StatefulSet")
	}
	if sts.Spec.Replicas == nil || !sts.DeletionTimestamp.IsZero() {
		return false, nil
	}
	expected := int(*sts.Spec.Replicas)

	pods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return false, errors.Wrap(err, "get pods")
	}

	log := logf.FromContext(ctx)
	if len(pods) == 0 || len(pods) != expected {
		log.Info("Waiting for all MySQL pods before switching to GR", "pods", len(pods), "expected", expected)
		return false, nil
	}
	for i := range pods {
		if !pods[i].DeletionTimestamp.IsZero() {
			return false, nil
		}
	}

	operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return false, errors.Wrap(err, "get operator password")
	}

	synced, err := r.checkAsyncReplicasSynced(ctx, cr, pods, operatorPass)
	if err != nil || !synced {
		return false, err
	}

	resetReplication := func(pod *corev1.Pod) error {
		db := database.NewReplicationManager(pod, r.ClientCmd, apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, pod))
		status, _, err := db.ReplicationStatus(ctx)
		if err != nil {
			return errors.Wrapf(err, "get replication status on pod %s", pod.Name)
		}
		if status == database.ReplicationStatusNotInitiated {
			return nil
		}
		if err := db.StopReplication(ctx); err != nil {
			return errors.Wrapf(err, "stop replication on pod %s", pod.Name)
		}
		if err := db.ResetReplication(ctx); err != nil {
			return errors.Wrapf(err, "reset replication on pod %s", pod.Name)
		}
		return nil
	}

	for i, pod := range pods {
		if err := resetReplication(&pods[i]); err != nil {
			return false, errors.Wrapf(err, "reset replication on pod %s", pod.Name)
		}
	}
	return true, nil
}

// checkAsyncReplicasSynced fences writes and checks that all members have the same executed GTIDs.
func (r *PerconaServerMySQLReconciler) checkAsyncReplicasSynced(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	pods []corev1.Pod,
	operatorPass string,
) (bool, error) {
	// Fence every writer before sampling any GTIDs. SET GLOBAL leaves the
	// replication appliers running and doesn't persist across the GR restart.
	for i := range pods {
		pod := &pods[i]
		admin := database.NewAdminManager(pod, r.ClientCmd, apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, pod))
		if err := admin.SetGlobalVariable(ctx, "super_read_only", "ON"); err != nil {
			return false, errors.Wrapf(err, "enable super_read_only on %s", pod.Name)
		}
	}

	// Orchestrator is gone, so we can't ask which pod is the primary, and after
	// a failover it may not be mysql-0. Any pod works as the reference because
	// the comparison requires equality in both directions.
	ref := &pods[0]
	db := database.NewReplicationManager(ref, r.ClientCmd, apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, ref))
	executed, err := db.ExecutedGTIDSet(ctx)
	if err != nil {
		return false, errors.Wrapf(err, "get executed GTIDs on %s", ref.Name)
	}
	for i := 1; i < len(pods); i++ {
		pod := &pods[i]
		db := database.NewReplicationManager(pod, r.ClientCmd, apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, pod))
		equal, err := db.ExecutedGTIDSetEquals(ctx, executed)
		if err != nil {
			return false, errors.Wrapf(err, "compare executed GTIDs on %s", pod.Name)
		}
		if !equal {
			logf.FromContext(ctx).Info("Waiting for async replication to catch up before switching to GR", "reference", ref.Name, "pod", pod.Name)
			msg := fmt.Sprintf("Switching clusterType from %s to %s: waiting for executed GTIDs on %s to match %s",
				apiv1.ClusterTypeAsync, apiv1.ClusterTypeGR, pod.Name, ref.Name)
			if err := r.setClusterTypeSwitchMessage(ctx, cr, msg); err != nil {
				return false, errors.Wrap(err, "report replica catching up")
			}
			return false, nil
		}
	}

	return true, nil
}

func (r *PerconaServerMySQLReconciler) reconcileDatabase(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("reconcileDatabase")

	if cr.PVCResizeInProgress() {
		log.V(1).Info("PVC resize in progress, skipping MySQL reconciliation")
		return nil
	}

	autoConf, err := r.reconcileMySQLAutoConfig(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "reconcile MySQL auto-config")
	}

	stsCR := cr
	if cr.AppliedIsAsync() && cr.OrchestratorEnabled() {
		replicas, err := r.safeMySQLReplicas(ctx, cr, mysql.Name(cr))
		if err != nil {
			return errors.Wrap(err, "mysql replicas")
		}
		if replicas != cr.MySQLSpec().Size {
			stsCR = cr.DeepCopy()
			stsCR.Spec.MySQL.Size = replicas
		}
	}
	component := mysql.Component(*stsCR)

	ensured, err := k8s.EnsureComponent(ctx, r.Client, &component)
	if err != nil {
		return errors.Wrap(err, "ensure component")
	}

	internalSecret := new(corev1.Secret)
	if err := r.Get(ctx, types.NamespacedName{
		Name:      cr.InternalSecretName(),
		Namespace: cr.Namespace,
	}, internalSecret); client.IgnoreNotFound(err) != nil {
		return errors.Wrapf(err, "get internal secret")
	}

	if pmm := cr.Spec.PMM; pmm != nil && pmm.Enabled && !pmm.HasSecret(internalSecret) {
		log.Info(fmt.Sprintf(`Can't enable PMM: either "%s" key doesn't exist in the secrets, or secrets and internal secrets are out of sync`,
			apiv1.UserPMMServerToken), "secrets", cr.Spec.SecretsName, "internalSecrets", cr.InternalSecretName())
	}

	sts := new(appsv1.StatefulSet)
	if err := r.Get(ctx, types.NamespacedName{
		Name:      component.Name(),
		Namespace: cr.Namespace,
	}, sts); err != nil {
		return errors.Wrap(err, "get statefulset")
	}
	if cr.Spec.UpdateStrategy == apiv1.SmartUpdateStatefulSetStrategyType {
		if err := r.smartUpdate(ctx, sts, cr); err != nil {
			return errors.Wrap(err, "smart update")
		}
	}
	if err := r.reconcileMySQLConfig(ctx, cr, sts, autoConf, ensured.PodsRestarting); err != nil {
		return errors.Wrap(err, "reconcile MySQL config")
	}

	if err := r.reconcileTLSReload(ctx, cr, sts); err != nil {
		return errors.Wrap(err, "reconcile TLS reload")
	}

	return nil
}

type Exposer interface {
	Exposed() bool
	Name(index string) string
	Size() int32
	MatchLabels() map[string]string
	Service(name string) *corev1.Service
	SaveOldMeta() bool
}

func (r *PerconaServerMySQLReconciler) reconcileServicePerPod(ctx context.Context, cr *apiv1.PerconaServerMySQL, exposer Exposer) error {
	_ = logf.FromContext(ctx).WithName("reconcileServicePerPod")

	if !exposer.Exposed() {
		return nil
	}

	size := int(exposer.Size())
	svcNames := make(map[string]struct{}, size)
	for i := range size {
		svcName := exposer.Name(strconv.Itoa(i))
		svc := exposer.Service(svcName)
		svcNames[svc.Name] = struct{}{}

		if err := k8s.EnsureService(ctx, r.Client, cr, svc, r.Scheme, exposer.SaveOldMeta()); err != nil {
			return errors.Wrapf(err, "reconcile svc for pod %s", svc.Name)
		}
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) reconcileMySQLServices(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	_ = logf.FromContext(ctx).WithName("reconcileMySQLServices")

	if err := k8s.EnsureService(ctx, r.Client, cr, mysql.UnreadyService(cr), r.Scheme, true); err != nil {
		return errors.Wrap(err, "reconcile unready svc")
	}

	if err := k8s.EnsureService(ctx, r.Client, cr, mysql.HeadlessService(cr), r.Scheme, true); err != nil {
		return errors.Wrap(err, "reconcile headless svc")
	}

	if err := k8s.EnsureService(ctx, r.Client, cr, mysql.ProxyService(cr), r.Scheme, true); err != nil {
		return errors.Wrap(err, "reconcile proxy svc")
	}

	exposer := mysql.Exposer(*cr)
	if err := r.reconcileServicePerPod(ctx, cr, &exposer); err != nil {
		return errors.Wrap(err, "reconcile service per pod")
	}

	if err := r.reconcileAdvertisedAddresses(ctx, cr); err != nil {
		return errors.Wrap(err, "reconcile advertised addresses")
	}

	if cr.Spec.MySQL.ExposePrimary.Enabled {
		if err := k8s.EnsureService(ctx, r.Client, cr, mysql.PrimaryService(cr), r.Scheme, true); err != nil {
			return errors.Wrap(err, "reconcile service for primary mysql")
		}
	}

	return nil
}

// reconcileMySQLAutoConfig reconciles the ConfigMap for MySQL auto-tuning parameters and
// sets read_only=0 for single-node clusters without Orchestrator. It returns the
// configuration it put in the ConfigMap.
func (r *PerconaServerMySQLReconciler) reconcileMySQLAutoConfig(ctx context.Context, cr *apiv1.PerconaServerMySQL) (string, error) {
	log := logf.FromContext(ctx).WithName("reconcileMySQLAutoConfig")
	var err error

	res := cr.Spec.MySQL.Resources
	memory := mysql.EffectiveResource(res, corev1.ResourceMemory)
	cpu := mysql.EffectiveResource(res, corev1.ResourceCPU)

	nn := types.NamespacedName{
		Name:      mysql.AutoConfigMapName(cr),
		Namespace: cr.Namespace,
	}

	currentConfigMap := new(corev1.ConfigMap)
	if err = r.Client.Get(ctx, nn, currentConfigMap); client.IgnoreNotFound(err) != nil {
		return "", errors.Wrapf(err, "get ConfigMap/%s", nn.Name)
	}

	// pausing zeroes the sizes the configuration is derived from
	if cr.Spec.Pause {
		return currentConfigMap.Data[mysql.CustomConfigKey], nil
	}

	setWriteMode := cr.MySQLSpec().Size == 1 && !cr.Spec.Orchestrator.Enabled

	if memory == nil && !setWriteMode {
		exists := true
		if k8serrors.IsNotFound(err) {
			exists = false
		}

		if !exists {
			return "", nil
		}

		if !metav1.IsControlledBy(currentConfigMap, cr) {
			return currentConfigMap.Data[mysql.CustomConfigKey], nil
		}

		if err := r.Client.Delete(ctx, currentConfigMap); err != nil {
			return "", errors.Wrapf(err, "delete ConfigMaps/%s", currentConfigMap.Name)
		}

		log.Info("ConfigMap deleted", "name", currentConfigMap.Name)

		return "", nil
	}

	config := ""

	// for single-node clusters, we need to set read_only=0 if orchestrator is disabled
	if setWriteMode {
		config = "\nsuper_read_only=0\nread_only=0"
	}

	fallbackReason := ""

	if memory != nil {
		var params string

		// the calculator needs a CPU allocation and a version; without them we
		// keep the legacy autotune, recomputed on every pass
		autotune := func(reason string) (string, error) {
			fallbackReason = reason
			return mysql.GetAutoTuneParams(cr, memory)
		}

		version := strings.TrimSpace(cr.Spec.MySQL.AutoConfig.Version)

		var userConfig bool
		userConfig, err = mysql.HasUserConfig(ctx, r.Client, cr)
		if err != nil {
			return "", errors.Wrap(err, "check for a user configuration")
		}

		switch {
		case !cr.Spec.MySQL.AutoConfig.IsEnabled():
			params, err = mysql.GetAutoTuneParams(cr, memory)
		case userConfig:
			params, err = autotune("a user configuration is set")
		case cpu == nil:
			params, err = autotune("autoconfig is enabled but no CPU request/limit is set")
		case version == "":
			// only reachable against an outdated CRD
			params, err = autotune("autoconfig is enabled but mysql.autoConfig.version is not set")
		default:
			var storage int64
			storage, err = dataVolumeCapacity(ctx, r.Client, cr)
			if err != nil {
				return "", errors.Wrap(err, "get data volume capacity")
			}
			if storage == 0 {
				storage = mysql.DataVolumeSize(cr)
			}

			params, err = mysql.GetAutoConfigParams(cr, version, cpu, memory, storage)
			switch {
			case errors.Is(err, mysql.ErrInsufficientStorage):
				r.Recorder.Event(cr, corev1.EventTypeWarning, "AutoConfigInsufficientStorage", err.Error())
				return "", errors.Wrap(err, "calculate autoconfig parameters")
			case err != nil:
				params, err = autotune(err.Error())
			}
		}
		if err != nil {
			log.Error(err, "failed to calculate MySQL tuning parameters, starting without them")
			r.Recorder.Event(cr, corev1.EventTypeWarning, "AutoConfigFailed",
				fmt.Sprintf("failed to calculate MySQL tuning parameters, starting without them: %v", err))
			params = ""
		}
		config += params
	}

	configMap := k8s.ConfigMap(cr, mysql.AutoConfigMapName(cr), mysql.CustomConfigKey, config, naming.ComponentDatabase)
	if !k8s.EqualConfigMaps(currentConfigMap, configMap) {
		if err := k8s.EnsureObjectWithHash(ctx, r.Client, cr, configMap, r.Scheme); err != nil {
			return "", errors.Wrapf(err, "ensure ConfigMap/%s", configMap.Name)
		}
		if fallbackReason != "" {
			log.Info("falling back to autotune", "reason", fallbackReason)
			r.Recorder.Event(cr, corev1.EventTypeWarning, "AutoConfigFallback",
				fmt.Sprintf("falling back to autotune: %s", fallbackReason))
		}
		log.Info("ConfigMap updated", "name", configMap.Name, "data", configMap.Data)
	}
	return config, nil
}

func (r *PerconaServerMySQLReconciler) reconcileOrchestrator(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("reconcileOrchestrator")

	if !cr.OrchestratorEnabled() {
		return nil
	}

	role, binding, sa := orchestrator.RBAC(cr)
	if err := k8s.EnsureObjectWithHash(ctx, r.Client, cr, role, r.Scheme); err != nil {
		return errors.Wrap(err, "create role")
	}
	if err := k8s.EnsureObjectWithHash(ctx, r.Client, cr, sa, r.Scheme); err != nil {
		return errors.Wrap(err, "create service account")
	}
	if err := k8s.EnsureObjectWithHash(ctx, r.Client, cr, binding, r.Scheme); err != nil {
		return errors.Wrap(err, "create role binding")
	}

	configMap, err := orchestrator.ConfigMap(cr)
	if err != nil {
		return errors.Wrap(err, "get orchestrator config")
	}

	currentConfigMap := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(configMap), currentConfigMap); client.IgnoreNotFound(err) != nil {
		return errors.Wrap(err, "get config map")
	}

	if !k8s.EqualConfigMaps(currentConfigMap, configMap) {
		if err := k8s.EnsureObjectWithHash(ctx, r.Client, cr, configMap, r.Scheme); err != nil {
			return errors.Wrap(err, "reconcile ConfigMap")
		}
		log.Info("ConfigMap updated", "name", configMap.Name, "data", configMap.Data)
	}

	existingNodes := []string{}
	if len(currentConfigMap.Data) != 0 {
		existingNodes, err = orchestrator.ExistingNodes(currentConfigMap)
		if err != nil {
			return errors.Wrap(err, "get existing nodes")
		}
	}

	component := orchestrator.Component(*cr)
	if _, err := k8s.EnsureComponent(ctx, r.Client, &component); err != nil {
		return errors.Wrap(err, "ensure component")
	}
	if cr.CompareVersion("1.3.0") >= 0 && cr.Spec.UpdateStrategy == apiv1.SmartUpdateStatefulSetStrategyType {
		sts := new(appsv1.StatefulSet)
		if err := r.Get(ctx, types.NamespacedName{Name: component.Name(), Namespace: cr.Namespace}, sts); err != nil {
			return errors.Wrap(err, "get statefulset")
		}
		if err := r.smartUpdate(ctx, sts, cr); err != nil {
			return errors.Wrap(err, "smart update")
		}
	}

	raftNodes := orchestrator.RaftNodes(cr)
	if len(existingNodes) == 0 || len(existingNodes) == len(raftNodes) {
		return nil
	}

	orcPod, err := getReadyOrcPod(ctx, r.Client, cr)
	if err != nil {
		return nil
	}
	g, gCtx := errgroup.WithContext(ctx)

	if len(raftNodes) > len(existingNodes) {
		newPeers := util.Difference(raftNodes, existingNodes)

		for _, peer := range newPeers {
			p := peer
			g.Go(func() error {
				return orchestrator.AddPeer(gCtx, r.ClientCmd, orcPod, p)
			})
		}

		if err := g.Wait(); err != nil && !cr.Spec.Pause {
			log.Error(err, "Orchestrator add peers", "peers", newPeers)
		}
	} else {
		oldPeers := util.Difference(existingNodes, raftNodes)

		for _, peer := range oldPeers {
			p := peer
			g.Go(func() error {
				return orchestrator.RemovePeer(gCtx, r.ClientCmd, orcPod, p)
			})
		}

		if err := g.Wait(); err != nil && !cr.Spec.Pause {
			log.Error(err, "Orchestrator remove peers", "peers", oldPeers)
		}
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) reconcileOrchestratorServices(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if err := k8s.EnsureService(ctx, r.Client, cr, orchestrator.Service(cr), r.Scheme, true); err != nil {
		return errors.Wrap(err, "reconcile Service")
	}

	exposer := orchestrator.Exposer(*cr)
	if err := r.reconcileServicePerPod(ctx, cr, &exposer); err != nil {
		return errors.Wrap(err, "reconcile service per pod")
	}
	return nil
}

func (r *PerconaServerMySQLReconciler) reconcileInternalHAProxyConfigMap(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if cr.CompareVersion("1.2.0") < 0 {
		return nil
	}

	cm := &corev1.ConfigMap{
		Name:      naming.InternalHAProxyConfigMapName(cr.Name),
		Namespace: cr.Namespace,
	}

	data := map[string]string{
		"is_clusterset_replica": "0",
	}
	if cond := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionClusterSetMember); cond != nil &&
		cond.Reason == apiv1.ClusterSetMemberReasonReplica {
		data["is_clusterset_replica"] = "1"
	}
	// legacy condition, preserved for backward compatibility
	if meta.IsStatusConditionTrue(cr.Status.Conditions, apiv1.ConditionClusterSetReplicationRunning) {
		data["is_clusterset_replica"] = "1"
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		if err := controllerutil.SetControllerReference(cr, cm, r.Scheme); err != nil {
			return errors.Wrap(err, "set controller reference")
		}
		cm.Labels = cr.GlobalLabels()
		cm.Annotations = cr.GlobalAnnotations()
		cm.Data = data
		return nil
	}); err != nil {
		return errors.Wrapf(err, "create or update ConfigMap/%s", cm.Name)
	}
	return nil
}

func (r *PerconaServerMySQLReconciler) reconcileHAProxy(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("reconcileHAProxy")

	if !cr.HAProxyEnabled() {
		return nil
	}

	nn := types.NamespacedName{Namespace: cr.Namespace, Name: mysql.PodName(cr, 0)}
	firstMySQLPodReady, err := k8s.IsPodWithNameReady(ctx, r.Client, nn)
	if err != nil {
		return errors.Wrapf(err, "check if pod %s ready", nn.String())
	}

	if !firstMySQLPodReady && !cr.Spec.Pause {
		log.V(1).Info("Waiting for pod to be ready", "pod", nn.Name)
		return nil
	}

	if err := r.reconcileInternalHAProxyConfigMap(ctx, cr); err != nil {
		return errors.Wrap(err, "reconcile internal HAProxy config map")
	}

	component := haproxy.Component(*cr)
	if _, err := k8s.EnsureComponent(ctx, r.Client, &component); err != nil {
		return errors.Wrap(err, "ensure component")
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) reconcileServices(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if err := r.reconcileMySQLServices(ctx, cr); err != nil {
		return errors.Wrap(err, "reconcile MySQL services")
	}

	if cr.OrchestratorEnabled() {
		if err := r.reconcileOrchestratorServices(ctx, cr); err != nil {
			return errors.Wrap(err, "reconcile Orchestrator services")
		}
	}

	if cr.HAProxyEnabled() {
		internalSecret := new(corev1.Secret)
		nn := types.NamespacedName{Name: cr.InternalSecretName(), Namespace: cr.Namespace}
		err := r.Client.Get(ctx, nn, internalSecret)
		if client.IgnoreNotFound(err) != nil {
			return errors.Wrapf(err, "get Secret/%s", nn.Name)
		}

		expose := cr.Spec.Proxy.HAProxy.Expose
		if err := k8s.EnsureService(ctx, r.Client, cr, haproxy.Service(cr, internalSecret), r.Scheme, expose.SaveOldMeta()); err != nil {
			return errors.Wrap(err, "reconcile HAProxy svc")
		}
	}

	if cr.RouterEnabled() {
		expose := cr.Spec.Proxy.Router.Expose
		if err := k8s.EnsureService(ctx, r.Client, cr, router.Service(cr), r.Scheme, expose.SaveOldMeta()); err != nil {
			return errors.Wrap(err, "reconcile router svc")
		}
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) reconcileReplication(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("reconcileReplication")

	if err := r.reconcileGroupReplication(ctx, cr); err != nil {
		return errors.Wrap(err, "reconcile group replication")
	}

	if !cr.OrchestratorEnabled() || cr.Spec.Orchestrator.Size <= 0 {
		return nil
	}

	sts := &appsv1.StatefulSet{}
	// no need to set init image since we're just getting obj from API
	if err := r.Get(ctx, client.ObjectKeyFromObject(orchestrator.StatefulSet(cr, "", "", "")), sts); err != nil {
		return client.IgnoreNotFound(err)
	}

	if sts.Status.ReadyReplicas == 0 {
		log.Info("orchestrator is not ready. skip", "ready", sts.Status.ReadyReplicas)
		return nil
	}

	pod, err := getReadyOrcPod(ctx, r.Client, cr)
	if err != nil {
		return nil
	}

	mysqlPods, err := k8s.PodsByLabels(ctx, r.Client, mysql.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return errors.Wrap(err, "get mysql pods")
	}

	err = r.discoverAnyInstance(ctx, cr, pod, mysqlPods)
	if err != nil && (!mysqlUnreachable(err) || !r.readOnlyPrimaryReachable(ctx, cr, pod)) {
		switch {
		case errors.Is(err, errNoBootstrappedMySQL):
			log.Info("mysql is not ready, no bootstrapped pod. skip")
			return nil
		case errors.Is(err, orchestrator.ErrUnauthorized):
			log.Info("mysql is not ready, unauthorized orchestrator discover response. skip")
			return nil
		case errors.Is(err, orchestrator.ErrEmptyResponse):
			log.Info("mysql is not ready, empty orchestrator discover response. skip")
			return nil
		case errors.Is(err, orchestrator.ErrBadConn):
			log.Info("mysql is not ready, bad connection. skip")
			return nil
		case errors.Is(err, orchestrator.ErrNoSuchHost):
			log.Info("mysql is not ready, host not found. skip")
			return nil
		case errors.Is(err, orchestrator.ErrTimeout):
			log.Info("mysql is not ready, connection timeout. skip")
			return nil
		case errors.Is(err, orchestrator.ErrConnectionRefused):
			log.Info("mysql is not ready, connection refused. skip")
			return nil
		case errors.Is(err, orchestrator.ErrServerShutdown):
			log.Info("mysql is not ready, shutting down. skip")
			return nil
		case errors.Is(err, orchestrator.ErrContainerNotFound):
			log.Info("orchestrator is not ready, container not found. skip")
			return nil
		default:
			return errors.Wrap(err, "failed to discover cluster")
		}
	}

	cluster, err := orchestrator.ResolveCluster(ctx, r.ClientCmd, pod, cr.ClusterHint())
	if err != nil {
		if errors.Is(err, orchestrator.ErrSplitTopology) {
			log.Info("Split topology detected, starting recovery")
			return r.recoverAsyncSplitTopology(ctx, cr, pod)
		}
		return errors.Wrap(err, "resolve cluster")
	}

	primary, err := orchestrator.ClusterPrimary(ctx, r.ClientCmd, pod, cluster)
	if err != nil {
		return errors.Wrap(err, "get cluster primary")
	}
	if primary.Alias == "" {
		log.Info("Mysql is not ready, orchestrator cluster primary alias is empty. skip")
		return nil
	}

	if primaryNeedsWriteable(cr, primary) {
		log.Info("Making primary writable", "primary", primary.Key.Hostname)
		if err := r.makePrimaryWriteable(ctx, pod, primary, mysqlPods); err != nil {
			return err
		}
	}

	clusterInstances, err := orchestrator.Cluster(ctx, r.ClientCmd, pod, cluster)
	if err != nil {
		return errors.Wrap(err, "get cluster instances")
	}

	// orchestrator's post hook labels the primary after each recovery, but a
	// single pod has none, and a label that failed once is never retried
	if stillPrimary(primary, clusterInstances) {
		if err := r.ensurePrimaryLabel(ctx, mysqlPods, primary.Alias); err != nil {
			return errors.Wrap(err, "ensure primary label")
		}
	}

	// a takeover may have replaced the primary since it was read
	if current := findInstance(primary.Key, clusterInstances); current != nil {
		if err := r.reconcileStoppedReceivers(ctx, cr, pod, current, clusterInstances); err != nil {
			return errors.Wrap(err, "reconcile stopped receivers")
		}

		if cr.MySQLSpec().Size > 1 && current.ReadOnly {
			if err := r.reconcileReadOnlyPrimary(ctx, cr, pod, current, clusterInstances, mysqlPods); err != nil {
				return errors.Wrap(err, "reconcile read-only primary")
			}
		}
	}

	r.discoverMissingInstances(ctx, cr, pod, clusterInstances, mysqlPods)

	// In the case of a cluster downscale, we need to forget replicas that are not part of the cluster
	if len(clusterInstances) > int(cr.MySQLSpec().Size) {
		log.Info("Detected possible downscale, checking for replicas to forget")

		podSet := make(map[string]struct{}, len(mysqlPods))
		for _, p := range mysqlPods {
			podSet[p.Name] = struct{}{}
		}
		for _, instance := range clusterInstances {
			if _, ok := podSet[instance.Alias]; ok {
				continue
			}

			log.Info("Forgeting replica", "replica", instance.Alias)
			err := orchestrator.ForgetInstance(ctx, r.ClientCmd, pod, instance.Alias, int(instance.Key.Port))
			if err != nil {
				return errors.Wrapf(err, "forget replica %s", instance.Alias)
			}
		}
	}

	return nil
}

var errNoBootstrappedMySQL = errors.New("no bootstrapped mysql pod")

// mysqlUnreachable tells whether discovery failed because no mysql was up to
// answer, not because orchestrator was turned away or failed itself
func mysqlUnreachable(err error) bool {
	return errors.Is(err, errNoBootstrappedMySQL) ||
		errors.Is(err, orchestrator.ErrBadConn) ||
		errors.Is(err, orchestrator.ErrNoSuchHost) ||
		errors.Is(err, orchestrator.ErrTimeout) ||
		errors.Is(err, orchestrator.ErrConnectionRefused) ||
		errors.Is(err, orchestrator.ErrServerShutdown)
}

// discoverAnyInstance makes sure orchestrator knows at least one instance.
// pods are discovered by their own address, not the service: orchestrator
// caches the pod behind the service name for an hour and keeps dialing it,
// even while that pod is down and others are up
func (r *PerconaServerMySQLReconciler) discoverAnyInstance(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	orcPod *corev1.Pod,
	pods []corev1.Pod,
) error {
	log := logf.FromContext(ctx).WithName("discoverAnyInstance")

	err := errNoBootstrappedMySQL
	for i := range pods {
		if !bootstrapped(pods[i]) {
			continue
		}

		err = orchestrator.Discover(ctx, r.ClientCmd, orcPod, mysql.PodFQDN(cr, &pods[i]), mysql.DefaultPort)
		if err == nil {
			return nil
		}
		log.Info("Failed to discover instance, trying the next one", "instance", pods[i].Name, "error", err.Error())
	}

	return err
}

// discoverMissingInstances registers the pods orchestrator does not know about.
func (r *PerconaServerMySQLReconciler) discoverMissingInstances(
	ctx context.Context,
	cr *apiv1.PerconaServerMySQL,
	orcPod *corev1.Pod,
	instances []*orchestrator.Instance,
	pods []corev1.Pod,
) {
	log := logf.FromContext(ctx).WithName("discoverMissingInstances")

	known := make(map[string]struct{}, len(instances))
	for _, instance := range instances {
		known[instance.Alias] = struct{}{}
	}

	for _, p := range pods {
		if _, ok := known[p.Name]; ok {
			continue
		}

		if !bootstrapped(p) {
			continue
		}

		host := fmt.Sprintf("%s.%s.%s", p.Name, mysql.ServiceName(cr), cr.Namespace)

		if err := orchestrator.Discover(ctx, r.ClientCmd, orcPod, host, mysql.DefaultPort); err != nil {
			log.Info("Failed to discover instance, will retry", "instance", p.Name, "error", err.Error())
			continue
		}

		log.Info("Discovered instance orchestrator was missing", "instance", p.Name)
	}
}

// bootstrapped reports whether the pod's mysql container passed its startup probe.
func bootstrapped(pod corev1.Pod) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == mysql.AppName {
			return status.Started != nil && *status.Started
		}
	}

	return false
}

func (r *PerconaServerMySQLReconciler) reconcileGroupReplication(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.AppliedIsGR() {
		return nil
	}

	if err := r.reconcileBootstrapStatus(ctx, cr); err != nil {
		return errors.Wrap(err, "reconcile bootstrap status")
	}

	if err := r.rescanClusterIfNeeded(ctx, cr); err != nil {
		return errors.Wrap(err, "rescan cluster if needed")
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) reconcileBootstrapStatus(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("Bootstrap")

	if cr.Status.MySQL.Ready == 0 || cr.Status.MySQL.Ready != cr.Spec.MySQL.Size {
		log.V(1).Info("Waiting for all MySQL pods to be ready", "ready", cr.Status.MySQL.Ready, "expected", cr.Spec.MySQL.Size)
		return nil
	}

	pod, err := mysql.GetReadyPod(ctx, r.Client, cr)
	if err != nil {
		if errors.Is(err, mysql.ErrNoReadyPods) {
			return nil
		}
		return errors.Wrap(err, "get ready mysql pod")
	}

	operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return errors.Wrap(err, "get operator password")
	}

	db := database.NewReplicationManager(pod, r.ClientCmd, apiv1.UserOperator, operatorPass, mysql.ServiceName(cr))
	cond := meta.FindStatusCondition(cr.Status.Conditions, apiv1.ConditionInnoDBClusterBootstrapped)
	if cond == nil || cond.Status == metav1.ConditionFalse {
		exists, err := db.CheckIfClusterMetadataDBExists(ctx)
		if err != nil || !exists {
			log.V(1).Info("InnoDB cluster is not created yet")
			return nil
		}

		if err := writeStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), func(status *apiv1.PerconaServerMySQLStatus) error {
			meta.SetStatusCondition(&status.Conditions, metav1.Condition{
				Type:   apiv1.ConditionInnoDBClusterBootstrapped,
				Status: metav1.ConditionTrue,
				Reason: apiv1.ConditionInnoDBClusterBootstrapped,
				Message: fmt.Sprintf("InnoDB cluster successfully bootstrapped with %d nodes",
					cr.MySQLSpec().Size),
			})
			return nil
		}); err != nil {
			return errors.Wrap(err, "write status")
		}

		err = wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 10*time.Second, false,
			func(ctx context.Context) (bool, error) {
				cr, err = k8s.GetCRWithDefaults(ctx, r.Client, client.ObjectKeyFromObject(cr), r.ServerVersion)
				if err != nil {
					return false, err
				}
				cond := meta.FindStatusCondition(cr.Status.Conditions,
					apiv1.ConditionInnoDBClusterBootstrapped)
				return cond != nil, nil
			})
		if err != nil {
			return errors.Wrap(err, "wait for cached cr to updated with condition")
		}

		return nil
	}

	if exists, err := db.CheckIfClusterMetadataDBExists(ctx); err != nil || !exists {
		return errors.Wrap(err, "InnoDB cluster is already bootstrapped, but failed to check its status")
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) rescanClusterIfNeeded(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	_, ok := cr.Annotations[string(naming.AnnotationRescanNeeded)]
	if !ok {
		return nil
	}

	log := logf.FromContext(ctx)

	pod, err := mysql.GetReadyPod(ctx, r.Client, cr)
	if err != nil {
		if errors.Is(err, mysql.ErrNoReadyPods) {
			return nil
		}
		return errors.Wrap(err, "get ready mysql pod")
	}

	operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return errors.Wrap(err, "get operator password")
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
		return err
	}

	err = k8sretry.OnError(k8sretry.DefaultBackoff, func(err error) bool { return true }, func() error {
		if cr.Status.CompareMySQLVersion("8.4") < 0 {
			return msh.Rescan80WithExec(ctx, cr.InnoDBClusterName())
		}

		return msh.Rescan84WithExec(ctx, cr.InnoDBClusterName())
	})
	if err != nil {
		return errors.Wrap(err, "start rescan")
	}

	log.Info("Cluster rescan started", "pod", pod.Name, "cluster", cr.InnoDBClusterName())

	err = k8s.DeannotateObject(ctx, r.Client, cr, naming.AnnotationRescanNeeded)
	if err != nil {
		return errors.Wrap(err, "remove rescan-needed annotation")
	}

	return nil
}

// cleanupOutdatedServices removes outdated services that are no longer needed.
func (r *PerconaServerMySQLReconciler) cleanupOutdatedServices(ctx context.Context, exposer Exposer, ns string) error {
	log := logf.FromContext(ctx).WithName("cleanupOutdatedServices")
	size := int(exposer.Size())
	svcNames := make(map[string]struct{}, size)
	for i := range size {
		svcName := exposer.Name(strconv.Itoa(i))
		svc := exposer.Service(svcName)
		svcNames[svc.Name] = struct{}{}

		if !exposer.Exposed() {
			if err := r.Client.Delete(ctx, svc); err != nil && !k8serrors.IsNotFound(err) {
				return errors.Wrapf(err, "delete svc for pod %s", svc.Name)
			}
		}
	}

	svcLabels := exposer.MatchLabels()
	svcLabels[naming.LabelExposed] = "true"
	services, err := k8s.ServicesByLabels(ctx, r.Client, svcLabels, ns)
	if err != nil {
		return errors.Wrap(err, "get exposed services")
	}

	for _, svc := range services {
		if _, ok := svcNames[svc.Name]; ok {
			continue
		}

		log.Info("Deleting outdated service", "service", svc.Name)
		if err := r.Client.Delete(ctx, &svc); err != nil && !k8serrors.IsNotFound(err) {
			return errors.Wrapf(err, "delete Service/%s", svc.Name)
		}
	}

	return nil
}

// cleanupOutdatedGRPrimaryService cleans up the outdated mysql primary service when group replication is enabled.
func (r *PerconaServerMySQLReconciler) cleanupOutdatedGRPrimaryService(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.AppliedIsGR() {
		return nil
	}
	if !cr.Spec.MySQL.ExposePrimary.Enabled {
		svcName := mysql.PrimaryServiceName(cr)
		svc := corev1.Service{}
		if err := r.Get(ctx, types.NamespacedName{Name: svcName, Namespace: cr.Namespace}, &svc); err == nil {
			if err := r.Delete(ctx, &svc); err != nil && !k8serrors.IsNotFound(err) {
				return errors.Wrapf(err, "error while deleting primary service %s", svc.Name)
			}
		}
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) cleanupMysql(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.Spec.Pause {
		mysqlExposer := mysql.Exposer(*cr)
		if err := r.cleanupOutdatedServices(ctx, &mysqlExposer, cr.Namespace); err != nil {
			return errors.Wrap(err, "cleanup MySQL services")
		}
		if err := r.cleanupOutdatedGRPrimaryService(ctx, cr); err != nil {
			return errors.Wrap(err, "cleanup outdated MySQL primary service")
		}
	}
	return nil
}

func (r *PerconaServerMySQLReconciler) cleanupOrchestrator(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	orcExposer := orchestrator.Exposer(*cr)

	if !cr.OrchestratorEnabled() {
		if err := r.Delete(ctx, orchestrator.StatefulSet(cr, "", "", "")); err != nil && !k8serrors.IsNotFound(err) {
			return errors.Wrap(err, "failed to delete orchestrator statefulset")
		}

		if err := r.cleanupOutdatedServices(ctx, &orcExposer, cr.Namespace); err != nil {
			return errors.Wrap(err, "cleanup Orchestrator services")
		}

		return nil
	}

	if cr.Spec.Pause {
		return nil
	}

	svcLabels := orcExposer.MatchLabels()
	svcLabels[naming.LabelExposed] = "true"
	services, err := k8s.ServicesByLabels(ctx, r.Client, svcLabels, cr.Namespace)
	if err != nil {
		return errors.Wrap(err, "get exposed services")
	}

	if len(services) == int(orcExposer.Size()) {
		return nil
	}

	outdatedSvcs := make(map[string]struct{}, len(services))
	for i := len(services) - 1; i >= int(orcExposer.Size()); i-- {
		outdatedSvcs[orchestrator.PodName(cr, i)] = struct{}{}
	}

	for _, svc := range services {
		if _, ok := outdatedSvcs[svc.Name]; !ok {
			continue
		}

		logf.FromContext(ctx).Info("Deleting outdated orchestrator service", "service", svc.Name)
		if err := r.Client.Delete(ctx, &svc); err != nil && !k8serrors.IsNotFound(err) {
			return errors.Wrapf(err, "delete Service/%s", svc.Name)
		}
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) cleanupProxies(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.RouterEnabled() {
		if err := r.Delete(ctx, router.Deployment(cr, "", "", "")); err != nil && !k8serrors.IsNotFound(err) {
			return errors.Wrap(err, "failed to delete router deployment")
		}

		if err := r.Delete(ctx, router.Service(cr)); err != nil && !k8serrors.IsNotFound(err) {
			return errors.Wrap(err, "failed to delete router service")
		}
	}

	if !cr.HAProxyEnabled() {
		if err := r.Delete(ctx, haproxy.StatefulSet(cr, "", "", "", nil)); err != nil && !k8serrors.IsNotFound(err) {
			return errors.Wrap(err, "failed to delete haproxy statefulset")
		}

		if err := r.Delete(ctx, haproxy.Service(cr, nil)); err != nil && !k8serrors.IsNotFound(err) {
			return errors.Wrap(err, "failed to delete haproxy service")
		}

		if err := r.Delete(ctx, &corev1.ConfigMap{
			Name:      naming.InternalHAProxyConfigMapName(cr.Name),
			Namespace: cr.GetNamespace(),
		}); client.IgnoreNotFound(err) != nil {
			return errors.Wrap(err, "failed to delete internal HAProxy config map")
		}
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) reconcileMySQLRouter(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	log := logf.FromContext(ctx).WithName("reconcileMySQLRouter")

	if !cr.RouterEnabled() {
		return nil
	}

	if cr.Spec.Proxy.Router.Size > 0 {
		if cr.Status.MySQL.Ready != cr.Spec.MySQL.Size {
			log.V(1).Info("Waiting for MySQL pods to be ready")
			return nil
		}

		pod, err := mysql.GetReadyPod(ctx, r.Client, cr)
		if err != nil {
			if errors.Is(err, mysql.ErrNoReadyPods) {
				return nil
			}
			return errors.Wrap(err, "get ready mysql pod")
		}

		operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
		if err != nil {
			return errors.Wrap(err, "get operator password")
		}

		db := database.NewReplicationManager(pod, r.ClientCmd, apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, pod))
		if exist, err := db.CheckIfClusterMetadataDBExists(ctx); err != nil || !exist {
			log.V(1).Info("Waiting for InnoDB Cluster", "cluster", cr.Name)
			return nil
		}
	}

	component := router.Component(*cr)
	if _, err := k8s.EnsureComponent(ctx, r.Client, &component); err != nil {
		return errors.Wrap(err, "ensure component")
	}

	return nil
}

func binlogServerSSLConfig(sslMode string) *binlogserver.ConnectionSSL {
	ssl := &binlogserver.ConnectionSSL{Mode: sslMode}
	if sslMode != "disabled" {
		ssl.CA = path.Join(binlogserver.TLSMountPath, "ca.crt")
		ssl.Cert = path.Join(binlogserver.TLSMountPath, "tls.crt")
		ssl.Key = path.Join(binlogserver.TLSMountPath, "tls.key")
	}
	return ssl
}

func (r *PerconaServerMySQLReconciler) reconcileBinlogServer(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.PiTREnabled() || cr.Spec.Pause {
		return nil
	}

	logger := logf.FromContext(ctx).WithName("BinlogServer")

	if cr.BinlogPurgeInProgress() {
		logger.V(1).Info("Binlog purge is in progress, binlog server is stopped")
		return nil
	}

	config, err := binlogserver.GetConfiguration(ctx, r.Client, cr, cr.Spec.Backup.PiTR.BinlogServer)
	if err != nil {
		if errors.Is(err, binlogserver.ErrNoCredentials) {
			logger.Info("setting spec.backup.pitr.binlogServer.storage.s3.credentialsSecret is required to upload binlogs to s3")
			return nil
		}
		return errors.Wrap(err, "configuration from spec")
	}

	configSecret := corev1.Secret{
		Name:        binlogserver.ConfigSecretName(cr),
		Namespace:   cr.Namespace,
		Labels:      cr.GlobalLabels(),
		Annotations: cr.GlobalAnnotations(),

		Data: make(map[string][]byte),
	}

	configBytes, err := json.Marshal(config)
	if err != nil {
		return errors.Wrap(err, "marshal binlog server config")
	}

	configSecret.Data[binlogserver.ConfigKey] = configBytes
	if err := k8s.EnsureObjectWithHash(ctx, r.Client, cr, &configSecret, r.Scheme); err != nil {
		return errors.Wrap(err, "reconcile secret")
	}

	if cr.Status.MySQL.Ready < 1 {
		logger.V(1).Info("Waiting for at least one MySQL pod to be ready")
		return nil
	}

	if len(cr.Status.Host) == 0 {
		logger.V(1).Info("Waiting for .status.host to be populated")
		return nil
	}

	initImage, err := k8s.InitImage(ctx, r.Client, cr, &cr.Spec.Backup.PiTR.BinlogServer.PodSpec)
	if err != nil {
		return errors.Wrap(err, "get init image")
	}

	err = k8s.EnsureObjectWithHash(ctx, r.Client, cr, binlogserver.StatefulSet(cr, cr.Spec.Backup.PiTR.BinlogServer, binlogserver.MatchLabels(cr), initImage, fmt.Sprintf("%x", md5.Sum(configBytes)), ""), r.Scheme)
	if err != nil {
		return errors.Wrap(err, "reconcile statefulset")
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) cleanupBinlogServer(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if cr.PiTREnabled() && !cr.Spec.Pause {
		return nil
	}

	if err := r.Delete(ctx, &appsv1.StatefulSet{
		Name:      binlogserver.Name(cr),
		Namespace: cr.Namespace,
	}); err != nil && !k8serrors.IsNotFound(err) {
		return errors.Wrap(err, "failed to delete binlog server statefulset")
	}

	if err := r.Delete(ctx, &corev1.Secret{
		Name:      binlogserver.ConfigSecretName(cr),
		Namespace: cr.Namespace,
	}); err != nil && !k8serrors.IsNotFound(err) {
		return errors.Wrap(err, "failed to delete binlog server config secret")
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) cleanupOutdated(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if err := r.cleanupMysql(ctx, cr); err != nil {
		return errors.Wrap(err, "cleanup mysql")
	}

	if err := r.cleanupOrchestrator(ctx, cr); err != nil {
		return errors.Wrap(err, "cleanup orchestrator")
	}

	if err := r.cleanupProxies(ctx, cr); err != nil {
		return errors.Wrap(err, "cleanup proxies")
	}

	if err := r.cleanupBinlogServer(ctx, cr); err != nil {
		return errors.Wrap(err, "cleanup binlog server")
	}

	return nil
}

func (r *PerconaServerMySQLReconciler) getPrimaryFromOrchestrator(ctx context.Context, cr *apiv1.PerconaServerMySQL) (*orchestrator.Instance, error) {
	log := logf.FromContext(ctx)
	pod, err := getReadyOrcPod(ctx, r.Client, cr)
	if err != nil {
		return nil, err
	}
	cluster, err := orchestrator.ResolveCluster(ctx, r.ClientCmd, pod, cr.ClusterHint())
	if err != nil {
		return nil, errors.Wrap(err, "resolve cluster")
	}
	primary, err := orchestrator.ClusterPrimary(ctx, r.ClientCmd, pod, cluster)
	if err != nil {
		return nil, errors.Wrap(err, "get cluster primary")
	}

	if primary.Key.Hostname == "" {
		primary.Key.Hostname = fmt.Sprintf("%s.%s.%s", primary.Alias, mysql.ServiceName(cr), cr.Namespace)
		log.V(1).Info("Primary hostname was empty, constructed FQDN", "hostname", primary.Key.Hostname)
	}

	return primary, nil
}

func (r *PerconaServerMySQLReconciler) getPrimaryFromGR(ctx context.Context, cr *apiv1.PerconaServerMySQL) (string, error) {
	operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return "", errors.Wrap(err, "get operator password")
	}

	pod, err := mysql.GetReadyPod(ctx, r.Client, cr)
	if err != nil {
		return "", errors.Wrap(err, "get ready mysql pod")
	}

	um := database.NewReplicationManager(pod, r.ClientCmd, apiv1.UserOperator, operatorPass, mysql.PodFQDN(cr, pod))

	return um.GetGroupReplicationPrimary(ctx)
}

func (r *PerconaServerMySQLReconciler) getPrimaryHost(ctx context.Context, cr *apiv1.PerconaServerMySQL) (string, error) {
	log := logf.FromContext(ctx).WithName("getPrimaryHost")

	if cr.AppliedIsGR() {
		return r.getPrimaryFromGR(ctx, cr)
	}

	primary, err := r.getPrimaryFromOrchestrator(ctx, cr)
	if err != nil {
		return "", errors.Wrap(err, "get cluster primary")
	}
	log.V(1).Info("Cluster primary from orchestrator", "primary", primary)

	return primary.Key.Hostname, nil
}

func (r *PerconaServerMySQLReconciler) getPrimaryPod(ctx context.Context, cr *apiv1.PerconaServerMySQL) (*corev1.Pod, error) {
	primaryHost, err := r.getPrimaryHost(ctx, cr)
	if err != nil {
		return nil, errors.Wrap(err, "get primary host")
	}

	podName, err := r.memberPodName(ctx, cr, primaryHost)
	if err != nil {
		return nil, errors.Wrapf(err, "get pod name from %s", primaryHost)
	}

	primPod := &corev1.Pod{}
	if err := r.Get(ctx, types.NamespacedName{Name: podName, Namespace: cr.Namespace}, primPod); err != nil {
		return nil, errors.Wrapf(err, "get primary pod %s", podName)
	}

	return primPod, nil
}

func (r *PerconaServerMySQLReconciler) stopAsyncReplication(ctx context.Context, cr *apiv1.PerconaServerMySQL, primary *orchestrator.Instance) error {
	log := logf.FromContext(ctx).WithName("stopAsyncReplication")

	orcPod, err := getReadyOrcPod(ctx, r.Client, cr)
	if err != nil {
		return err
	}

	operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return errors.Wrap(err, "get operator password")
	}

	g, gCtx := errgroup.WithContext(context.Background())
	for _, replica := range primary.Replicas {
		hostname := replica.Hostname
		port := replica.Port
		g.Go(func() error {
			idx, err := getPodIndexFromHostname(hostname)
			if err != nil {
				return err
			}

			pod, err := mysql.GetPod(ctx, r.Client, cr, idx)
			if err != nil {
				return err
			}
			repDb := database.NewReplicationManager(pod, r.ClientCmd, apiv1.UserOperator, operatorPass, hostname)

			if err := orchestrator.StopReplication(gCtx, r.ClientCmd, orcPod, hostname, port); err != nil {
				return errors.Wrapf(err, "stop replica %s", hostname)
			}

			status, _, err := repDb.ReplicationStatus(ctx)
			if err != nil {
				return errors.Wrapf(err, "get replication status of %s", hostname)
			}

			for status == database.ReplicationStatusActive {
				time.Sleep(250 * time.Millisecond)
				status, _, err = repDb.ReplicationStatus(ctx)
				if err != nil {
					return errors.Wrapf(err, "get replication status of %s", hostname)
				}
			}

			log.V(1).Info("Stopped replication on replica", "hostname", hostname, "port", port)

			return nil
		})
	}

	return errors.Wrap(g.Wait(), "stop replication on replicas")
}

func asyncSourceEnvValues(cr *apiv1.PerconaServerMySQL) (uint32, uint32, error) {
	sourceRetryCount := mysql.DefaultAsyncSourceRetryCount
	sourceConnectRetry := mysql.DefaultAsyncSourceConnectRetry
	var err error
	for _, env := range cr.Spec.MySQL.Env {
		switch env.Name {
		case naming.EnvAsyncSourceRetryCount:
			sourceRetryCount, err = strconv.Atoi(env.Value)
		case naming.EnvAsyncSourceConnectRetry:
			sourceConnectRetry, err = strconv.Atoi(env.Value)
		}
		if err != nil {
			return 0, 0, errors.Wrapf(err, "failed to parse %s env var", env.Name)
		}
	}

	if sourceRetryCount < 0 {
		return 0, 0, errors.Errorf("%s should be a positive value", naming.EnvAsyncSourceRetryCount)
	}
	if sourceConnectRetry < 0 {
		return 0, 0, errors.Errorf("%s should be a positive value", naming.EnvAsyncSourceConnectRetry)
	}

	return uint32(sourceRetryCount), uint32(sourceConnectRetry), nil
}

func (r *PerconaServerMySQLReconciler) startAsyncReplication(ctx context.Context, cr *apiv1.PerconaServerMySQL, replicaPass string, primary *orchestrator.Instance) error {
	log := logf.FromContext(ctx).WithName("startAsyncReplication")
	sourceRetryCount, sourceConnectRetry, err := asyncSourceEnvValues(cr)
	if err != nil {
		return errors.Wrap(err, "failed to parse env vars")
	}

	orcPod, err := getReadyOrcPod(ctx, r.Client, cr)
	if err != nil {
		return nil
	}

	operatorPass, err := k8s.UserPassword(ctx, r.Client, cr, apiv1.UserOperator)
	if err != nil {
		return errors.Wrap(err, "get operator password")
	}

	g, gCtx := errgroup.WithContext(context.Background())
	for _, replica := range primary.Replicas {
		hostname := replica.Hostname
		port := replica.Port
		g.Go(func() error {
			idx, err := getPodIndexFromHostname(hostname)
			if err != nil {
				return err
			}
			pod, err := mysql.GetPod(ctx, r.Client, cr, idx)
			if err != nil {
				return err
			}
			um := database.NewReplicationManager(pod, r.ClientCmd, apiv1.UserOperator, operatorPass, hostname)

			log.V(1).Info("Change replication source", "primary", primary.Key.Hostname, "replica", hostname)
			if err := um.ChangeReplicationSource(ctx, primary.Key.Hostname, replicaPass, primary.Key.Port, sourceRetryCount, sourceConnectRetry); err != nil {
				return errors.Wrapf(err, "change replication source on %s", hostname)
			}

			if err := orchestrator.StartReplication(gCtx, r.ClientCmd, orcPod, hostname, port); err != nil {
				return errors.Wrapf(err, "start replication on %s", hostname)
			}

			log.V(1).Info("Started replication on replica", "hostname", hostname, "port", port)

			return nil
		})
	}

	return errors.Wrap(g.Wait(), "start replication on replicas")
}

var errOrcLeaderUnknown = errors.New("orchestrator raft leader is unknown")

// getOrcLeaderPod returns the ready orchestrator pod that is the raft leader.
// A graceful takeover sent to a follower is proxied to the leader, and the
// proxy times out after ~5s while the leader is still running it.
func getOrcLeaderPod(ctx context.Context, cl client.Reader, cliCmd clientcmd.Client, cr *apiv1.PerconaServerMySQL) (*corev1.Pod, error) {
	pods, err := k8s.PodsByLabels(ctx, cl, orchestrator.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return nil, errors.Wrap(err, "get pods")
	}

	ready := make([]corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if k8s.IsPodReady(pod) {
			ready = append(ready, pod)
		}
	}
	if len(ready) == 0 {
		return nil, mysql.ErrNoReadyPods
	}

	leader, err := orchestratorRaftLeader(ctx, cliCmd, ready)
	if err != nil {
		return nil, err
	}
	if leader == nil {
		return nil, errOrcLeaderUnknown
	}

	return leader, nil
}

func getReadyOrcPod(ctx context.Context, cl client.Reader, cr *apiv1.PerconaServerMySQL) (*corev1.Pod, error) {
	pods, err := k8s.PodsByLabels(ctx, cl, orchestrator.MatchLabels(cr), cr.Namespace)
	if err != nil {
		return nil, errors.Wrap(err, "get pods")
	}

	for i, pod := range pods {
		if k8s.IsPodReady(pod) {
			return &pods[i], nil
		}
	}
	return nil, mysql.ErrNoReadyPods
}

func getPodIndexFromHostname(hostname string) (int, error) {
	hh := strings.Split(hostname, ".")

	if len(hh) == 0 {
		return 0, fmt.Errorf("can't get pod index from hostname: %s", hh)
	}

	ii := strings.Split(hh[0], "-")
	if len(ii) == 0 {
		return 0, fmt.Errorf("can't get pod index from pod name: %s", hh[0])
	}

	idx, err := strconv.Atoi(ii[len(ii)-1])
	if err != nil {
		return 0, err
	}

	return idx, nil
}

func readEncryptionKey(ctx context.Context, cl client.Client, sel apiv1.EncryptionKeySecretSelector, namespace string) ([]byte, error) {
	key := sel.Key
	if key == "" {
		key = "encryptionKey"
	}

	secret := &corev1.Secret{}
	if err := cl.Get(ctx, types.NamespacedName{
		Name:      sel.Name,
		Namespace: namespace,
	}, secret); err != nil {
		return nil, errors.Wrap(err, "get secret")
	}

	value, ok := secret.Data[key]
	if !ok {
		return nil, errors.Errorf("key %s not found in secret %s", key, sel.Name)
	}

	return value, nil
}

func buildEncryptionKeySecretData(ctx context.Context, cl client.Client, cr *apiv1.PerconaServerMySQL) (map[string][]byte, error) {
	data := make(map[string][]byte)

	if cr.Spec.Backup == nil {
		return data, nil
	}

	if cr.Spec.Backup.EncryptionKeySecret != nil {
		key, err := readEncryptionKey(ctx, cl, *cr.Spec.Backup.EncryptionKeySecret, cr.Namespace)
		if err != nil {
			return nil, errors.Wrap(err, "read backup encryption key")
		}
		data[naming.InternalEncryptionKeyFileName(cr.GetName(), "")] = key
	}

	for storageName, storage := range cr.Spec.Backup.Storages {
		if storage == nil || storage.EncryptionKeySecret == nil {
			continue
		}

		key, err := readEncryptionKey(ctx, cl, *storage.EncryptionKeySecret, cr.Namespace)
		if err != nil {
			return nil, errors.Wrap(err, "read backup encryption key")
		}
		data[naming.InternalEncryptionKeyFileName(cr.GetName(), storageName)] = key
	}
	return data, nil
}

// Reconcile the internal encryption key secret for the backup.
func (r *PerconaServerMySQLReconciler) reconcileInternalEncryptionKeySecret(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if cr.Spec.Backup == nil || cr.CompareVersion("1.2.0") < 0 {
		return nil
	}

	secret := &corev1.Secret{
		Name:      naming.EncryptionKeyInternalSecretName(cr.Name),
		Namespace: cr.Namespace,
	}

	data, err := buildEncryptionKeySecretData(ctx, r.Client, cr)
	if err != nil {
		return errors.Wrap(err, "build encryption key secret data")
	}

	if len(data) == 0 {
		if err := r.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
			return errors.Wrap(err, "delete encryption key secret")
		}
		return nil
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if err := controllerutil.SetControllerReference(cr, secret, r.Scheme); err != nil {
			return errors.Wrap(err, "set controller reference")
		}
		secret.Labels = cr.GlobalLabels()
		secret.Annotations = cr.GlobalAnnotations()

		if encryptionKeyDataEqual(secret.Data, data) {
			return nil
		}

		// Store a version of the data along with the keys. The version is the timestamp at which
		// the data was last modified. This version is used to signal the sidecar whether to wait
		// for the data to be synced from the Secret to the pod.
		// The sidecar reads the version file from its mounted Secret volume; when it matches this value,
		// kubelet has refreshed the projected data and the sidecar can safely use the
		// encryption keys.
		version := []byte(strconv.FormatInt(time.Now().UTC().UnixNano(), 10))

		secret.Data = data
		secret.Data[naming.InternalEncryptionKeyVersionFileName] = version

		return nil
	}); err != nil {
		return errors.Wrap(err, "create or update encryption key secret")
	}
	return nil
}

func encryptionKeyDataEqual(current, desired map[string][]byte) bool {
	if len(current) != len(desired)+1 {
		return false
	}
	for key, desiredValue := range desired {
		if !bytes.Equal(current[key], desiredValue) {
			return false
		}
	}
	_, ok := current[naming.InternalEncryptionKeyVersionFileName]
	return ok
}
