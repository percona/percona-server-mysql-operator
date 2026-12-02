package naming

const (
	EnvMySQLStateFile    = "MYSQL_STATE_FILE"
	EnvMySQLNotifySocket = "MYSQL_NOTIFY_SOCKET"

	EnvMySQLNotifySocketInternal = "NOTIFY_SOCKET" // should only be set in the entrypoint

	EnvMySQLClusterType = "CLUSTER_TYPE"

	EnvBootstrapReadTimeout = "BOOTSTRAP_READ_TIMEOUT"

	EnvBootstrapCloneTimeout = "BOOTSTRAP_CLONE_TIMEOUT"

	EnvBootstrapCloneStallTimeout = "BOOTSTRAP_CLONE_STALL_TIMEOUT"

	EnvAsyncSourceRetryCount = "ASYNC_SOURCE_RETRY_COUNT"

	EnvAsyncSourceConnectRetry = "ASYNC_SOURCE_CONNECT_RETRY"

	EnvBackupsEnabled = "BACKUPS_ENABLED"

	EnvSSLCertFile = "SSL_CERT_FILE"

	// EnvMySQLAdvertisedAddressDir points to the directory holding one file per
	// pod with the address the pod announces as report_host.
	EnvMySQLAdvertisedAddressDir = "ADVERTISED_ADDRESS_DIR"
)
