package ps

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
)

func TestBinlogPurgeOutcome(t *testing.T) {
	complete := &batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	failed := &batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded"}
	upTo := binlogPurgeRequest{upTo: "binlog.000002"}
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
			req:            upTo,
			finished:       complete,
			output:         `{"status":"success","up_to":"binlog.000002","first":"binlog.000001","purged":2}`,
			expectedStatus: metav1.ConditionTrue,
			expectedReason: apiv1.BinlogPurgeReasonSucceeded,
			expectedMsg:    []string{"Purged 2 binary logs from binlog.000001 up to binlog.000002", "cluster-binlog-purger"},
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
		"partial purge": {
			req:            upTo,
			finished:       complete,
			output:         `{"status":"warning","up_to":"binlog.000002","first":"binlog.000001","purged":2,"message":"cannot delete binlog.000001"}`,
			expectedStatus: metav1.ConditionFalse,
			expectedReason: apiv1.BinlogPurgeReasonPartiallyFailed,
			expectedMsg:    []string{"cannot delete binlog.000001", "binlog.000002"},
		},
		"error": {
			req:            upTo,
			finished:       failed,
			output:         `{"status":"error","up_to":"binlog.000002","message":"cannot purge: target binlog name is not present in the storage"}`,
			expectedStatus: metav1.ConditionFalse,
			expectedReason: apiv1.BinlogPurgeReasonFailed,
			expectedMsg:    []string{"cannot purge: target binlog name is not present in the storage"},
		},
		"complete without result": {
			req:            upTo,
			finished:       complete,
			expectedStatus: metav1.ConditionTrue,
			expectedReason: apiv1.BinlogPurgeReasonSucceeded,
			expectedMsg:    []string{"Purged binary logs up to binlog.000002"},
		},
		"failed with binlog_server response in logs": {
			req:            upTo,
			finished:       failed,
			output:         "[info] purging\n" + `{"status":"error","message":"binlog composite name is too short"}`,
			expectedStatus: metav1.ConditionFalse,
			expectedReason: apiv1.BinlogPurgeReasonFailed,
			expectedMsg:    []string{"binlog composite name is too short"},
		},
		"failed without output": {
			req:            upTo,
			finished:       failed,
			expectedStatus: metav1.ConditionFalse,
			expectedReason: apiv1.BinlogPurgeReasonFailed,
			expectedMsg:    []string{"BackoffLimitExceeded"},
		},
		"deadline exceeded": {
			req: upTo,
			finished: &batchv1.JobCondition{
				Type:    batchv1.JobFailed,
				Status:  corev1.ConditionTrue,
				Reason:  batchv1.JobReasonDeadlineExceeded,
				Message: "Job was active longer than specified deadline",
			},
			expectedStatus: metav1.ConditionFalse,
			expectedReason: apiv1.BinlogPurgeReasonDeadlineExceeded,
			expectedMsg:    []string{"didn't finish in 1h0m0s", "may have been purged", "up to binlog.000002"},
		},
		"deadline exceeded while binlog_server was purging": {
			req: upTo,
			finished: &batchv1.JobCondition{
				Type:   batchv1.JobFailed,
				Status: corev1.ConditionTrue,
				Reason: batchv1.JobReasonDeadlineExceeded,
			},
			output:         `{"status":"error","up_to":"binlog.000002","message":"signal: killed"}`,
			expectedStatus: metav1.ConditionFalse,
			expectedReason: apiv1.BinlogPurgeReasonDeadlineExceeded,
			expectedMsg:    []string{"may have been purged"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			status, reason, msg := binlogPurgeOutcome(tt.req, "cluster-binlog-purger", time.Hour, tt.finished, tt.output)
			assert.Equal(t, tt.expectedStatus, status)
			assert.Equal(t, tt.expectedReason, reason)
			for _, s := range tt.expectedMsg {
				assert.Contains(t, msg, s)
			}
		})
	}
}
