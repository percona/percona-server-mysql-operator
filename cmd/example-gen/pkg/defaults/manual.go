package defaults

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/version"
)

// ManualCluster sets default values for empty fields in example cr.yaml
// that are not set by CheckNSetDefaults and cannot be set via PresetDefaults.
func ManualCluster(cr *apiv1.PerconaServerMySQL) {
	cr.Spec.CRVersion = version.Version()
	cr.Spec.ClusterServiceDNSSuffix = "cluster.local"
	cr.Spec.UpdateStrategy = "SmartUpdate"
	cr.Spec.InitContainer.Image = ImageInitContainer
	cr.Spec.IgnoreAnnotations = []string{"service.beta.kubernetes.io/aws-load-balancer-backend-protocol"}
	cr.Spec.IgnoreLabels = []string{"rack"}

	mysqlDefaults(&cr.Spec.MySQL)
	haproxyDefaults(cr.Spec.Proxy.HAProxy)
	routerDefaults(cr.Spec.Proxy.Router)
	orchestratorDefaults(&cr.Spec.Orchestrator)
	pmmDefaults(cr.Spec.PMM)
	logCollectorDefaults(cr.Spec.LogCollector)
	toolkitDefaults(cr.Spec.Toolkit)
	backupDefaults(cr.Spec.Backup)
	customUserDefaults(&cr.Spec)
}

func mysqlDefaults(spec *apiv1.MySQLSpec) {
	podSpecDefaults(&spec.PodSpec, ImageMySQL, resources("4Gi", "2", "8Gi", "4"), configurationMySQL, 600, envList("BOOTSTRAP_READ_TIMEOUT", "600", "ASYNC_SOURCE_RETRY_COUNT", "3", "ASYNC_SOURCE_CONNECT_RETRY", "60", "BOOTSTRAP_CLONE_STALL_TIMEOUT", "900"), envFromList("mysql-env-secret"))

	spec.AutoRecovery = true
	spec.VolumeSpec = nil
	spec.ExposePrimary.Enabled = true

	spec.AutoConfig.Enabled = new(true)
	spec.AutoConfig.LoadType = apiv1.AutoConfigLoadTypeSomeWrites
	spec.AutoConfig.Version = "8.4.0"

	spec.Bootstrap.Mode = new(apiv1.BootstrapModeAuto)

	c := func(name string) corev1.Container {
		return corev1.Container{
			Name:    name,
			Image:   "busybox",
			Command: []string{"sleep", "30d"},
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      "memory-vol",
					MountPath: "/var/log/app/memory",
				},
			},
			LivenessProbe:   &corev1.Probe{},
			ReadinessProbe:  &corev1.Probe{},
			StartupProbe:    &corev1.Probe{},
			Lifecycle:       &corev1.Lifecycle{},
			SecurityContext: &corev1.SecurityContext{},
			Resources:       resources("16M", "", "", ""),
		}
	}
	spec.Sidecars = []corev1.Container{
		c("noop-memory"),
		c("noop-pvc"),
	}
	spec.SidecarVolumes = []corev1.Volume{
		{
			Name: "memory-vol",
			EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium: corev1.StorageMediumMemory,
			},
		},
	}
}

func haproxyDefaults(spec *apiv1.HAProxySpec) {
	podSpecDefaults(&spec.PodSpec, ImageHAProxy, resources("1Gi", "600m", "1Gi", "700m"), configurationHAProxy, 30, envList("HA_CONNECTION_TIMEOUT", "600"), envFromList("haproxy-env-secret"))

	spec.Enabled = true
	spec.SidecarResources = map[string]corev1.ResourceRequirements{
		"mysql-monit": resources("64Mi", "50m", "128Mi", "100m"),
	}
}

func routerDefaults(spec *apiv1.MySQLRouterSpec) {
	podSpecDefaults(&spec.PodSpec, ImageRouter, resources("256M", "", "256M", ""), configurationRouter, 30, envList("ROUTER_ENV", "VALUE"), envFromList("router-env-secret"))

	spec.Enabled = false
	p := func(name string, port int32, targetPort int) corev1.ServicePort {
		servicePort := corev1.ServicePort{Name: name, Port: port}
		if targetPort != 0 {
			servicePort.TargetPort = intstr.FromInt(targetPort)
		}
		return servicePort
	}
	spec.Ports = []corev1.ServicePort{
		p("http", 8443, 0),
		p("rw-default", 3306, 6446),
		p("read-write", 6446, 0),
		p("read-only", 6447, 0),
		p("x-read-write", 6448, 0),
		p("x-read-only", 6449, 0),
		p("x-default", 33060, 0),
		p("rw-admin", 33062, 0),
		p("custom-port", 1111, 6446),
	}
}

func orchestratorDefaults(spec *apiv1.OrchestratorSpec) {
	podSpecDefaults(&spec.PodSpec, ImageOrchestrator, resources("128M", "", "512M", ""), "", 30, envList("ORC_ENV", "VALUE"), envFromList("orc-env-secret"))

	spec.Enabled = false
	spec.Configuration = `{"ReasonableReplicationLagSeconds": 60, "ReasonableMaintenanceReplicationLagSeconds": 120}`
	spec.Failover = &apiv1.FailoverSpec{
		Timeout:   "1h",
		OnTimeout: apiv1.FailoverPolicyAbort,
	}
	spec.ServiceAccountName = "percona-server-mysql-operator-orchestrator"
	spec.PodSecurityContext = &corev1.PodSecurityContext{
		SupplementalGroups: []int64{1001},
	}
}

func pmmDefaults(spec *apiv1.PMMSpec) {
	spec.Image = ImagePMM
	spec.Resources = resources("150M", "300m", "256M", "400m")
	spec.ServerHost = "monitoring-service"
	spec.CustomClusterName = "cluster1-custom"
	spec.MySQLParams = "PMM_ADMIN_CUSTOM_PARAMS"
	spec.HAProxyParams = "PMM_ADMIN_CUSTOM_PARAMS"
}

func logCollectorDefaults(spec *apiv1.LogCollectorSpec) {
	if spec == nil {
		return
	}

	spec.Enabled = new(true)
	spec.Image = ImageLogCollector
	spec.Resources = resources("150M", "300m", "200M", "350m")
	spec.LivenessProbe = tcpProbe(2020, 30, 15)
	spec.ReadinessProbe = tcpProbe(2020, 5, 10)
	spec.Configuration = `pipeline:
  filters:
    - name: record_modifier
      match: "*"
      record:
        - cluster_name cluster1
`

	if spec.LogRotate != nil {
		spec.LogRotate.LivenessProbe = execProbe([]string{"/bin/true"}, 30, 15)
		spec.LogRotate.ReadinessProbe = execProbe([]string{"/bin/true"}, 5, 10)
		spec.LogRotate.Schedule = "0 0 * * *"
		spec.LogRotate.ExtraConfig = corev1.LocalObjectReference{Name: "my-logrotate-config"}
		spec.LogRotate.Configuration = `/var/lib/mysql/log/*.log {
    daily
    minsize 10M
    maxsize 100M
    rotate 7
    missingok
    nocompress
    notifempty
    nocreate
    sharedscripts
    postrotate
        /opt/percona/logcollector/logrotate/postrotate-mysql.sh
    endscript
}
`
	}
}

func tcpProbe(port int32, initialDelay, period int32) *corev1.Probe {
	return &corev1.Probe{
		TCPSocket:           &corev1.TCPSocketAction{Port: intstr.FromInt32(port)},
		InitialDelaySeconds: initialDelay,
		PeriodSeconds:       period,
	}
}

func execProbe(command []string, initialDelay, period int32) *corev1.Probe {
	return &corev1.Probe{
		Exec:                &corev1.ExecAction{Command: command},
		InitialDelaySeconds: initialDelay,
		PeriodSeconds:       period,
	}
}

func customUserDefaults(spec *apiv1.PerconaServerMySQLSpec) {
	spec.Users = []apiv1.User{
		{
			Name: "alice",
			PasswordSecretRef: &apiv1.UserSecretKeySelector{
				Name: "alice-secret",
				Key:  "password",
			},
			DBs:    []string{"mydb"},
			Grants: []string{"SELECT", "INSERT"},
		},
		{
			Name:            "bob",
			DBs:             []string{"mydb"},
			Grants:          []string{"SELECT", "INSERT"},
			WithGrantOption: true,
		},
	}
}

func backupDefaults(spec *apiv1.BackupSpec) {
	spec.Image = ImageBackup
	spec.Enabled = true
	spec.PiTR = apiv1.PiTRSpec{
		Enabled: false,
		BinlogServer: &apiv1.BinlogServerSpec{
			Storage: apiv1.BinlogServerStorageSpec{
				S3: &apiv1.BackupStorageS3Spec{
					Bucket:            "S3-BACKUP-BUCKET-NAME-HERE",
					Prefix:            "PREFIX_NAME",
					CredentialsSecret: fmt.Sprintf("%s-s3-credentials", NameCluster),
					Region:            "us-west-2",
					EndpointURL:       "https://s3.amazonaws.com",
					CABundle: &apiv1.CABundleSecretSelector{
						Name: "minio-ca-bundle",
						Key:  "ca.crt",
					},
				},
				Encryption: &apiv1.BinlogServerStorageEncryptionSpec{
					KekID:  "alpha",
					Cipher: "AES-256-CTR",
				},
			},
			KeyringSecret: &apiv1.BinlogServerKeyringSecretSelector{
				Name: "ps-cluster1-binlog-server-keyring",
				Key:  "keyring.json",
			},
			ConnectTimeout:     30,
			ReadTimeout:        30,
			WriteTimeout:       30,
			IdleTime:           30,
			CheckpointSize:     "16M",
			CheckpointInterval: "30s",
			LogLevel:           "info",
		},
	}

	spec.EncryptionKeySecret = &apiv1.EncryptionKeySecretSelector{
		Name: "my-encryption-key-secret",
		Key:  "encryptionKey",
	}
	podSpecDefaults(&spec.PiTR.BinlogServer.PodSpec, ImageBinlogServer, corev1.ResourceRequirements{}, "", 30, nil, nil)
	spec.PiTR.BinlogServer.Size = 1
	spec.SourcePod = SourcePod
	spec.SourceRole = apiv1.BackupSourceRolePrimary
	spec.ServiceAccountName = "some-service-account"
	spec.BackoffLimit = new(int32(6))
	spec.Schedule = []apiv1.BackupSchedule{
		{
			Name:        "sat-night-backup",
			Schedule:    "0 0 * * 6",
			StorageName: "s3-us-west",
			Type:        apiv1.BackupTypeFull,
			SourceRole:  apiv1.BackupSourceRolePrimary,
		},
		{
			Name:        "daily-backup",
			Schedule:    "0 0 * * *",
			StorageName: "s3",
			Type:        apiv1.BackupTypeIncremental,
			SourceRole:  apiv1.BackupSourceRoleReplica,
		},
	}
	spec.Storages = map[string]*apiv1.BackupStorageSpec{
		"azure-blob": {
			Type: apiv1.BackupStorageAzure,
			Azure: &apiv1.BackupStorageAzureSpec{
				ContainerName:     "CONTAINER-NAME",
				Prefix:            "PREFIX-NAME",
				CredentialsSecret: "SECRET-NAME",
				EndpointURL:       "https://accountName.blob.core.windows.net",
				StorageClass:      "Cool",
			},
			EncryptionKeySecret: &apiv1.EncryptionKeySecretSelector{
				Name: "my-azure-encryption-key-secret",
				Key:  "encryptionKey",
			},
		},
		"gcp-cs": {
			Type: apiv1.BackupStorageGCS,
			GCS: &apiv1.BackupStorageGCSSpec{
				Bucket:            "BUCKET-NAME",
				Prefix:            "PREFIX-NAME",
				CredentialsSecret: "SECRET-NAME",
				EndpointURL:       "https://storage.googleapis.com",
			},
			EncryptionKeySecret: &apiv1.EncryptionKeySecretSelector{
				Name: "my-gcs-encryption-key-secret",
				Key:  "encryptionKey",
			},
		},
		"s3-us-west": {
			Type: apiv1.BackupStorageS3,
			S3: &apiv1.BackupStorageS3Spec{
				Bucket:            "S3-BACKUP-BUCKET-NAME-HERE",
				Prefix:            "PREFIX_NAME",
				CredentialsSecret: fmt.Sprintf("%s-s3-credentials", NameCluster),
				Region:            "us-west-2",
				EndpointURL:       "https://s3.amazonaws.com",
				CABundle: &apiv1.CABundleSecretSelector{
					Name: "minio-ca-bundle",
					Key:  "ca.crt",
				},
			},
			Annotations: map[string]string{
				"testName": "scheduled-backup",
			},
			Labels: map[string]string{
				"backupWorker": "True",
			},
			PriorityClassName: PriorityClassName,
			RuntimeClassName:  RuntimeClassName,
			SchedulerName:     SchedulerName,
			VerifyTLS:         VerifyTLS,
			NodeSelector:      NodeSelector,
			EncryptionKeySecret: &apiv1.EncryptionKeySecretSelector{
				Name: "my-s3-encryption-key-secret",
				Key:  "encryptionKey",
			},
		},
	}
}

func toolkitDefaults(spec *apiv1.ToolkitSpec) {
	spec.Image = ImageToolkit
	spec.Resources = resources("150M", "100m", "256M", "400m")
	spec.Env = envList("TOOLKIT_ENV", "VALUE")
	spec.EnvFrom = envFromList("toolkit-env-secret")
}

func podSpecDefaults(spec *apiv1.PodSpec, image string, resources corev1.ResourceRequirements, configuration string, gracePeriod int64, env []corev1.EnvVar, envFrom []corev1.EnvFromSource) {
	spec.Image = image
	spec.Resources = resources
	spec.Configuration = configuration
	spec.TerminationGracePeriodSeconds = new(gracePeriod)
	spec.Env = env
	spec.EnvFrom = envFrom

	spec.Size = 3

	spec.RuntimeClassName = RuntimeClassName
	spec.Labels = Labels
	spec.Annotations = Annotations
	spec.PriorityClassName = PriorityClassName
	spec.SchedulerName = SchedulerName
	spec.NodeSelector = NodeSelector

	spec.ServiceAccountName = "some-service-account"
	spec.PodSecurityContext = nil
}
