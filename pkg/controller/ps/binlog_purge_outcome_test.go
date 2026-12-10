package ps

import (
	"testing"

	"github.com/stretchr/testify/assert"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
)

func TestBinlogPurgeOutcome(t *testing.T) {
	complete := &batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	failed := &batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded"}
	to := binlogPurgeRequest{to: "binlog.000003"}
	before := binlogPurgeRequest{before: "2026-09-09T13:00:00Z"}

	tests := map[string]struct {
		req            binlogPurgeRequest
		finished       *batchv1.JobCondition
		output         string
		expectedStatus metav1.ConditionStatus
		expectedReason string
		expectedMsg    []string
	}{
		"success": {
			req:            to,
			finished:       complete,
			output:         `{"status":"success","up_to":"binlog.000002","first":"binlog.000001","purged":2}`,
			expectedStatus: metav1.ConditionTrue,
			expectedReason: apiv1.BinlogPurgeReasonSucceeded,
			expectedMsg: []string{"Purged 2 binary logs from binlog.000001 up to binlog.000002",
				"requested to purge binary logs before binlog.000003", "cluster-binlog-purger"},
		},
		"success by timestamp": {
			req:            before,
			finished:       complete,
			output:         `{"status":"success","up_to":"binlog.000002","first":"binlog.000001","purged":2}`,
			expectedStatus: metav1.ConditionTrue,
			expectedReason: apiv1.BinlogPurgeReasonSucceeded,
			expectedMsg:    []string{"up to binlog.000002", "before 2026-09-09T13:00:00Z"},
		},
		"nothing to purge": {
			req:            before,
			finished:       complete,
			output:         `{"status":"nothing_to_purge","message":"no binary logs"}`,
			expectedStatus: metav1.ConditionTrue,
			expectedReason: apiv1.BinlogPurgeReasonNothingToPurge,
			expectedMsg:    []string{"No binary logs to purge before 2026-09-09T13:00:00Z"},
		},
		"nothing to purge before the oldest binlog": {
			req:            binlogPurgeRequest{to: "binlog.000001"},
			finished:       complete,
			output:         `{"status":"nothing_to_purge","message":"binlog.000001 is the oldest binary log"}`,
			expectedStatus: metav1.ConditionTrue,
			expectedReason: apiv1.BinlogPurgeReasonNothingToPurge,
			expectedMsg:    []string{"No binary logs to purge before binlog.000001", "oldest binary log"},
		},
		"partial purge": {
			req:            to,
			finished:       complete,
			output:         `{"status":"warning","up_to":"binlog.000002","first":"binlog.000001","purged":2,"message":"cannot delete binlog.000001"}`,
			expectedStatus: metav1.ConditionFalse,
			expectedReason: apiv1.BinlogPurgeReasonPartiallyFailed,
			expectedMsg:    []string{"cannot delete binlog.000001", "binlog.000002"},
		},
		"error": {
			req:            to,
			finished:       failed,
			output:         `{"status":"error","message":"binary log binlog.000003: binary log is not present in the storage"}`,
			expectedStatus: metav1.ConditionFalse,
			expectedReason: apiv1.BinlogPurgeReasonFailed,
			expectedMsg:    []string{"binary log binlog.000003: binary log is not present in the storage"},
		},
		"complete without result": {
			req:            to,
			finished:       complete,
			expectedStatus: metav1.ConditionTrue,
			expectedReason: apiv1.BinlogPurgeReasonSucceeded,
			expectedMsg:    []string{"Purged binary logs before binlog.000003"},
		},
		"failed with binlog_server response in logs": {
			req:            to,
			finished:       failed,
			output:         "[info] purging\n" + `{"status":"error","message":"binlog composite name is too short"}`,
			expectedStatus: metav1.ConditionFalse,
			expectedReason: apiv1.BinlogPurgeReasonFailed,
			expectedMsg:    []string{"binlog composite name is too short"},
		},
		"failed without output": {
			req:            to,
			finished:       failed,
			expectedStatus: metav1.ConditionFalse,
			expectedReason: apiv1.BinlogPurgeReasonFailed,
			expectedMsg:    []string{"BackoffLimitExceeded"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			status, reason, msg := binlogPurgeOutcome(tt.req, "cluster-binlog-purger", tt.finished, tt.output)
			assert.Equal(t, tt.expectedStatus, status)
			assert.Equal(t, tt.expectedReason, reason)
			for _, s := range tt.expectedMsg {
				assert.Contains(t, msg, s)
			}
		})
	}
}
