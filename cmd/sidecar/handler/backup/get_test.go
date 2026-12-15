package backup

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	xb "github.com/percona/percona-server-mysql-operator/pkg/xtrabackup"
)

func TestGetRunningBackup(t *testing.T) {
	h := new(Handler)
	require.True(t, h.status.tryRunBackup())
	h.status.setBackupConfig(xb.BackupConfig{
		Destination: "dest/b1",
		Type:        apiv1.BackupStorageS3,
		S3:          xb.BackupConfigS3{Bucket: "bkt", AccessKey: "AKIA", SecretKey: "s3cr3t"},
		GCS:         xb.BackupConfigGCS{AccessKey: "g-ak", SecretKey: "g-sk"},
		Azure:       xb.BackupConfigAzure{AccessKey: "az-ak"},
	})

	rec := httptest.NewRecorder()
	h.getBackupHandler(rec, httptest.NewRequest(http.MethodGet, "/backup/", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	for _, secret := range []string{"AKIA", "s3cr3t", "g-ak", "g-sk", "az-ak"} {
		assert.NotContains(t, rec.Body.String(), secret)
	}

	got := xb.BackupConfig{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "dest/b1", got.Destination)
	assert.Equal(t, apiv1.BackupStorageS3, got.Type)
}
