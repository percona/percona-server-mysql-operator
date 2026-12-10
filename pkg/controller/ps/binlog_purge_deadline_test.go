package ps

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
)

func TestBinlogPurgeOutcomeReportsJobDeadline(t *testing.T) {
	deadlineExceeded := &batchv1.JobCondition{
		Type:   batchv1.JobFailed,
		Status: corev1.ConditionTrue,
		Reason: batchv1.JobReasonDeadlineExceeded,
	}

	status, reason, msg := binlogPurgeOutcome(binlogPurgeRequest{upTo: "binlog.000002"}, "cluster-binlog-purger",
		3*time.Hour+30*time.Minute, deadlineExceeded, "")
	assert.Equal(t, metav1.ConditionFalse, status)
	assert.Equal(t, apiv1.BinlogPurgeReasonDeadlineExceeded, reason)
	assert.Contains(t, msg, "didn't finish in 3h30m0s")
	assert.Contains(t, msg, "PSO_BINLOG_PURGE_TIMEOUT")
}

func TestCreateBinlogPurgeJobUsesTimeout(t *testing.T) {
	cr := binlogPurgeTestCluster(t)
	cr.Spec.Backup.PiTR.BinlogServer.Image = "binlog-server-image"
	cr.Spec.InitImage = "init-image"
	s3Secret := &corev1.Secret{
		Name:      "s3-secret",
		Namespace: cr.Namespace,
		Data: map[string][]byte{
			"AWS_ACCESS_KEY_ID":     []byte("key"),
			"AWS_SECRET_ACCESS_KEY": []byte("secret"),
		},
	}
	internalSecret := &corev1.Secret{
		Name:      cr.InternalSecretName(),
		Namespace: cr.Namespace,
		Data:      map[string][]byte{string(apiv1.UserReplication): []byte("repl-pass")},
	}
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr, s3Secret, internalSecret).Build()
	r := &PerconaServerMySQLReconciler{
		Client:             cl,
		Scheme:             cl.Scheme(),
		Recorder:           record.NewFakeRecorder(10),
		BinlogPurgeTimeout: 2 * time.Hour,
	}

	require.NoError(t, r.createBinlogPurgeJob(t.Context(), cr, "binlog.000003", ""))

	job := new(batchv1.Job)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKey{Name: binlogserver.PurgeJobName(cr), Namespace: cr.Namespace}, job))
	assert.Equal(t, 2*time.Hour, binlogserver.PurgeJobDeadline(job))
}
