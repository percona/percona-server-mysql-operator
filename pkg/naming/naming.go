package naming

const (
	perconaPrefix      = "percona.com/"
	mysqlPerconaPrefix = "mysql.percona.com/"
)

const (
	LabelCluster = perconaPrefix + "cluster"
)

const (
	LabelMySQLPrimary = mysqlPerconaPrefix + "primary"
	LabelExposed      = perconaPrefix + "exposed"
)

const (
	LabelBackupType     = perconaPrefix + "backup-type"
	LabelBackupAncestor = perconaPrefix + "backup-ancestor"
)

const (
	FinalizerDeleteSSL            = perconaPrefix + "delete-ssl"
	FinalizerDeletePodsInOrder    = perconaPrefix + "delete-mysql-pods-in-order"
	FinalizerDeleteBackup         = perconaPrefix + "delete-backup"
	FinalizerDeleteMySQLPvc       = perconaPrefix + "delete-mysql-pvc"
	FinalizerClusterSetProtection = perconaPrefix + "clusterset-protection"
)

const (
	FinalizerClusterSetDissolve = perconaPrefix + "clusterset-dissolve"
)

type AnnotationKey string

func (s AnnotationKey) String() string {
	return string(s)
}

const (
	AnnotationSecretHash               AnnotationKey = perconaPrefix + "last-applied-secret"
	AnnotationConfigHash               AnnotationKey = perconaPrefix + "configuration-hash"
	AnnotationTLSHash                  AnnotationKey = perconaPrefix + "last-applied-tls"
	AnnotationPasswordsUpdated         AnnotationKey = perconaPrefix + "passwords-updated"
	AnnotationLastConfigHash           AnnotationKey = perconaPrefix + "last-config-hash"
	AnnotationRescanNeeded             AnnotationKey = perconaPrefix + "rescan-needed"
	AnnotationPVCResizeInProgress      AnnotationKey = perconaPrefix + "pvc-resize-in-progress"
	AnnotationBaseBackupName           AnnotationKey = perconaPrefix + "base-backup-name"
	AnnotationClusterSetRecoveryNeeded AnnotationKey = perconaPrefix + "clusterset-recovery-needed"
	AnnotationClusterSetRejoinCluster  AnnotationKey = perconaPrefix + "clusterset-rejoin-cluster"
	AnnotationStaleAdvertisedAddress   AnnotationKey = perconaPrefix + "stale-advertised-address"
	AnnotationLastAppliedConfig        AnnotationKey = perconaPrefix + "last-applied-config"
	AnnotationLastReloadedTLS          AnnotationKey = perconaPrefix + "last-reloaded-tls"
	AnnotationLastPodTemplateHash      AnnotationKey = perconaPrefix + "last-pod-template-hash"

	// AnnotationForcePromote asks the operator to promote a replica even though
	// the transactions stranded on the dead primary could not be recovered. Its
	// value is a MySQL pod name, or "true" to let the operator pick one. It is
	// refused while the cluster has a writable primary.
	AnnotationForcePromote AnnotationKey = perconaPrefix + "force-promote-with-possible-data-loss"

	// AnnotationPurgeBinlogsTo asks the operator to purge binary logs stored by
	// the binlog server. Like MySQL's PURGE BINARY LOGS TO, it purges all binary
	// logs before the given one, which is kept. The operator
	// removes the annotation once the purge is finished and reports the result in
	// an event; a failure is also kept in the BinlogPurgeInProgress condition. To cancel a running purge, remove the annotation
	// and delete the purge Job.
	AnnotationPurgeBinlogsTo AnnotationKey = perconaPrefix + "purge-binlogs-to"

	// AnnotationPurgeBinlogsBefore asks the operator to purge binary logs stored by
	// the binlog server that contain only events older than the given timestamp,
	// in the same format as spec.pitr.date in restores. The latest binary log is
	// never purged. It can't be combined with AnnotationPurgeBinlogsTo.
	AnnotationPurgeBinlogsBefore AnnotationKey = perconaPrefix + "purge-binlogs-before"
)

const (
	TLSCAKey   = "ca.crt"
	TLSCertKey = "tls.crt"
	TLSKeyKey  = "tls.key"

	// AnnotationLogCollectorConfigHash rolls MySQL pods when the log collector
	// configuration changes. That config is mounted from ConfigMaps by a stable
	// name, so content changes do not alter the pod template on their own.
	AnnotationLogCollectorConfigHash AnnotationKey = perconaPrefix + "logcollector-config-hash"
)

const ClusterSetRecoveryFile = "/var/lib/mysql/clusterset-recovery"

// AwaitedSourceFile names the source an async pod replicated from before
// bootstrap reset its channel to stand alone, while that source had not come
// back. Async split recovery removes it from the pods it restarts.
const AwaitedSourceFile = "/var/lib/mysql/awaited-source"

func InternalHAProxyConfigMapName(clusterName string) string {
	return "internal-haproxy-config-" + clusterName
}
