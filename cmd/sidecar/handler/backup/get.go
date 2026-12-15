package backup

import (
	"encoding/json"
	"net/http"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	xb "github.com/percona/percona-server-mysql-operator/pkg/xtrabackup"
)

func (h *Handler) getBackupHandler(w http.ResponseWriter, req *http.Request) {
	defer req.Body.Close() //nolint:errcheck
	log := logf.Log.WithName("sidecar").WithName("get backup")

	if !h.status.isRunning.Load() {
		http.Error(w, "backup is not running", http.StatusNotFound)
		return
	}

	data, err := json.Marshal(runningBackupInfo(h.status.getBackupConfig()))
	if err != nil {
		log.Error(err, "failed to marshal data")
		http.Error(w, "get backup failed", http.StatusInternalServerError)
		return
	}

	_, err = w.Write(data)
	if err != nil {
		log.Error(err, "failed to write data")
		http.Error(w, "get backup failed", http.StatusInternalServerError)
		return
	}
}

func runningBackupInfo(conf *xb.BackupConfig) *xb.BackupConfig {
	if conf == nil {
		return nil
	}
	return &xb.BackupConfig{
		Destination: conf.Destination,
		Type:        conf.Type,
	}
}
