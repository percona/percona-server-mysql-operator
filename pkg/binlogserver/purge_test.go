package binlogserver

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func purgeEntries() []BinlogEntry {
	return []BinlogEntry{
		{Name: "binlog.000001", MinTimestamp: "2026-09-09T12:00:00", MaxTimestamp: "2026-09-09T12:30:00"},
		{Name: "binlog.000002", MinTimestamp: "2026-09-09T12:30:00", MaxTimestamp: "2026-09-09T13:00:00"},
		{Name: "binlog.000003", MinTimestamp: "2026-09-09T13:00:00", MaxTimestamp: "2026-09-09T13:30:00"},
		{Name: "binlog.000004", MinTimestamp: "2026-09-09T13:30:00", MaxTimestamp: "2026-09-09T14:00:00"},
	}
}

func TestLastBinlogBefore(t *testing.T) {
	tests := map[string]struct {
		before   string
		expected string
		noPurge  bool
	}{
		"before the archive":             {before: "2026-09-09T11:00:00Z", noPurge: true},
		"equal to max of the first":      {before: "2026-09-09T12:30:00Z", noPurge: true},
		"after max of the first":         {before: "2026-09-09T12:30:01Z", expected: "binlog.000001"},
		"inside the second":              {before: "2026-09-09T12:45:00Z", expected: "binlog.000001"},
		"after max of the third":         {before: "2026-09-09T13:45:00Z", expected: "binlog.000003"},
		"after the archive":              {before: "2030-01-01T00:00:00Z", expected: "binlog.000003"},
		"offset is converted to UTC":     {before: "2026-09-09T15:00:01+02:00", expected: "binlog.000002"},
		"fraction of second is dropped":  {before: "2026-09-09T12:30:00.9Z", noPurge: true},
		"mysql format is treated as UTC": {before: "2026-09-09 13:00:01", expected: "binlog.000002"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			before, err := ParsePurgeTimestamp(tt.before)
			require.NoError(t, err)

			got, err := LastBinlogBefore(purgeEntries(), before)
			if tt.noPurge {
				require.ErrorIs(t, err, ErrNothingToPurge)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestLastBinlogBeforeEdgeCases(t *testing.T) {
	future := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("empty storage", func(t *testing.T) {
		_, err := LastBinlogBefore(nil, future)
		require.ErrorIs(t, err, ErrNothingToPurge)
	})

	t.Run("latest binlog is never returned", func(t *testing.T) {
		_, err := LastBinlogBefore(purgeEntries()[:1], future)
		require.ErrorIs(t, err, ErrNothingToPurge)
	})

	t.Run("binlog without events stops the search", func(t *testing.T) {
		entries := purgeEntries()
		entries[1].MinTimestamp, entries[1].MaxTimestamp = "", ""
		got, err := LastBinlogBefore(entries, future)
		require.NoError(t, err)
		assert.Equal(t, "binlog.000001", got)
	})

	t.Run("invalid max timestamp", func(t *testing.T) {
		entries := purgeEntries()
		entries[0].MaxTimestamp = "invalid"
		_, err := LastBinlogBefore(entries, future)
		require.ErrorContains(t, err, "binlog.000001")
		assert.NotErrorIs(t, err, ErrNothingToPurge)
	})
}

func TestParsePurgeTimestampInvalid(t *testing.T) {
	for _, value := range []string{"", "yesterday", "2026-13-01 00:00:00", "2026-09-09"} {
		_, err := ParsePurgeTimestamp(value)
		assert.Error(t, err, value)
	}
}

func TestBinlogBeforeName(t *testing.T) {
	tests := map[string]struct {
		name     string
		expected string
		err      error
	}{
		"oldest binlog":   {name: "binlog.000001", err: ErrNothingToPurge},
		"second binlog":   {name: "binlog.000002", expected: "binlog.000001"},
		"latest binlog":   {name: "binlog.000004", expected: "binlog.000003"},
		"missing binlog":  {name: "binlog.000009", err: ErrBinlogNotFound},
		"partial name":    {name: "binlog.00000", err: ErrBinlogNotFound},
		"different index": {name: "mysql-bin.000002", err: ErrBinlogNotFound},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := BinlogBeforeName(purgeEntries(), tt.name)
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}

	t.Run("empty storage", func(t *testing.T) {
		_, err := BinlogBeforeName(nil, "binlog.000001")
		require.ErrorIs(t, err, ErrBinlogNotFound)
		assert.ErrorContains(t, err, "binlog.000001")
	})
}

func TestResolvePurgeTarget(t *testing.T) {
	got, err := ResolvePurgeTarget(purgeEntries(), "binlog.000003", "")
	require.NoError(t, err)
	assert.Equal(t, "binlog.000002", got)

	got, err = ResolvePurgeTarget(purgeEntries(), "", "2026-09-09T13:45:00Z")
	require.NoError(t, err)
	assert.Equal(t, "binlog.000003", got)

	_, err = ResolvePurgeTarget(purgeEntries(), "binlog.000001", "")
	require.ErrorIs(t, err, ErrNothingToPurge)

	_, err = ResolvePurgeTarget(purgeEntries(), "", "yesterday")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNothingToPurge)
}

func TestParseListResponse(t *testing.T) {
	tests := map[string]string{
		"compact": `{"status":"success","result":[{"name":"binlog.000001","max_timestamp":"2026-02-09T17:22:08"}]}`,
		"after log lines": "[2026-02-09 17:22:01] [info] opened storage {s3}\n" +
			`{"status":"success","result":[{"name":"binlog.000001","max_timestamp":"2026-02-09T17:22:08"}]}` + "\n",
		"indented": `[info] opened storage
{
  "status": "success",
  "result": [
    {
      "name": "binlog.000001",
      "max_timestamp": "2026-02-09T17:22:08"
    }
  ]
}
`,
	}
	for name, output := range tests {
		t.Run(name, func(t *testing.T) {
			resp, err := ParseListResponse(output)
			require.NoError(t, err)
			assert.Equal(t, ResponseStatusSuccess, resp.Status)
			require.Len(t, resp.Result, 1)
			assert.Equal(t, "binlog.000001", resp.Result[0].Name)
			assert.Equal(t, "2026-02-09T17:22:08", resp.Result[0].MaxTimestamp)
		})
	}

	for name, output := range map[string]string{
		"empty":         "",
		"no JSON":       "[error] something went wrong",
		"truncated":     `{"status":"success","result":[`,
		"trailing text": `{"status":"success"}` + "\n[info] done",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseListResponse(output)
			assert.Error(t, err)
		})
	}
}

func TestParsePurgeResponseWarning(t *testing.T) {
	resp, err := ParsePurgeResponse("[info] purging\n" +
		`{"status":"warning","result":[{"name":"binlog.000001"},{"name":"binlog.000002"}],"message":"cannot delete binlog.000001"}`)
	require.NoError(t, err)
	assert.Equal(t, ResponseStatusWarning, resp.Status)
	assert.Len(t, resp.Result, 2)
	assert.Equal(t, "cannot delete binlog.000001", resp.Message)
}

func TestParsePurgeResult(t *testing.T) {
	result, err := ParsePurgeResult("[info] purging\n" + `{"status":"success","up_to":"binlog.000002","first":"binlog.000001","purged":2}`)
	require.NoError(t, err)
	assert.Equal(t, &PurgeResult{Status: PurgeStatusSuccess, UpTo: "binlog.000002", First: "binlog.000001", Purged: 2}, result)

	_, err = ParsePurgeResult(`{"status":"success","result":[]}` + "\n" + `{"status":"unknown"}`)
	require.ErrorContains(t, err, "unknown purge status")

	// The response of binlog_server is not a PurgeResult.
	_, err = ParsePurgeResult(`{"version":1,"status":"","result":[]}`)
	require.Error(t, err)
}

func TestPurgerArgs(t *testing.T) {
	config := ConfigMountPath + "/" + ConfigKey
	assert.Equal(t, []string{"--config", config, "--to", "binlog.000002"}, PurgerArgs("binlog.000002", ""))
	assert.Equal(t, []string{"--config", config, "--before", "2026-09-09 13:00:00"}, PurgerArgs("", "2026-09-09 13:00:00"))
}

func TestPurgeJob(t *testing.T) {
	t.Run("to binlog", func(t *testing.T) {
		cr := newTestCR("cluster", "ns")
		job := PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "binlog.000003", "")

		to, before := PurgeJobRequest(job)
		assert.Equal(t, "binlog.000003", to)
		assert.Empty(t, before)

		podSpec := job.Spec.Template.Spec
		assert.Equal(t, corev1.RestartPolicyNever, podSpec.RestartPolicy)

		// The init container copies the purge helper to the bin volume.
		require.Len(t, podSpec.InitContainers, 1)
		assert.Equal(t, "init-image", podSpec.InitContainers[0].Image)
		assert.Contains(t, podSpec.InitContainers[0].VolumeMounts, corev1.VolumeMount{Name: apiv1.BinVolumeName, MountPath: apiv1.BinVolumePath})
		assert.Contains(t, podSpec.Volumes, corev1.Volume{
			Name:     apiv1.BinVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		})

		require.Len(t, podSpec.Containers, 1)
		container := podSpec.Containers[0]
		assert.Equal(t, PurgeContainerName, container.Name)
		assert.Equal(t, []string{PurgerBinary}, container.Command)
		assert.Equal(t, PurgerArgs("binlog.000003", ""), container.Args)
		assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: apiv1.BinVolumeName, MountPath: apiv1.BinVolumePath})
		assert.Equal(t, corev1.TerminationMessageFallbackToLogsOnError, container.TerminationMessagePolicy)
		assert.Equal(t, corev1.TerminationMessagePathDefault, container.TerminationMessagePath)
	})

	t.Run("before timestamp", func(t *testing.T) {
		cr := newTestCR("cluster", "ns")
		job := PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "", "2026-09-09 13:00:00")

		to, before := PurgeJobRequest(job)
		assert.Empty(t, to)
		assert.Equal(t, "2026-09-09 13:00:00", before)
		assert.NotContains(t, job.Annotations, naming.AnnotationPurgeBinlogsTo.String())
		assert.Equal(t, PurgerArgs("", "2026-09-09 13:00:00"), job.Spec.Template.Spec.Containers[0].Args)
	})

	t.Run("S3 CA bundle", func(t *testing.T) {
		cr := newTestCR("cluster", "ns")
		cr.Spec.Backup.PiTR.BinlogServer.Storage.S3.CABundle = &apiv1.CABundleSecretSelector{Name: "ca", Key: "ca.crt"}
		job := PurgeJob(cr, cr.Spec.Backup.PiTR.BinlogServer, "init-image", "binlog.000003", "")

		podSpec := job.Spec.Template.Spec
		require.Len(t, podSpec.InitContainers, 1)
		assert.Contains(t, podSpec.InitContainers[0].VolumeMounts, corev1.VolumeMount{Name: naming.S3CertsVolumeName, MountPath: naming.S3CertsMountPath})
		assert.Contains(t, podSpec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      naming.S3CertsVolumeName,
			MountPath: naming.SystemCABundlePath,
			SubPath:   "ca-bundle.crt",
			ReadOnly:  true,
		})
	})
}
