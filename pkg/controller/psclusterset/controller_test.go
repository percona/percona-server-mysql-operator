package psclusterset

import (
	"context"
	"fmt"
	"testing"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clusterset"
	csmanager "github.com/percona/percona-server-mysql-operator/pkg/clusterset/manager"
	psmock "github.com/percona/percona-server-mysql-operator/pkg/controller/psclusterset/mock"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/mock"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var baseClusterSet = &apiv1.PerconaServerMySQLClusterSet{
	Name: "test-cluster-set",
	Spec: apiv1.PerconaServerMySQLClusterSetSpec{
		PrimaryCluster: "dc1",
		Clusters: []apiv1.ClusterSetCluster{
			{
				InnoDBClusterName: "dc1",
				Endpoints: []apiv1.ClusterSetClusterEndpoint{
					{
						Host: "dc1-mysql-primary.test-cluster-set.svc.cluster.local",
					},
				},
			},
			{
				InnoDBClusterName: "dc2",
				Endpoints: []apiv1.ClusterSetClusterEndpoint{
					{
						Host: "dc2-mysql-0.test-cluster-set.svc.cluster.local",
					},
				},
			},
		},
	},
}

func TestReconciler_reconcileStatus(t *testing.T) {
	testCases := []struct {
		desc           string
		clusterSet     func() *apiv1.PerconaServerMySQLClusterSet
		observedStatus clusterset.Status
		asserts        func(t *testing.T, cl client.Client)
		events         func(recorder *psmock.EventRecorder)
	}{
		{
			desc: "healthy cluster set",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				return baseClusterSet.DeepCopy()
			},
			observedStatus: clusterset.Status{
				Clusters: clusterset.ClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
				},
				DomainName:            "test-cluster-set.svc.cluster.local",
				GlobalPrimaryInstance: "dc1-mysql-primary.test-cluster-set.svc.cluster.local",
				PrimaryCluster:        "dc1",
				Status:                clusterset.StatusHealthy,
				StatusText:            "Cluster set is healthy",
			},
			events: func(recorder *psmock.EventRecorder) {
				recorder.On("Eventf", mock.IsType(&apiv1.PerconaServerMySQLClusterSet{}), nil, corev1.EventTypeNormal,
					apiv1.EventTypeClusterSetMemberAdded, apiv1.EventTypeClusterSetMemberAdded,
					"Cluster %s added to ClusterSet with role %s", "dc1", clusterset.ClusterRolePrimary).Return()
				recorder.On("Eventf", mock.IsType(&apiv1.PerconaServerMySQLClusterSet{}), nil, corev1.EventTypeNormal,
					apiv1.EventTypeClusterSetMemberAdded, apiv1.EventTypeClusterSetMemberAdded,
					"Cluster %s added to ClusterSet with role %s", "dc2", clusterset.ClusterRoleReplica).Return()
			},
			asserts: func(t *testing.T, cl client.Client) {
				observed := &apiv1.PerconaServerMySQLClusterSet{}
				err := cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed)
				require.NoError(t, err)

				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetReady)
				assert.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionTrue, cond.Status)
				assert.Equal(t, "ClusterSetHealthy", cond.Reason)
				assert.Equal(t, "Cluster set is healthy", cond.Message)

			},
		},
		{
			desc: "unhealthy cluster set",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				clusterSet := baseClusterSet.DeepCopy()
				clusterSet.Status.PrimaryCluster = "dc1"
				clusterSet.Status.Clusters = apiv1.ClusterSetClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
				}
				clusterSet.Status.Conditions = []metav1.Condition{
					{
						Type:   apiv1.ConditionClusterSetReady,
						Status: metav1.ConditionTrue,
					},
				}
				return clusterSet
			},
			observedStatus: clusterset.Status{
				Clusters: clusterset.ClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
				},
				GlobalPrimaryInstance: "dc1-mysql-primary.test-cluster-set.svc.cluster.local",
				PrimaryCluster:        "dc1",
				Status:                "UNHEALTHY",
				StatusText:            "Cluster set is not healthy",
			},
			events: func(recorder *psmock.EventRecorder) {
				recorder.On("Eventf", mock.IsType(&apiv1.PerconaServerMySQLClusterSet{}), nil, corev1.EventTypeWarning,
					apiv1.EventTypeClusterSetUnhealthy, apiv1.EventTypeClusterSetUnhealthy,
					"ClusterSet health degraded: %s", "Cluster set is not healthy").Return()
			},
			asserts: func(t *testing.T, cl client.Client) {
				observed := &apiv1.PerconaServerMySQLClusterSet{}
				err := cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed)
				require.NoError(t, err)

				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetReady)
				assert.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionFalse, cond.Status)
				assert.Equal(t, "ClusterSetNotHealthy", cond.Reason)
				assert.Equal(t, "Cluster set is not healthy", cond.Message)
				assert.Equal(t, "dc1", observed.Status.PrimaryCluster)
				assert.Equal(t, "dc1-mysql-primary.test-cluster-set.svc.cluster.local", observed.Status.PrimaryClusterEndpoint)
			},
		},
		{
			desc: "removed member",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				clusterSet := baseClusterSet.DeepCopy()
				clusterSet.Status.PrimaryCluster = "dc1"
				clusterSet.Status.Clusters = apiv1.ClusterSetClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
					"dc3": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
				}
				return clusterSet
			},
			observedStatus: clusterset.Status{
				Clusters: clusterset.ClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
				},
				GlobalPrimaryInstance: "dc1-mysql-primary.test-cluster-set.svc.cluster.local",
				PrimaryCluster:        "dc1",
				Status:                clusterset.StatusHealthy,
				StatusText:            "Cluster set is healthy",
			},
			events: func(recorder *psmock.EventRecorder) {
				recorder.On("Eventf", mock.IsType(&apiv1.PerconaServerMySQLClusterSet{}), nil, corev1.EventTypeNormal,
					apiv1.EventTypeClusterSetMemberRemoved, apiv1.EventTypeClusterSetMemberRemoved,
					"Cluster %s removed from ClusterSet", "dc3").Return()
			},
			asserts: func(t *testing.T, cl client.Client) {
				observed := &apiv1.PerconaServerMySQLClusterSet{}
				err := cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed)
				require.NoError(t, err)

				assert.NotContains(t, observed.Status.Clusters, "dc3")

				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetReady)
				assert.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionTrue, cond.Status)
				assert.Equal(t, "ClusterSetHealthy", cond.Reason)
			},
		},
		{
			desc: "primary cluster switched",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				clusterSet := baseClusterSet.DeepCopy()
				clusterSet.Status.PrimaryCluster = "dc1"
				clusterSet.Status.Clusters = apiv1.ClusterSetClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
				}
				return clusterSet
			},
			observedStatus: clusterset.Status{
				Clusters: clusterset.ClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
				},
				GlobalPrimaryInstance: "dc2-mysql-primary.test-cluster-set.svc.cluster.local",
				PrimaryCluster:        "dc2",
				Status:                clusterset.StatusHealthy,
				StatusText:            "Cluster set is healthy",
			},
			events: func(recorder *psmock.EventRecorder) {
				recorder.On("Eventf", mock.IsType(&apiv1.PerconaServerMySQLClusterSet{}), nil, corev1.EventTypeNormal,
					apiv1.EventTypeClusterSetPrimarySwitched, apiv1.EventTypeClusterSetPrimarySwitched,
					"Primary cluster switched from %s to %s", "dc1", "dc2").Return()
			},
			asserts: func(t *testing.T, cl client.Client) {
				observed := &apiv1.PerconaServerMySQLClusterSet{}
				err := cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed)
				require.NoError(t, err)

				assert.Equal(t, "dc2", observed.Status.PrimaryCluster)
				assert.Equal(t, "dc2-mysql-primary.test-cluster-set.svc.cluster.local", observed.Status.PrimaryClusterEndpoint)

				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetReady)
				assert.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionTrue, cond.Status)
				assert.Equal(t, "ClusterSetHealthy", cond.Reason)
			},
		},
		{
			desc: "replication lag is reported for replica clusters",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				clusterSet := baseClusterSet.DeepCopy()
				clusterSet.Status.PrimaryCluster = "dc1"
				clusterSet.Status.Clusters = apiv1.ClusterSetClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
				}
				return clusterSet
			},
			observedStatus: clusterset.Status{
				Clusters: clusterset.ClusterStatuses{
					"dc1": {
						ClusterRole:  clusterset.ClusterRolePrimary,
						GlobalStatus: "OK",
						Primary:      "dc1-mysql-0.test-cluster-set.svc.cluster.local:3306",
						Topology: map[string]clusterset.TopologyStatus{
							"dc1-mysql-0.test-cluster-set.svc.cluster.local:3306": {
								Status:      "ONLINE",
								MemberRole:  clusterset.ClusterRolePrimary,
								MemberState: "ONLINE",
							},
						},
					},
					"dc2": {
						ClusterRole:  clusterset.ClusterRoleReplica,
						GlobalStatus: "OK",
						Primary:      "dc2-mysql-0.test-cluster-set.svc.cluster.local:3306",
						Topology: map[string]clusterset.TopologyStatus{
							"dc2-mysql-0.test-cluster-set.svc.cluster.local:3306": {
								Status:                            "ONLINE",
								MemberRole:                        clusterset.ClusterRolePrimary,
								MemberState:                       "ONLINE",
								ReplicationLagFromImmediateSource: "00:00:04",
								ReplicationLagFromOriginalSource:  "00:00:42.500000",
							},
						},
					},
				},
				DomainName:            "test-cluster-set.svc.cluster.local",
				GlobalPrimaryInstance: "dc1-mysql-primary.test-cluster-set.svc.cluster.local",
				PrimaryCluster:        "dc1",
				Status:                clusterset.StatusHealthy,
				StatusText:            "Cluster set is healthy",
			},
			events: func(recorder *psmock.EventRecorder) {},
			asserts: func(t *testing.T, cl client.Client) {
				observed := &apiv1.PerconaServerMySQLClusterSet{}
				err := cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed)
				require.NoError(t, err)

				assert.Nil(t, observed.Status.Clusters["dc1"].ReplicationLagSeconds)
				assert.Equal(t, new(int64(42)), observed.Status.Clusters["dc2"].ReplicationLagSeconds)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			recorder := &psmock.EventRecorder{}
			manager := &psmock.ClusterSetManager{}

			manager.On("Status", t.Context()).Return(tc.observedStatus, nil)
			tc.events(recorder)

			scheme := runtime.NewScheme()
			if err := clientgoscheme.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add client-go scheme")
			}
			if err := apiv1.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add apis scheme")
			}

			clusterSet := tc.clusterSet()
			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(clusterSet).
				WithStatusSubresource(clusterSet).
				Build()

			r := &PerconaServerMySQLClusterSetReconciler{
				Client:   cl,
				Scheme:   scheme,
				Recorder: recorder,
			}
			err := r.reconcileStatus(t.Context(), clusterSet, manager)
			require.NoError(t, err)
			tc.asserts(t, cl)
		})
	}
}

func TestReconciler_reconcileSwitchover(t *testing.T) {
	testCases := []struct {
		desc       string
		clusterSet func() *apiv1.PerconaServerMySQLClusterSet
		asserts    func(t *testing.T, cl client.Client)
	}{
		{
			desc: "no primary reported",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				return baseClusterSet.DeepCopy()
			},
			asserts: func(t *testing.T, cl client.Client) {
				jobs := &batchv1.JobList{}
				matchLabels := map[string]string{
					"command": clusterset.CmdSetPrimary,
				}

				err := cl.List(t.Context(), jobs, client.MatchingLabels(matchLabels))
				require.NoError(t, err)
				assert.Empty(t, jobs.Items)
			},
		},
		{
			desc: "no switchover",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				pcs := baseClusterSet.DeepCopy()
				pcs.Spec.PrimaryCluster = "dc1"
				pcs.Status.PrimaryCluster = "dc1"
				return pcs
			},
			asserts: func(t *testing.T, cl client.Client) {
				jobs := &batchv1.JobList{}
				matchLabels := map[string]string{
					"command": clusterset.CmdSetPrimary,
				}

				err := cl.List(t.Context(), jobs, client.MatchingLabels(matchLabels))
				require.NoError(t, err)
				assert.Empty(t, jobs.Items)
			},
		}, {
			desc: "switchover requested",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				pcs := baseClusterSet.DeepCopy()
				pcs.Spec.PrimaryCluster = "dc2"
				pcs.Status.PrimaryCluster = "dc1"
				return pcs
			},
			asserts: func(t *testing.T, cl client.Client) {
				jobs := &batchv1.JobList{}
				matchLabels := map[string]string{
					"command": clusterset.CmdSetPrimary,
				}

				err := cl.List(t.Context(), jobs, client.MatchingLabels(matchLabels))
				require.NoError(t, err)
				assert.Len(t, jobs.Items, 1)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			recorder := &psmock.EventRecorder{}

			scheme := runtime.NewScheme()
			if err := clientgoscheme.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add client-go scheme")
			}
			if err := apiv1.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add apis scheme")
			}

			clusterSet := tc.clusterSet()
			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(clusterSet).
				WithStatusSubresource(clusterSet).
				Build()

			r := &PerconaServerMySQLClusterSetReconciler{
				Client:   cl,
				Scheme:   scheme,
				Recorder: recorder,
			}
			err := r.reconcileSwitchover(t.Context(), clusterSet)
			require.NoError(t, err)
			tc.asserts(t, cl)
		})
	}
}

func TestReconciler_trackSwitchover(t *testing.T) {
	switchoverJob := func(name string, status batchv1.JobStatus) *batchv1.Job {
		labels := naming.Labels(clusterset.ClusterSetReplicaManagerAppName, baseClusterSet.Name, "percona-server", clusterset.ClusterSetReplicaManagerComponent)
		labels["command"] = clusterset.CmdSetPrimary
		return &batchv1.Job{
			Name:   name,
			Labels: labels,
			Status: status,
		}
	}

	inProgCondition := metav1.Condition{
		Type:               apiv1.ConditionClusterSetPrimarySwitchOverInProg,
		Status:             metav1.ConditionTrue,
		Reason:             "SwitchoverInProgress",
		LastTransitionTime: metav1.Now(),
	}

	testCases := []struct {
		desc       string
		clusterSet func() *apiv1.PerconaServerMySQLClusterSet
		jobs       []client.Object
		asserts    func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet)
	}{
		{
			desc: "no switchover jobs removes condition",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				pcs := baseClusterSet.DeepCopy()
				pcs.Status.Conditions = []metav1.Condition{inProgCondition}
				return pcs
			},
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetPrimarySwitchOverInProg)
				assert.Nil(t, cond)
			},
		},
		{
			desc: "switchover job not started yet",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				return baseClusterSet.DeepCopy()
			},
			jobs: []client.Object{
				switchoverJob("set-primary-dc2", batchv1.JobStatus{}),
			},
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetPrimarySwitchOverInProg)
				require.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionTrue, cond.Status)
				assert.Equal(t, "SwitchoverInProgress", cond.Reason)
			},
		},
		{
			desc: "switchover job running",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				return baseClusterSet.DeepCopy()
			},
			jobs: []client.Object{
				switchoverJob("set-primary-dc2", batchv1.JobStatus{
					StartTime: &metav1.Time{Time: metav1.Now().Time},
					Active:    1,
				}),
			},
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetPrimarySwitchOverInProg)
				require.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionTrue, cond.Status)
				assert.Equal(t, "SwitchoverInProgress", cond.Reason)
			},
		},
		{
			desc: "switchover job completed removes condition",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				pcs := baseClusterSet.DeepCopy()
				pcs.Status.Conditions = []metav1.Condition{inProgCondition}
				return pcs
			},
			jobs: []client.Object{
				switchoverJob("set-primary-dc2", batchv1.JobStatus{
					Succeeded: 1,
					Conditions: []batchv1.JobCondition{
						{
							Type:   batchv1.JobComplete,
							Status: corev1.ConditionTrue,
						},
					},
				}),
			},
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetPrimarySwitchOverInProg)
				assert.Nil(t, cond)
			},
		},
		{
			desc: "switchover job failed",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				pcs := baseClusterSet.DeepCopy()
				pcs.Status.Conditions = []metav1.Condition{inProgCondition}
				return pcs
			},
			jobs: []client.Object{
				switchoverJob("set-primary-dc2", batchv1.JobStatus{
					Failed: 1,
					Conditions: []batchv1.JobCondition{
						{
							Type:   batchv1.JobFailed,
							Status: corev1.ConditionTrue,
						},
					},
				}),
			},
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetPrimarySwitchOverInProg)
				require.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionFalse, cond.Status)
				assert.Equal(t, "SwitchoverFailed", cond.Reason)
			},
		},
		{
			desc: "jobs with other commands are ignored",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				return baseClusterSet.DeepCopy()
			},
			jobs: []client.Object{
				func() *batchv1.Job {
					job := switchoverJob("add-replica-dc2", batchv1.JobStatus{Active: 1})
					job.Labels["command"] = clusterset.CmdAddReplica
					return job
				}(),
			},
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetPrimarySwitchOverInProg)
				assert.Nil(t, cond)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := clientgoscheme.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add client-go scheme")
			}
			if err := apiv1.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add apis scheme")
			}

			clusterSet := tc.clusterSet()
			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(append([]client.Object{clusterSet}, tc.jobs...)...).
				WithStatusSubresource(clusterSet).
				Build()

			r := &PerconaServerMySQLClusterSetReconciler{
				Client: cl,
				Scheme: scheme,
			}
			err := r.trackSwitchover(t.Context(), clusterSet)
			require.NoError(t, err)

			observed := &apiv1.PerconaServerMySQLClusterSet{}
			err = cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed)
			require.NoError(t, err)
			tc.asserts(t, observed)
		})
	}
}

func TestReconciler_reconcileRejoin(t *testing.T) {
	rejoinJob := func(name string, status batchv1.JobStatus) *batchv1.Job {
		return &batchv1.Job{
			Name:   name,
			Status: status,
		}
	}

	pcs := baseClusterSet.DeepCopy()
	pcs.Annotations = map[string]string{
		naming.AnnotationClusterSetRejoinCluster.String(): "dc2",
	}
	pcs.Status.Conditions = []metav1.Condition{{
		Type:   apiv1.ConditionClusterSetRejoinInProgress,
		Status: metav1.ConditionTrue,
		Reason: "RejoinInProgress",
	}}

	job := rejoinJob("test-cluster-set-dc2-rejoin-cluster", batchv1.JobStatus{
		Succeeded: 1,
		Conditions: []batchv1.JobCondition{{
			Type:   batchv1.JobComplete,
			Status: corev1.ConditionTrue,
		}},
	})

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pcs, job).
		WithStatusSubresource(pcs).
		Build()

	manager := &psmock.ClusterSetManager{}
	manager.On("Status", t.Context()).Return(clusterset.Status{
		Clusters: clusterset.ClusterStatuses{
			"dc2": {
				ClusterRole:  clusterset.ClusterRoleReplica,
				GlobalStatus: "OK",
			},
		},
	}, nil)

	recorder := &psmock.EventRecorder{}
	recorder.On("Eventf", mock.IsType(&apiv1.PerconaServerMySQLClusterSet{}), nil, corev1.EventTypeNormal,
		apiv1.EventTypeClusterSetMemberRejoined, apiv1.EventTypeClusterSetMemberRejoined,
		"Cluster %s rejoined to ClusterSet", "dc2").Return()

	r := &PerconaServerMySQLClusterSetReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		getClusterSetManager: func(ctx context.Context, pcs *apiv1.PerconaServerMySQLClusterSet) (ClusterSetManager, error) {
			return manager, nil
		},
	}

	require.NoError(t, r.reconcileRejoin(t.Context(), pcs))

	observed := &apiv1.PerconaServerMySQLClusterSet{}
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed))
	assert.NotContains(t, observed.Annotations, naming.AnnotationClusterSetRejoinCluster.String())
	assert.Nil(t, meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetRejoinInProgress))
	manager.AssertExpectations(t)
	recorder.AssertExpectations(t)
}

func TestReconciler_reconcileRejoin_JobSucceededButClusterStillUnhealthy(t *testing.T) {
	rejoinJob := func(name string, status batchv1.JobStatus) *batchv1.Job {
		return &batchv1.Job{
			Name:   name,
			Status: status,
		}
	}

	pcs := baseClusterSet.DeepCopy()
	pcs.Annotations = map[string]string{
		naming.AnnotationClusterSetRejoinCluster.String(): "dc2",
	}
	pcs.Status.Conditions = []metav1.Condition{{
		Type:   apiv1.ConditionClusterSetRejoinInProgress,
		Status: metav1.ConditionTrue,
		Reason: "RejoinInProgress",
	}}

	job := rejoinJob("test-cluster-set-dc2-rejoin-cluster", batchv1.JobStatus{
		Succeeded: 1,
		Conditions: []batchv1.JobCondition{{
			Type:   batchv1.JobComplete,
			Status: corev1.ConditionTrue,
		}},
	})

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pcs, job).
		WithStatusSubresource(pcs).
		Build()

	manager := &psmock.ClusterSetManager{}
	manager.On("Status", t.Context()).Return(clusterset.Status{
		Clusters: clusterset.ClusterStatuses{
			"dc2": {
				ClusterRole:  clusterset.ClusterRoleReplica,
				GlobalStatus: "OK_NOT_REPLICATING",
			},
		},
	}, nil)

	recorder := &psmock.EventRecorder{}
	recorder.On("Eventf", mock.IsType(&apiv1.PerconaServerMySQLClusterSet{}), nil, corev1.EventTypeWarning,
		apiv1.EventTypeClusterSetMemberRejoinFailed, apiv1.EventTypeClusterSetMemberRejoinFailed,
		mock.Anything, mock.Anything, mock.Anything).Return()

	r := &PerconaServerMySQLClusterSetReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		getClusterSetManager: func(ctx context.Context, pcs *apiv1.PerconaServerMySQLClusterSet) (ClusterSetManager, error) {
			return manager, nil
		},
	}

	require.NoError(t, r.reconcileRejoin(t.Context(), pcs))

	observed := &apiv1.PerconaServerMySQLClusterSet{}
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed))

	assert.NotContains(t, observed.Annotations, naming.AnnotationClusterSetRejoinCluster.String())

	cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetRejoinInProgress)
	require.NotNil(t, cond, "RejoinClusterInProgress condition should still be present, reflecting the failure")
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "RejoinFailed", cond.Reason)
	assert.Contains(t, cond.Message, "OK_NOT_REPLICATING")

	manager.AssertExpectations(t)
	recorder.AssertExpectations(t)
	recorder.AssertNotCalled(t, "Eventf", mock.IsType(&apiv1.PerconaServerMySQLClusterSet{}), nil, corev1.EventTypeNormal,
		apiv1.EventTypeClusterSetMemberRejoined, apiv1.EventTypeClusterSetMemberRejoined, mock.Anything, mock.Anything)
}

func TestReconciler_reconcileRejoin_JobFailed_DoesNotLoop(t *testing.T) {
	rejoinJob := func(name string, status batchv1.JobStatus) *batchv1.Job {
		return &batchv1.Job{
			Name:   name,
			Status: status,
		}
	}

	pcs := baseClusterSet.DeepCopy()
	pcs.Annotations = map[string]string{
		naming.AnnotationClusterSetRejoinCluster.String(): "dc2",
	}
	pcs.Status.Conditions = []metav1.Condition{{
		Type:   apiv1.ConditionClusterSetRejoinInProgress,
		Status: metav1.ConditionTrue,
		Reason: "RejoinInProgress",
	}}

	job := rejoinJob("test-cluster-set-dc2-rejoin-cluster", batchv1.JobStatus{
		Failed: 1,
		Conditions: []batchv1.JobCondition{{
			Type:   batchv1.JobFailed,
			Status: corev1.ConditionTrue,
		}},
	})

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pcs, job).
		WithStatusSubresource(pcs).
		Build()

	recorder := &psmock.EventRecorder{}
	recorder.On("Eventf", mock.IsType(&apiv1.PerconaServerMySQLClusterSet{}), nil, corev1.EventTypeWarning,
		apiv1.EventTypeClusterSetMemberRejoinFailed, apiv1.EventTypeClusterSetMemberRejoinFailed,
		mock.Anything, mock.Anything, mock.Anything).Return()

	r := &PerconaServerMySQLClusterSetReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	require.NoError(t, r.reconcileRejoin(t.Context(), pcs))

	observed := &apiv1.PerconaServerMySQLClusterSet{}
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed))

	assert.NotContains(t, observed.Annotations, naming.AnnotationClusterSetRejoinCluster.String())

	cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetRejoinInProgress)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "RejoinFailed", cond.Reason)

	remainingJobs := &batchv1.JobList{}
	require.NoError(t, cl.List(t.Context(), remainingJobs))
	assert.Empty(t, remainingJobs.Items, "failed rejoin job should have been deleted")

	recorder.AssertExpectations(t)

	// Simulate the controller's *next* reconcile: since the annotation was removed
	// and no new Job exists, reconcileRejoin must be a no-op (no new Job created),
	// proving there is no infinite create-fail-recreate loop.
	require.NoError(t, r.reconcileRejoin(t.Context(), observed))

	jobsAfterSecondReconcile := &batchv1.JobList{}
	require.NoError(t, cl.List(t.Context(), jobsAfterSecondReconcile))
	assert.Empty(t, jobsAfterSecondReconcile.Items, "no new rejoin job should be created without explicit re-annotation")

	recorder.AssertNumberOfCalls(t, "Eventf", 1)
}

func TestReconciler_reconcileRejoin_JobFailed_WriteErrorDoesNotRecreateJob(t *testing.T) {
	failedJob := func() *batchv1.Job {
		return &batchv1.Job{
			Name: "test-cluster-set-dc2-rejoin-cluster",
			Status: batchv1.JobStatus{
				Failed: 1,
				Conditions: []batchv1.JobCondition{{
					Type:   batchv1.JobFailed,
					Status: corev1.ConditionTrue,
				}},
			},
		}
	}

	newClusterSet := func() *apiv1.PerconaServerMySQLClusterSet {
		pcs := baseClusterSet.DeepCopy()
		pcs.Annotations = map[string]string{
			naming.AnnotationClusterSetRejoinCluster.String(): "dc2",
		}
		pcs.Status.Conditions = []metav1.Condition{{
			Type:   apiv1.ConditionClusterSetRejoinInProgress,
			Status: metav1.ConditionTrue,
			Reason: "RejoinInProgress",
		}}
		return pcs
	}

	writeErr := errors.New("simulated API failure")

	testCases := []struct {
		name         string
		interceptors interceptor.Funcs
	}{
		{
			name: "status update fails",
			interceptors: interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if _, ok := obj.(*apiv1.PerconaServerMySQLClusterSet); ok {
						return writeErr
					}
					return c.SubResource(subResourceName).Update(ctx, obj, opts...)
				},
			},
		},
		{
			name: "annotation patch fails",
			interceptors: interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*apiv1.PerconaServerMySQLClusterSet); ok {
						return writeErr
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			},
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			pcs := newClusterSet()

			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, apiv1.AddToScheme(scheme))
			require.NoError(t, batchv1.AddToScheme(scheme))

			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(pcs, failedJob()).
				WithStatusSubresource(pcs).
				WithInterceptorFuncs(tt.interceptors).
				Build()

			recorder := &psmock.EventRecorder{}
			recorder.On("Eventf", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
				mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()

			r := &PerconaServerMySQLClusterSetReconciler{
				Client:   cl,
				Scheme:   scheme,
				Recorder: recorder,
			}

			// The write failure must be surfaced so the controller requeues.
			require.Error(t, r.reconcileRejoin(t.Context(), pcs))

			// A second reconcile simulates that requeue.
			observed := &apiv1.PerconaServerMySQLClusterSet{}
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed))
			_ = r.reconcileRejoin(t.Context(), observed)

			jobs := &batchv1.JobList{}
			require.NoError(t, cl.List(t.Context(), jobs))
			require.Len(t, jobs.Items, 1, "no additional rejoin job should have been created")

			assert.True(t, jobConditionTrue(&jobs.Items[0], batchv1.JobFailed),
				"the original failed job should still be present, not deleted and recreated")
		})
	}
}

func TestReconciler_reconcileReplicas(t *testing.T) {
	testCases := []struct {
		desc       string
		clusterSet func() *apiv1.PerconaServerMySQLClusterSet
		asserts    func(t *testing.T, cl client.Client)
	}{
		{
			desc: "nothing to do",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				pcs := baseClusterSet.DeepCopy()
				pcs.Spec.PrimaryCluster = "dc1"
				pcs.Status.Clusters = apiv1.ClusterSetClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
				}
				return pcs
			},

			asserts: func(t *testing.T, cl client.Client) {
				jobs := &batchv1.JobList{}
				matchLabels := map[string]string{
					"command": clusterset.CmdAddReplica,
				}

				err := cl.List(t.Context(), jobs, client.MatchingLabels(matchLabels))
				require.NoError(t, err)
				assert.Empty(t, jobs.Items)

				jobs = &batchv1.JobList{}
				matchLabels = map[string]string{
					"command": clusterset.CmdRemoveReplica,
				}

				err = cl.List(t.Context(), jobs, client.MatchingLabels(matchLabels))
				require.NoError(t, err)
				assert.Empty(t, jobs.Items)
			},
		},
		{
			desc: "adds replicas to the clusterset",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				pcs := baseClusterSet.DeepCopy()
				pcs.Spec.PrimaryCluster = "dc1"

				pcs.Spec.Clusters = append(pcs.Spec.Clusters, apiv1.ClusterSetCluster{
					InnoDBClusterName: "dc3",
					Endpoints: []apiv1.ClusterSetClusterEndpoint{
						{
							Host: "dc3-mysql-0.test-cluster-set.svc.cluster.local",
							Port: new(int32(3306)),
						},
					},
				})
				pcs.Status.Clusters = apiv1.ClusterSetClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
				}
				return pcs
			},

			asserts: func(t *testing.T, cl client.Client) {
				jobs := &batchv1.JobList{}
				matchLabels := map[string]string{
					"command": clusterset.CmdAddReplica,
				}

				err := cl.List(t.Context(), jobs, client.MatchingLabels(matchLabels))
				require.NoError(t, err)
				assert.Len(t, jobs.Items, 1)
				assert.Equal(t, "dc3", jobs.Items[0].GetLabels()["cluster-name"])
			},
		},
		{
			desc: "removes replicas from the clusterset",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				pcs := baseClusterSet.DeepCopy()
				pcs.Spec.PrimaryCluster = "dc1"

				pcs.Spec.Clusters = []apiv1.ClusterSetCluster{
					{
						InnoDBClusterName: "dc1",
						Endpoints: []apiv1.ClusterSetClusterEndpoint{
							{
								Host: "dc1-mysql-primary.test-cluster-set.svc.cluster.local",
							},
						},
					},
				}
				pcs.Status.Clusters = apiv1.ClusterSetClusterStatuses{
					"dc1": {
						ClusterRole: clusterset.ClusterRolePrimary,
					},
					"dc2": {
						ClusterRole: clusterset.ClusterRoleReplica,
					},
				}
				return pcs
			},

			asserts: func(t *testing.T, cl client.Client) {
				jobs := &batchv1.JobList{}
				matchLabels := map[string]string{
					"command": clusterset.CmdRemoveReplica,
				}

				err := cl.List(t.Context(), jobs, client.MatchingLabels(matchLabels))
				require.NoError(t, err)
				assert.Len(t, jobs.Items, 1)
				assert.Equal(t, "dc2", jobs.Items[0].GetLabels()["cluster-name"])
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			recorder := &psmock.EventRecorder{}

			scheme := runtime.NewScheme()
			if err := clientgoscheme.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add client-go scheme")
			}
			if err := apiv1.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add apis scheme")
			}

			clusterSet := tc.clusterSet()
			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(clusterSet).
				WithStatusSubresource(clusterSet).
				Build()

			r := &PerconaServerMySQLClusterSetReconciler{
				Client:   cl,
				Scheme:   scheme,
				Recorder: recorder,
			}

			clusterSet.SetDefaults()
			err := r.reconcileReplicas(t.Context(), clusterSet)
			require.NoError(t, err)
			tc.asserts(t, cl)
		})
	}
}

func TestReconciler_reconcileErrorCondition(t *testing.T) {
	// clusterSetWithStatus returns a copy of baseClusterSet with both member
	// clusters reporting a healthy global status, so tests can assert when the
	// reconciler marks them UNKNOWN.
	clusterSetWithStatus := func() *apiv1.PerconaServerMySQLClusterSet {
		pcs := baseClusterSet.DeepCopy()
		pcs.Status.Clusters = apiv1.ClusterSetClusterStatuses{
			"dc1": {
				ClusterRole:  clusterset.ClusterRolePrimary,
				GlobalStatus: "OK",
			},
			"dc2": {
				ClusterRole:  clusterset.ClusterRoleReplica,
				GlobalStatus: "OK",
			},
		}
		return pcs
	}

	assertNodesUnknown := func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
		t.Helper()
		require.NotEmpty(t, observed.Status.Clusters)
		for name, c := range observed.Status.Clusters {
			assert.Equal(t, clusterset.StatusUnknown, c.GlobalStatus, "cluster %s should be marked unknown", name)
		}
	}

	testCases := []struct {
		desc       string
		clusterSet func() *apiv1.PerconaServerMySQLClusterSet
		rErr       error
		asserts    func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet)
	}{
		{
			desc: "nil error removes the error condition",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				pcs := baseClusterSet.DeepCopy()
				pcs.Status.Conditions = []metav1.Condition{
					{
						Type:    apiv1.ConditionClusterSetErrorReconcile,
						Status:  metav1.ConditionTrue,
						Reason:  apiv1.ConditionClusterSetErrorReconcile,
						Message: "some earlier failure",
					},
				}
				return pcs
			},
			rErr: nil,
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetErrorReconcile)
				assert.Nil(t, cond)
			},
		},
		{
			desc: "generic error sets the error condition",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				return clusterSetWithStatus()
			},
			rErr: errors.New("reconcile replicas failed"),
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetErrorReconcile)
				require.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionTrue, cond.Status)
				assert.Equal(t, apiv1.ConditionClusterSetErrorReconcile, cond.Reason)
				assert.Equal(t, "Error during reconcile: reconcile replicas failed", cond.Message)

				// node statuses are untouched for unknown failures
				for _, c := range observed.Status.Clusters {
					assert.Equal(t, "OK", c.GlobalStatus)
				}
			},
		},
		{
			desc: "access denied error marks nodes unknown",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				return clusterSetWithStatus()
			},
			rErr: fmt.Errorf("%w: %w", errGetClusterSetManager, csmanager.NewAccessDeniedError()),
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				errCond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetErrorReconcile)
				require.NotNil(t, errCond)
				assert.Equal(t, metav1.ConditionTrue, errCond.Status)
				assert.Equal(t, "AccessDenied", errCond.Reason)
				assert.Equal(t, "Invalid credentials for the primary cluster", errCond.Message)
				assertNodesUnknown(t, observed)

				readyCond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetReady)
				require.NotNil(t, readyCond)
				assert.Equal(t, metav1.ConditionUnknown, readyCond.Status)
				assert.Equal(t, "AccessDenied", readyCond.Reason)
				assert.Equal(t, "Invalid credentials for the primary cluster", readyCond.Message)
			},
		},
		{
			desc: "endpoint unreachable error marks nodes unknown",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				return clusterSetWithStatus()
			},
			rErr: csmanager.NewUnreachableError(),
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				cond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetErrorReconcile)
				require.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionTrue, cond.Status)
				assert.Equal(t, "PrimaryUnreachable", cond.Reason)
				assert.Equal(t, "No reachable endpoint for the primary cluster", cond.Message)
				assertNodesUnknown(t, observed)

				readyCond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetReady)
				require.NotNil(t, readyCond)
				assert.Equal(t, metav1.ConditionUnknown, readyCond.Status)
				assert.Equal(t, "PrimaryUnreachable", readyCond.Reason)
				assert.Equal(t, "No reachable endpoint for the primary cluster", readyCond.Message)
			},
		},
		{
			desc: "cluster set manager error marks ready unknown",
			clusterSet: func() *apiv1.PerconaServerMySQLClusterSet {
				pcs := clusterSetWithStatus()
				pcs.Status.Conditions = []metav1.Condition{
					{
						Type:   apiv1.ConditionClusterSetReady,
						Status: metav1.ConditionTrue,
						Reason: "ClusterSetHealthy",
					},
				}
				return pcs
			},
			rErr: fmt.Errorf("%w: %w", errGetClusterSetManager, csmanager.NewGenericError("connection refused")),
			asserts: func(t *testing.T, observed *apiv1.PerconaServerMySQLClusterSet) {
				errCond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetErrorReconcile)
				require.NotNil(t, errCond)
				assert.Equal(t, metav1.ConditionTrue, errCond.Status)
				assert.Equal(t, "ClusterSetManagerError", errCond.Reason)
				assert.Equal(t, "connection refused", errCond.Message)

				readyCond := meta.FindStatusCondition(observed.Status.Conditions, apiv1.ConditionClusterSetReady)
				require.NotNil(t, readyCond)
				assert.Equal(t, metav1.ConditionUnknown, readyCond.Status)
				assert.Equal(t, "ClusterSetManagerError", readyCond.Reason)
				assert.Equal(t, "connection refused", readyCond.Message)
				assertNodesUnknown(t, observed)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := clientgoscheme.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add client-go scheme")
			}
			if err := apiv1.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add apis scheme")
			}

			clusterSet := tc.clusterSet()
			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(clusterSet).
				WithStatusSubresource(clusterSet).
				Build()

			r := &PerconaServerMySQLClusterSetReconciler{
				Client: cl,
				Scheme: scheme,
			}
			err := r.reconcileErrorCondition(t.Context(), clusterSet, tc.rErr)
			require.NoError(t, err)

			observed := &apiv1.PerconaServerMySQLClusterSet{}
			err = cl.Get(t.Context(), client.ObjectKeyFromObject(baseClusterSet), observed)
			require.NoError(t, err)
			tc.asserts(t, observed)
		})
	}
}

func TestClustersetRole(t *testing.T) {
	pcs := &apiv1.PerconaServerMySQLClusterSet{Name: "cs", Namespace: "ns"}

	role := clustersetRole(pcs)

	assert.Equal(t, "cs-clusterset", role.Name)
	assert.Equal(t, "ns", role.Namespace)
	assert.Equal(t, []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{""}, Resources: []string{"pods/exec"}, Verbs: []string{"get", "create"}},
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}},
		{APIGroups: []string{apiv1.GroupVersion.Group}, Resources: []string{"perconaservermysqlclustersets"}, Verbs: []string{"get"}},
	}, role.Rules)
}
