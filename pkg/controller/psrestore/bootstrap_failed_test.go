package psrestore

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/xtrabackup"
)

func TestRestoreFailsWhenClusterBootstrapFails(t *testing.T) {
	const (
		namespace   = "some-namespace"
		clusterName = "ps-cluster"
		restoreName = "restore"
		restoreUID  = "restore-uid"

		failureMessage = "pod ps-cluster-mysql-0 failed to bootstrap: tables with a storage engine Group Replication does not support: app.t1"
	)

	jobCompletion := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	afterJob := metav1.NewTime(jobCompletion.Add(30 * time.Minute))
	beforeJob := metav1.NewTime(jobCompletion.Add(-30 * time.Minute))

	bootstrapFailed := func(status metav1.ConditionStatus, at metav1.Time) func(*apiv1.PerconaServerMySQL) {
		return func(c *apiv1.PerconaServerMySQL) {
			meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
				Type:               apiv1.ConditionBootstrapFailed,
				Status:             status,
				Reason:             mysql.BootstrapFailureIncompatibleTables,
				Message:            failureMessage,
				LastTransitionTime: at,
			})
		}
	}

	tests := map[string]struct {
		mutateCluster []func(*apiv1.PerconaServerMySQL)
		wantState     apiv1.RestoreState
		wantStateDesc string
		wantLease     bool
	}{
		"group replication cluster failed to bootstrap": {
			mutateCluster: []func(*apiv1.PerconaServerMySQL){
				func(c *apiv1.PerconaServerMySQL) { c.Status.State = apiv1.StateError },
				bootstrapFailed(metav1.ConditionTrue, afterJob),
			},
			wantState:     apiv1.RestoreFailed,
			wantStateDesc: "cluster failed to bootstrap after restore: " + failureMessage,
		},
		"bootstrap failure wins over a stale initializing state": {
			mutateCluster: []func(*apiv1.PerconaServerMySQL){
				func(c *apiv1.PerconaServerMySQL) { c.Status.State = apiv1.StateInitializing },
				bootstrapFailed(metav1.ConditionTrue, afterJob),
			},
			wantState:     apiv1.RestoreFailed,
			wantStateDesc: "cluster failed to bootstrap after restore: " + failureMessage,
		},
		"async cluster failed to bootstrap": {
			mutateCluster: []func(*apiv1.PerconaServerMySQL){
				func(c *apiv1.PerconaServerMySQL) {
					c.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
					c.Status.State = apiv1.StateError
				},
				bootstrapFailed(metav1.ConditionTrue, afterJob),
			},
			wantState:     apiv1.RestoreFailed,
			wantStateDesc: "cluster failed to bootstrap after restore: " + failureMessage,
		},
		"bootstrap failed condition that is not true keeps waiting": {
			mutateCluster: []func(*apiv1.PerconaServerMySQL){
				func(c *apiv1.PerconaServerMySQL) { c.Status.State = apiv1.StateInitializing },
				bootstrapFailed(metav1.ConditionFalse, afterJob),
			},
			wantState:     apiv1.RestoreRunning,
			wantStateDesc: "Waiting for cluster to become ready after restore",
			wantLease:     true,
		},
		"bootstrap failure from before the restore job completed keeps waiting": {
			mutateCluster: []func(*apiv1.PerconaServerMySQL){
				func(c *apiv1.PerconaServerMySQL) { c.Status.State = apiv1.StateError },
				bootstrapFailed(metav1.ConditionTrue, beforeJob),
			},
			wantState:     apiv1.RestoreRunning,
			wantStateDesc: "Waiting for cluster to become ready after restore",
			wantLease:     true,
		},
		"cluster in error without a bootstrap failure keeps waiting": {
			mutateCluster: []func(*apiv1.PerconaServerMySQL){
				func(c *apiv1.PerconaServerMySQL) { c.Status.State = apiv1.StateError },
			},
			wantState:     apiv1.RestoreRunning,
			wantStateDesc: "Waiting for cluster to become ready after restore",
			wantLease:     true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()

			cluster := readDefaultCluster(t, clusterName, namespace)
			for _, mutate := range tc.mutateCluster {
				mutate(cluster)
			}

			restore := readDefaultRestore(t, restoreName, namespace)
			restore.UID = types.UID(restoreUID)
			restore.Spec.ClusterName = clusterName
			restore.Status.State = apiv1.RestoreRunning

			completed := batchv1.JobStatus{
				CompletionTime: &jobCompletion,
				Conditions: []batchv1.JobCondition{{
					Type:   batchv1.JobComplete,
					Status: corev1.ConditionTrue,
				}},
			}
			restoreJob := &batchv1.Job{
				Name: xtrabackup.RestoreJobName(cluster, restore), Namespace: namespace,
				Status: completed,
			}
			prepareJob := &batchv1.Job{
				Name: xtrabackup.PrepareJobName(restore), Namespace: namespace,
				Status: completed,
			}

			leaseName := naming.RestoreLeaseName(clusterName)
			lease := &coordv1.Lease{
				Name: leaseName, Namespace: namespace,
				Spec: coordv1.LeaseSpec{
					HolderIdentity: new(naming.LeaseHolderName(restoreName, restoreUID)),
				},
			}

			cl := buildFakeClient(t, cluster, restore, restoreJob, prepareJob, lease)
			r := reconciler(cl)

			for range 2 {
				_, err := r.Reconcile(ctx, controllerruntime.Request{
					Name: restoreName, Namespace: namespace,
				})
				require.NoError(t, err)

				got := new(apiv1.PerconaServerMySQLRestore)
				require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(restore), got))
				assert.Equal(t, tc.wantState, got.Status.State)
				assert.Equal(t, tc.wantStateDesc, got.Status.StateDesc)
				assert.Zero(t, got.Status.ErroredGeneration)
			}

			err := cl.Get(ctx, types.NamespacedName{Name: leaseName, Namespace: namespace}, new(coordv1.Lease))
			if tc.wantLease {
				require.NoError(t, err)
			} else {
				assert.True(t, k8serrors.IsNotFound(err), "restore lease is still held: %v", err)
			}
		})
	}
}
