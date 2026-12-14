package ps

import (
	"testing"

	"github.com/stretchr/testify/assert"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
)

func TestBinlogPurgeOutcome(t *testing.T) {
	complete := &batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	failed := &batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded"}
	to := binlogPurgeRequest{to: "binlog.000003"}
	before := binlogPurgeRequest{before: "2026-09-09T13:00:00Z"}

	tests := map[string]struct {
		req             binlogPurgeRequest
		finished        *batchv1.JobCondition
		output          string
		expectedOutcome purgeOutcome
		expectedMsg     []string
	}{
		"success": {
			req:             to,
			finished:        complete,
			output:          `{"status":"success","up_to":"binlog.000002","first":"binlog.000001","purged":2}`,
			expectedOutcome: outcomeSucceeded,
			expectedMsg: []string{"Purged 2 binary logs from binlog.000001 up to binlog.000002",
				"requested to purge binary logs before binlog.000003", "cluster-binlog-purger"},
		},
		"success by timestamp": {
			req:             before,
			finished:        complete,
			output:          `{"status":"success","up_to":"binlog.000002","first":"binlog.000001","purged":2}`,
			expectedOutcome: outcomeSucceeded,
			expectedMsg:     []string{"up to binlog.000002", "before 2026-09-09T13:00:00Z"},
		},
		"nothing to purge": {
			req:             before,
			finished:        complete,
			output:          `{"status":"nothing_to_purge","message":"no binary logs"}`,
			expectedOutcome: outcomeNothingToPurge,
			expectedMsg:     []string{"No binary logs to purge before 2026-09-09T13:00:00Z"},
		},
		"nothing to purge before the oldest binlog": {
			req:             binlogPurgeRequest{to: "binlog.000001"},
			finished:        complete,
			output:          `{"status":"nothing_to_purge","message":"binlog.000001 is the oldest binary log"}`,
			expectedOutcome: outcomeNothingToPurge,
			expectedMsg:     []string{"No binary logs to purge before binlog.000001", "oldest binary log"},
		},
		"partial purge": {
			req:             to,
			finished:        complete,
			output:          `{"status":"warning","up_to":"binlog.000002","first":"binlog.000001","purged":2,"message":"cannot delete binlog.000001"}`,
			expectedOutcome: outcomePartiallyFailed,
			expectedMsg:     []string{"cannot delete binlog.000001", "binlog.000002"},
		},
		"error": {
			req:             to,
			finished:        failed,
			output:          `{"status":"error","message":"binlog_server list failed: cannot open storage"}`,
			expectedOutcome: outcomeFailed,
			expectedMsg:     []string{"binlog_server list failed: cannot open storage"},
		},
		"requested binlog not found": {
			req:             to,
			finished:        complete,
			output:          `{"status":"invalid_request","message":"binary log binlog.000003: binary log is not present in the storage"}`,
			expectedOutcome: outcomeInvalidRequest,
			expectedMsg: []string{"Invalid request to purge binary logs",
				"binary log binlog.000003: binary log is not present in the storage"},
		},
		"complete without result": {
			req:             to,
			finished:        complete,
			expectedOutcome: outcomeResultUnknown,
			expectedMsg:     []string{"result is not available", "before binlog.000003", "fully or partially", "cluster-binlog-purger"},
		},
		"complete with unparsable result": {
			req:             to,
			finished:        complete,
			output:          `{"status":"warn`,
			expectedOutcome: outcomeResultUnknown,
			expectedMsg:     []string{"result is not available"},
		},
		"failed with binlog_server response in logs": {
			req:             to,
			finished:        failed,
			output:          "[info] purging\n" + `{"status":"error","message":"binlog composite name is too short"}`,
			expectedOutcome: outcomeFailed,
			expectedMsg:     []string{"binlog composite name is too short"},
		},
		"failed without output": {
			req:             to,
			finished:        failed,
			expectedOutcome: outcomeFailed,
			expectedMsg:     []string{"BackoffLimitExceeded"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			outcome, msg := binlogPurgeOutcome(tt.req, "cluster-binlog-purger", tt.finished, tt.output)
			assert.Equal(t, tt.expectedOutcome, outcome)
			for _, s := range tt.expectedMsg {
				assert.Contains(t, msg, s)
			}
		})
	}
}
