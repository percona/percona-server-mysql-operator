package mysql

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/cmd/bootstrap/utils"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/logcollector"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/pmm"
	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

const (
	AppName               = "mysql"
	DataVolumeName        = "datadir"
	DataMountPath         = "/var/lib/mysql"
	CustomConfigKey       = "my.cnf"
	configVolumeName      = "config"
	configMountPath       = "/etc/mysql/config"
	CustomMyCnfPath       = "/etc/mysql/config/my-config.cnf"
	AutoConfigCnfPath     = "/etc/mysql/config/auto-config.cnf"
	SecretMyCnfPath       = "/etc/mysql/config/my-secret.cnf"
	credsVolumeName       = "users"
	mysqlshVolumeName     = "mysqlsh"
	mysqlshMountPath      = "/.mysqlsh"
	tlsVolumeName         = "tls"
	TLSMountPath          = "/etc/mysql/mysql-tls-secret"
	BackupLogDir          = "/var/log/xtrabackup"
	backupTmpVolumeName   = "xtrabackup-tmp"
	backupTmpMountPath    = "/tmp"
	backupLogsVolumeName  = "backup-logs"
	vaultSecretVolumeName = "vault-keyring-secret"
	vaultSecretMountPath  = "/etc/mysql/vault-keyring-secret"
	crVersionEnvVar       = "CR_VERSION"
)

const (
	DefaultPort      = 3306
	DefaultGRPort    = 33061
	DefaultAdminPort = 33062
	DefaultXPort     = 33060
	SidecarHTTPPort  = 6450

	DefaultReadTimeoutSecondsSeconds = 3600

	// DefaultCloneTimeoutSeconds is the default for the bootstrap clone timeout
	// (BOOTSTRAP_CLONE_TIMEOUT) when it is not set via spec.mysql.env. It is
	// generous (6h) because multi-TiB clones can run for hours; it is a safety
	// net that lets a genuinely hung clone abort and retry, not a tuning knob.
	DefaultCloneTimeoutSeconds = 21600

	// DefaultCloneStallTimeoutSeconds is the default for the bootstrap clone
	// progress watchdog (BOOTSTRAP_CLONE_STALL_TIMEOUT): the clone is aborted
	// only if it transfers no bytes for this long. A progressing clone runs
	// unbounded; set the env to 0 (via spec.mysql.env) to disable the watchdog.
	DefaultCloneStallTimeoutSeconds = 900

	DefaultAsyncSourceRetryCount   = 3
	DefaultAsyncSourceConnectRetry = 60

	DatetimeFormat = "2006-01-02 15:04:05"
)

type User struct {
	Username apiv1.SystemUser
	Password string
	Hosts    []string
}

type Exposer apiv1.PerconaServerMySQL

func (e *Exposer) Exposed() bool {
	return e.Spec.MySQL.Expose.Enabled
}

func (e *Exposer) Name(index string) string {
	cr := apiv1.PerconaServerMySQL(*e)
	return Name(&cr) + "-" + index
}

func (e *Exposer) Size() int32 {
	return e.Spec.MySQL.Size
}

func (e *Exposer) MatchLabels() map[string]string {
	cr := apiv1.PerconaServerMySQL(*e)
	return MatchLabels(&cr)
}

func (e *Exposer) Service(name string) *corev1.Service {
	cr := apiv1.PerconaServerMySQL(*e)
	return PodService(&cr, cr.Spec.MySQL.Expose.Type, name)
}

func (e *Exposer) SaveOldMeta() bool {
	cr := apiv1.PerconaServerMySQL(*e)
	return cr.MySQLSpec().Expose.SaveOldMeta()
}

func Name(cr *apiv1.PerconaServerMySQL) string {
	return cr.Name + "-" + AppName
}

func NamespacedName(cr *apiv1.PerconaServerMySQL) types.NamespacedName {
	return types.NamespacedName{Name: Name(cr), Namespace: cr.Namespace}
}

func ServiceName(cr *apiv1.PerconaServerMySQL) string {
	return Name(cr)
}

func UnreadyServiceName(cr *apiv1.PerconaServerMySQL) string {
	return Name(cr) + "-unready"
}

func ProxyServiceName(cr *apiv1.PerconaServerMySQL) string {
	return Name(cr) + "-proxy"
}

func PrimaryServiceName(cr *apiv1.PerconaServerMySQL) string {
	return Name(cr) + "-primary"
}

func InternalPrimaryServiceName(cr *apiv1.PerconaServerMySQL) string {
	return cr.Name + "-primary-internal"
}

func ConfigMapName(cr *apiv1.PerconaServerMySQL) string {
	return Name(cr)
}

func AutoConfigMapName(cr *apiv1.PerconaServerMySQL) string {
	return "auto-" + Name(cr)
}

func PodName(cr *apiv1.PerconaServerMySQL, idx int) string {
	return fmt.Sprintf("%s-%d", Name(cr), idx)
}

func FQDN(cr *apiv1.PerconaServerMySQL, idx int) string {
	return PodName(cr, idx) + "." + ServiceFQDN(cr)
}

func PodFQDN(cr *apiv1.PerconaServerMySQL, pod *corev1.Pod) string {
	return pod.Name + "." + ServiceFQDN(cr)
}

func ServiceFQDN(cr *apiv1.PerconaServerMySQL) string {
	return ServiceName(cr) + "." + cr.Namespace
}

func Labels(cr *apiv1.PerconaServerMySQL) map[string]string {
	return util.SSMapMerge(cr.GlobalLabels(), cr.MySQLSpec().Labels, MatchLabels(cr))
}

func MatchLabels(cr *apiv1.PerconaServerMySQL) map[string]string {
	return cr.Labels(AppName, naming.ComponentDatabase)
}

func StatefulSet(cr *apiv1.PerconaServerMySQL, initImage, configHash, tlsHash, logCollectorHash string, secret *corev1.Secret) *appsv1.StatefulSet {
	selector := MatchLabels(cr)
	spec := cr.MySQLSpec()
	replicas := spec.Size

	annotations := make(map[string]string)
	if configHash != "" {
		annotations[string(naming.AnnotationConfigHash)] = configHash
	}
	if tlsHash != "" {
		annotations[string(naming.AnnotationTLSHash)] = tlsHash
	}
	if logCollectorHash != "" {
		annotations[string(naming.AnnotationLogCollectorConfigHash)] = logCollectorHash
	}

	initContainer := k8s.InitContainer(
		cr,
		AppName,
		initImage,
		spec.InitContainer,
		spec.ImagePullPolicy,
		spec.ContainerSecurityContext,
		spec.Resources,
		nil,
	)
	initContainer.Env = append(initContainer.Env, logcollector.InitEnv(cr)...)

	sts := &appsv1.StatefulSet{
		APIVersion:  "apps/v1",
		Kind:        "StatefulSet",
		Name:        Name(cr),
		Namespace:   cr.Namespace,
		Labels:      Labels(cr),
		Annotations: util.SSMapMerge(cr.GlobalAnnotations(), spec.Annotations),
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: selector,
			},
			ServiceName:    ServiceName(cr),
			UpdateStrategy: updateStrategy(cr),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      Labels(cr),
					Annotations: util.SSMapMerge(cr.GlobalAnnotations(), spec.Annotations, annotations),
				},
				Spec: spec.Core(
					selector,
					append(volumes(cr), spec.SidecarVolumes...),
					[]corev1.Container{initContainer},
					containers(cr, secret),
				),
			},
		},
	}

	if cr.Spec.MySQL.VolumeSpec.PersistentVolumeClaim != nil {
		sts.Spec.VolumeClaimTemplates = append(sts.Spec.VolumeClaimTemplates, volumeClaimTemplates(cr, spec)...)
		return sts
	}

	var dataVolume *corev1.Volume
	switch {
	case spec.VolumeSpec.HostPath != nil:
		dataVolume = &corev1.Volume{
			Name:     DataVolumeName,
			HostPath: spec.VolumeSpec.HostPath,
		}
	case spec.VolumeSpec.EmptyDir != nil:
		dataVolume = &corev1.Volume{
			Name:     DataVolumeName,
			EmptyDir: spec.VolumeSpec.EmptyDir,
		}
	}

	if dataVolume != nil {
		sts.Spec.Template.Spec.Volumes = append(sts.Spec.Template.Spec.Volumes, *dataVolume)
	}
	return sts
}

func volumes(cr *apiv1.PerconaServerMySQL) []corev1.Volume {
	conf := Configurable(*cr)

	volumes := []corev1.Volume{
		{
			Name:     apiv1.BinVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
		{
			Name:     mysqlshVolumeName, // In OpenShift, we should use emptyDir for ./mysqlsh to avoid permission issues.
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
		{
			Name: credsVolumeName,
			Secret: &corev1.SecretVolumeSource{
				SecretName: cr.InternalSecretName(),
			},
		},
		{
			Name: tlsVolumeName,
			Secret: &corev1.SecretVolumeSource{
				SecretName: cr.Spec.SSLSecretName,
			},
		},
		{
			Name: configVolumeName,
			Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{
					{
						ConfigMap: &corev1.ConfigMapProjection{
							Name: conf.GetConfigMapName(),
							Items: []corev1.KeyToPath{
								{
									Key:  conf.GetConfigMapKey(),
									Path: "my-config.cnf",
								},
							},
							Optional: new(true),
						},
					},
					{
						ConfigMap: &corev1.ConfigMapProjection{
							Name: AutoConfigMapName(cr),
							Items: []corev1.KeyToPath{
								{
									Key:  conf.GetConfigMapKey(),
									Path: "auto-config.cnf",
								},
							},
							Optional: new(true),
						},
					},
					{
						Secret: &corev1.SecretProjection{
							Name: conf.GetConfigMapName(),
							Items: []corev1.KeyToPath{
								{
									Key:  conf.GetConfigMapKey(),
									Path: "my-secret.cnf",
								},
							},
							Optional: new(true),
						},
					},
				},
			},
		},
		{
			Name:     backupLogsVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
	if cr.CompareVersion("1.3.0") >= 0 {
		volumes = append(volumes, corev1.Volume{
			Name:     backupTmpVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		})
	}

	if cr.CompareVersion("0.11.0") >= 0 {
		volumes = append(volumes, corev1.Volume{
			Name: vaultSecretVolumeName,
			Secret: &corev1.SecretVolumeSource{
				SecretName: cr.Spec.MySQL.VaultSecretName,
				Optional:   new(true),
			},
		})
	}

	if cr.CompareVersion("1.2.0") >= 0 {
		// This is the internal Secret managed by the operator.
		// It is mounted unconditionally, even if empty, so that the mysql pods do not require a restart
		// each time an encryption key is added/updated.
		// The xtrabackup sidecar is long-running, so encrypted backups need the
		// internal key Secret projected into the pod before a backup request arrives.
		// The Secret is optional for clusters without backup encryption. When present,
		// its version file lets the sidecar wait until kubelet has synced the mounted
		// key data before starting xtrabackup.
		volumes = append(volumes, corev1.Volume{
			Name: "backup-encryption-keys",
			Secret: &corev1.SecretVolumeSource{
				SecretName: naming.EncryptionKeyInternalSecretName(cr.Name),
				Optional:   new(true),
			},
		})
	}

	if cr.Spec.Backup != nil {
		names := make([]string, 0, len(cr.Spec.Backup.Storages))
		for name := range cr.Spec.Backup.Storages {
			names = append(names, name)
		}
		sort.Strings(names)

		selectors := make([]apiv1.CABundleSecretSelector, 0, len(names))
		seen := make(map[apiv1.CABundleSecretSelector]struct{})
		for _, name := range names {
			storage := cr.Spec.Backup.Storages[name]
			if storage == nil || storage.Type != apiv1.BackupStorageS3 ||
				storage.S3 == nil || storage.S3.CABundle == nil {
				continue
			}
			selector := *storage.S3.CABundle
			if _, ok := seen[selector]; ok {
				continue
			}
			seen[selector] = struct{}{}
			selectors = append(selectors, selector)
		}
		if len(selectors) > 0 && cr.CompareVersion("1.3.0") >= 0 {
			volumes = append(volumes, k8s.S3CertVolumes(selectors)...)
		}
	}

	if cr.Spec.PMM != nil && cr.Spec.PMM.Enabled && cr.CompareVersion("1.3.0") >= 0 {
		volumes = append(volumes, pmm.TmpVolume())
	}

	volumes = append(volumes, logcollector.Volumes(cr)...)

	if cr.AdvertisesExternalAddress() {
		volumes = append(volumes, advertisedAddressesVolume(cr))
	}

	return volumes
}

func updateStrategy(cr *apiv1.PerconaServerMySQL) appsv1.StatefulSetUpdateStrategy {
	switch cr.Spec.UpdateStrategy {
	case appsv1.OnDeleteStatefulSetStrategyType:
		return appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	case apiv1.SmartUpdateStatefulSetStrategyType:
		return appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	default:
		var zero int32 = 0
		return appsv1.StatefulSetUpdateStrategy{
			Type: appsv1.RollingUpdateStatefulSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{
				Partition: &zero,
			},
		}
	}
}

func volumeClaimTemplates(cr *apiv1.PerconaServerMySQL, spec *apiv1.MySQLSpec) []corev1.PersistentVolumeClaim {
	var pvcs []corev1.PersistentVolumeClaim

	if spec.VolumeSpec.PersistentVolumeClaim == nil {
		return pvcs
	}

	pvcs = append(pvcs, k8s.PVC(cr, DataVolumeName, spec.VolumeSpec))

	for _, p := range spec.SidecarPVCs {
		pvcs = append(pvcs, corev1.PersistentVolumeClaim{
			Name: p.Name,
			Spec: p.Spec,
		})
	}

	return pvcs
}

func servicePorts(cr *apiv1.PerconaServerMySQL) []corev1.ServicePort {
	ports := []corev1.ServicePort{
		{
			Name: AppName,
			Port: DefaultPort,
		},
		{
			Name: "mysql-admin",
			Port: DefaultAdminPort,
		},
		{
			Name: "mysqlx",
			Port: DefaultXPort,
		},
		{
			Name: "http",
			Port: SidecarHTTPPort,
		},
	}

	if cr.AppliedIsGR() {
		ports = append(ports, corev1.ServicePort{Name: AppName + "-gr", Port: DefaultGRPort})
	}

	return ports
}

func exposedServicePorts(cr *apiv1.PerconaServerMySQL) []corev1.ServicePort {
	if cr.CompareVersion("1.3.1") < 0 {
		return servicePorts(cr)
	}

	ports := []corev1.ServicePort{}
	for _, p := range servicePorts(cr) {
		if p.Port == SidecarHTTPPort {
			continue
		}
		ports = append(ports, p)
	}
	return ports
}

func containerPorts(cr *apiv1.PerconaServerMySQL) []corev1.ContainerPort {
	ports := []corev1.ContainerPort{
		{
			Name:          AppName,
			ContainerPort: DefaultPort,
		},
		{
			Name:          "mysql-admin",
			ContainerPort: DefaultAdminPort,
		},
		{
			Name:          "mysqlx",
			ContainerPort: DefaultXPort,
		},
	}

	if cr.AppliedIsGR() {
		ports = append(ports, corev1.ContainerPort{Name: AppName + "-gr", ContainerPort: DefaultGRPort})
	}

	return ports
}

func UnreadyService(cr *apiv1.PerconaServerMySQL) *corev1.Service {
	selector := MatchLabels(cr)

	return &corev1.Service{
		APIVersion:  "v1",
		Kind:        "Service",
		Name:        UnreadyServiceName(cr),
		Namespace:   cr.Namespace,
		Labels:      Labels(cr),
		Annotations: cr.GlobalAnnotations(),
		Spec: corev1.ServiceSpec{
			ClusterIP:                "None",
			Ports:                    servicePorts(cr),
			Selector:                 selector,
			PublishNotReadyAddresses: true,
		},
	}
}

func HeadlessService(cr *apiv1.PerconaServerMySQL) *corev1.Service {
	selector := MatchLabels(cr)
	return &corev1.Service{
		APIVersion:  "v1",
		Kind:        "Service",
		Name:        ServiceName(cr),
		Namespace:   cr.Namespace,
		Labels:      Labels(cr),
		Annotations: cr.GlobalAnnotations(),
		Spec: corev1.ServiceSpec{
			Type:                     corev1.ServiceTypeClusterIP,
			ClusterIP:                "None",
			Ports:                    servicePorts(cr),
			Selector:                 selector,
			PublishNotReadyAddresses: true,
		},
	}
}

func ProxyService(cr *apiv1.PerconaServerMySQL) *corev1.Service {
	selector := MatchLabels(cr)
	return &corev1.Service{
		APIVersion:  "v1",
		Kind:        "Service",
		Name:        ProxyServiceName(cr),
		Namespace:   cr.Namespace,
		Labels:      Labels(cr),
		Annotations: cr.GlobalAnnotations(),
		Spec: corev1.ServiceSpec{
			Type:                     corev1.ServiceTypeClusterIP,
			ClusterIP:                "None",
			Ports:                    servicePorts(cr),
			Selector:                 selector,
			PublishNotReadyAddresses: false,
		},
	}
}

func PodService(cr *apiv1.PerconaServerMySQL, t corev1.ServiceType, podName string) *corev1.Service {
	expose := cr.Spec.MySQL.Expose

	labels := MatchLabels(cr)
	labels[naming.LabelExposed] = "true"
	labels = util.SSMapMerge(cr.GlobalLabels(), expose.Labels, labels)

	selector := MatchLabels(cr)
	selector["statefulset.kubernetes.io/pod-name"] = podName

	var loadBalancerSourceRanges []string
	var allocateLoadBalancerNodePorts *bool
	if t == corev1.ServiceTypeLoadBalancer {
		loadBalancerSourceRanges = expose.LoadBalancerSourceRanges
		allocateLoadBalancerNodePorts = expose.AllocateLoadBalancerNodePorts
	}

	var externalTrafficPolicy corev1.ServiceExternalTrafficPolicyType
	if t == corev1.ServiceTypeLoadBalancer || t == corev1.ServiceTypeNodePort {
		externalTrafficPolicy = expose.ExternalTrafficPolicy
	}

	return &corev1.Service{
		APIVersion:  "v1",
		Kind:        "Service",
		Name:        podName,
		Namespace:   cr.Namespace,
		Labels:      labels,
		Annotations: util.SSMapMerge(cr.GlobalAnnotations(), expose.Annotations),
		Spec: corev1.ServiceSpec{
			Type:                          t,
			Selector:                      selector,
			Ports:                         exposedServicePorts(cr),
			LoadBalancerSourceRanges:      loadBalancerSourceRanges,
			AllocateLoadBalancerNodePorts: allocateLoadBalancerNodePorts,
			InternalTrafficPolicy:         expose.InternalTrafficPolicy,
			ExternalTrafficPolicy:         externalTrafficPolicy,
			// With advertiseExternalAddress the Service address is the
			// member's report_host, and MySQL Shell connects to it while the
			// pod is still bootstrapping, i.e. before it is ready.
			PublishNotReadyAddresses: cr.AdvertisesExternalAddress(),
		},
	}
}

// PrimaryService constructs a service which exposes the pods that has the primary label.
// For now this service should be available only for group replication.
func PrimaryService(cr *apiv1.PerconaServerMySQL) *corev1.Service {
	expose := cr.Spec.MySQL.ExposePrimary

	labels := MatchLabels(cr)
	labels = util.SSMapMerge(cr.GlobalLabels(), expose.Labels, labels)

	selector := MatchLabels(cr)
	selector[naming.LabelMySQLPrimary] = "true"

	var loadBalancerSourceRanges []string
	var allocateLoadBalancerNodePorts *bool
	if expose.Type == corev1.ServiceTypeLoadBalancer {
		loadBalancerSourceRanges = expose.LoadBalancerSourceRanges
		allocateLoadBalancerNodePorts = expose.AllocateLoadBalancerNodePorts
	}

	var externalTrafficPolicy corev1.ServiceExternalTrafficPolicyType
	if expose.Type == corev1.ServiceTypeLoadBalancer || expose.Type == corev1.ServiceTypeNodePort {
		externalTrafficPolicy = expose.ExternalTrafficPolicy
	}

	return &corev1.Service{
		APIVersion:  "v1",
		Kind:        "Service",
		Name:        PrimaryServiceName(cr),
		Namespace:   cr.Namespace,
		Labels:      labels,
		Annotations: util.SSMapMerge(cr.GlobalAnnotations(), expose.Annotations),
		Spec: corev1.ServiceSpec{
			Type:                          expose.Type,
			Selector:                      selector,
			Ports:                         exposedServicePorts(cr),
			LoadBalancerSourceRanges:      loadBalancerSourceRanges,
			AllocateLoadBalancerNodePorts: allocateLoadBalancerNodePorts,
			InternalTrafficPolicy:         expose.InternalTrafficPolicy,
			ExternalTrafficPolicy:         externalTrafficPolicy,
		},
	}
}

// InternalPrimaryService resolves to the pod that has the primary label, ready or not.
// haproxy_check_primary.sh uses it to pick one when two servers look like a primary.
func InternalPrimaryService(cr *apiv1.PerconaServerMySQL) *corev1.Service {
	selector := MatchLabels(cr)
	selector[naming.LabelMySQLPrimary] = "true"

	return &corev1.Service{
		APIVersion:  "v1",
		Kind:        "Service",
		Name:        InternalPrimaryServiceName(cr),
		Namespace:   cr.Namespace,
		Labels:      Labels(cr),
		Annotations: cr.GlobalAnnotations(),
		Spec: corev1.ServiceSpec{
			Type:                     corev1.ServiceTypeClusterIP,
			ClusterIP:                "None",
			Ports:                    servicePorts(cr),
			Selector:                 selector,
			PublishNotReadyAddresses: true,
		},
	}
}

func containers(cr *apiv1.PerconaServerMySQL, secret *corev1.Secret) []corev1.Container {
	containers := []corev1.Container{mysqldContainer(cr)}

	if backup := cr.Spec.Backup; backup != nil && backup.Enabled {
		containers = append(containers, backupContainer(cr))
	}

	if toolkit := cr.Spec.Toolkit; toolkit != nil && cr.AppliedIsAsync() && cr.OrchestratorEnabled() {
		containers = append(containers, heartbeatContainer(cr))
	}

	if cr.PMMEnabled(secret) {
		pmmC := pmm.Container(
			cr,
			secret,
			AppName,
			cr.Spec.PMM.MySQLParams,
		)

		containers = append(containers, pmmC)
	}

	containers = appendUniqueContainers(containers, cr.Spec.MySQL.Sidecars...)

	// Appended last so enabling the log collector does not shift the index of any
	// container that was already in the pod.
	return appendUniqueContainers(containers, logcollector.Containers(cr, dataVolumeMount(), backupLogsVolumeMount())...)
}

func dataVolumeMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: DataVolumeName, MountPath: DataMountPath}
}

func backupLogsVolumeMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: backupLogsVolumeName, MountPath: BackupLogDir}
}

func mysqldVolumeMounts(cr *apiv1.PerconaServerMySQL) []corev1.VolumeMount {
	mounts := []corev1.VolumeMount{
		{
			Name:      apiv1.BinVolumeName,
			MountPath: apiv1.BinVolumePath,
		},
		{
			Name:      DataVolumeName,
			MountPath: DataMountPath,
		},
		{
			Name:      mysqlshVolumeName,
			MountPath: mysqlshMountPath,
		},
		{
			Name:      credsVolumeName,
			MountPath: naming.CredsMountPath,
		},
		{
			Name:      tlsVolumeName,
			MountPath: TLSMountPath,
		},
		{
			Name:      configVolumeName,
			MountPath: configMountPath,
		},
	}

	if cr.CompareVersion("0.11.0") >= 0 {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      vaultSecretVolumeName,
			MountPath: vaultSecretMountPath,
		})
	}

	if cr.AdvertisesExternalAddress() {
		mounts = append(mounts, advertisedAddressesVolumeMount())
	}

	return mounts
}

func mysqldContainer(cr *apiv1.PerconaServerMySQL) corev1.Container {
	spec := cr.MySQLSpec()

	env := []corev1.EnvVar{
		{
			Name:  "MONITOR_HOST",
			Value: "%",
		},
		{
			Name:  "SERVICE_NAME",
			Value: ServiceName(cr),
		},
		{
			Name:  "SERVICE_NAME_UNREADY",
			Value: UnreadyServiceName(cr),
		},
		{
			Name:  "CLUSTER_HASH",
			Value: cr.ClusterHash(),
		},
		{
			Name:  "INNODB_CLUSTER_NAME",
			Value: cr.InnoDBClusterName(),
		},
		{
			Name:  "CR_UID",
			Value: string(cr.UID),
		},
		{
			Name:  naming.EnvMySQLClusterType,
			Value: string(cr.AppliedClusterType()),
		},
		{
			Name:  naming.EnvMySQLNotifySocket,
			Value: filepath.Join(DataMountPath, "notify.sock"),
		},
		{
			Name:  naming.EnvMySQLStateFile,
			Value: filepath.Join(DataMountPath, "mysql.state"),
		},
	}

	userEnv := spec.Env
	if cr.CompareVersion("1.3.0") >= 0 {
		stallDefault := []corev1.EnvVar{{
			Name:  naming.EnvBootstrapCloneStallTimeout,
			Value: strconv.Itoa(DefaultCloneStallTimeoutSeconds),
		}}
		userEnv = util.MergeEnvLists(stallDefault, spec.Env)
	}

	env = append(env, userEnv...)

	if cr.CompareVersion("1.2.0") >= 0 {
		env = append(env, corev1.EnvVar{
			Name:  "BOOTSTRAP_MODE",
			Value: string(cr.BootstrapMode()),
		})
	}

	if cr.CompareVersion("0.12.0") >= 0 {
		env = append(env, corev1.EnvVar{
			Name:  "KEYRING_VAULT_PATH",
			Value: fmt.Sprintf("%s/keyring_vault.cnf", vaultSecretMountPath),
		})
	}

	if cr.CompareVersion("1.1.0") >= 0 {
		backupsEnabled := false
		if cr.Spec.Backup != nil {
			backupsEnabled = cr.Spec.Backup.Enabled
		}
		env = append(env, corev1.EnvVar{
			Name:  naming.EnvBackupsEnabled,
			Value: strconv.FormatBool(backupsEnabled),
		})
	}

	if cr.CompareVersion("1.3.0") >= 0 {
		env = append(env, corev1.EnvVar{
			Name:  crVersionEnvVar,
			Value: cr.Spec.CRVersion,
		})
	}

	env = append(env, logcollector.MySQLEnv(cr, DataMountPath)...)

	if cr.AdvertisesExternalAddress() {
		env = append(env, advertisedAddressesEnv())
	}

	container := corev1.Container{
		Name:                     AppName,
		Image:                    spec.Image,
		ImagePullPolicy:          spec.ImagePullPolicy,
		Resources:                spec.Resources,
		Ports:                    containerPorts(cr),
		Env:                      env,
		EnvFrom:                  spec.EnvFrom,
		Command:                  []string{"/opt/percona/ps-entrypoint.sh"},
		VolumeMounts:             mysqldVolumeMounts(cr),
		Args:                     []string{"mysqld"},
		TerminationMessagePath:   "/dev/termination-log",
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		SecurityContext:          spec.ContainerSecurityContext,
		LivenessProbe: k8s.ExecProbe(spec.LivenessProbe,
			[]string{"/opt/percona/healthcheck", "liveness"}),
		ReadinessProbe: k8s.ExecProbe(spec.ReadinessProbe,
			[]string{"/opt/percona/healthcheck", "readiness"}),
		StartupProbe: k8s.ExecProbe(spec.StartupProbe,
			[]string{"/opt/percona/bootstrap"}),
		Lifecycle: &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/opt/percona/ps-pre-stop.sh"},
				},
			},
		},
	}

	return container
}

func backupVolumeMounts(cr *apiv1.PerconaServerMySQL) []corev1.VolumeMount {
	mounts := []corev1.VolumeMount{
		{
			Name:      apiv1.BinVolumeName,
			MountPath: apiv1.BinVolumePath,
		},
		{
			Name:      DataVolumeName,
			MountPath: DataMountPath,
		},
		{
			Name:      credsVolumeName,
			MountPath: naming.CredsMountPath,
		},
		{
			Name:      backupLogsVolumeName,
			MountPath: BackupLogDir,
		},
	}
	if cr.CompareVersion("1.3.0") >= 0 {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      backupTmpVolumeName,
			MountPath: backupTmpMountPath,
		})
	}

	if cr.CompareVersion("0.11.0") >= 0 {
		mounts = append(
			mounts,
			corev1.VolumeMount{
				Name:      vaultSecretVolumeName,
				MountPath: vaultSecretMountPath,
			},
		)
	}

	if cr.CompareVersion("1.1.0") >= 0 {
		mounts = append(
			mounts,
			corev1.VolumeMount{
				Name:      configVolumeName,
				MountPath: configMountPath,
			},
		)
	}

	if cr.CompareVersion("1.2.0") >= 0 {
		// See the matching optional volume for how encryption keys propagate.
		mounts = append(
			mounts,
			corev1.VolumeMount{
				Name:      "backup-encryption-keys",
				MountPath: "/etc/mysql/encryption-keys",
			},
		)
	}

	return mounts
}

func backupContainer(cr *apiv1.PerconaServerMySQL) corev1.Container {
	container := corev1.Container{
		Name:            "xtrabackup",
		Image:           cr.Spec.Backup.Image,
		ImagePullPolicy: cr.Spec.Backup.ImagePullPolicy,
		Env:             []corev1.EnvVar{},
		Ports: []corev1.ContainerPort{
			{
				Name:          "http",
				ContainerPort: SidecarHTTPPort,
			},
		},
		VolumeMounts:             backupVolumeMounts(cr),
		Command:                  []string{"/opt/percona/sidecar"},
		TerminationMessagePath:   "/dev/termination-log",
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		SecurityContext:          cr.Spec.Backup.ContainerSecurityContext,
		Resources:                cr.Spec.Backup.Resources,
	}

	if cr.CompareVersion("0.12.0") >= 0 {
		container.Env = append(container.Env, corev1.EnvVar{
			Name:  "CLUSTER_TYPE",
			Value: string(cr.AppliedClusterType()),
		})
	}

	if cr.CompareVersion("1.3.0") >= 0 {
		for _, storage := range cr.Spec.Backup.Storages {
			if storage == nil || storage.Type != apiv1.BackupStorageS3 ||
				storage.S3 == nil || storage.S3.CABundle == nil {
				continue
			}

			container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
				Name:      naming.S3CertsInputVolumeName,
				MountPath: naming.S3CertsInputMountPath,
				ReadOnly:  true,
			})
			break
		}
	}

	return container
}

func heartbeatContainer(cr *apiv1.PerconaServerMySQL) corev1.Container {
	env := []corev1.EnvVar{
		{
			Name: "HEARTBEAT_PASSWORD",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: k8s.SecretKeySelector(cr.InternalSecretName(), string(apiv1.UserHeartbeat)),
			},
		},
	}

	// The current sidecar script ignores CLONE_TIMEOUT_SECONDS (it waits without a
	// timeout for every version). We still emit the env for pre-1.3.0 clusters -
	// with the same value main produced - purely to keep their pod template
	// unchanged, so upgrading only the operator image does not roll them. This
	// does not preserve the old wait-timeout behavior (the script no longer reads
	// it); from 1.3.0 the env is dropped entirely.
	if cr.CompareVersion("1.3.0") < 0 && cr.CompareVersion("1.0.0") >= 0 {
		t, err := utils.GetCloneTimeout()
		if err != nil || t == 0 {
			t = 3600
		}
		env = append(env, corev1.EnvVar{
			Name:  "CLONE_TIMEOUT_SECONDS",
			Value: strconv.Itoa(int(t)),
		})
	}

	return corev1.Container{
		Name:            "pt-heartbeat",
		Image:           cr.Spec.Toolkit.Image,
		ImagePullPolicy: cr.Spec.Toolkit.ImagePullPolicy,
		SecurityContext: cr.Spec.Toolkit.ContainerSecurityContext,
		Resources:       cr.Spec.Toolkit.Resources,
		Env:             env,
		Ports:           []corev1.ContainerPort{},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      apiv1.BinVolumeName,
				MountPath: apiv1.BinVolumePath,
			},
			{
				Name:      DataVolumeName,
				MountPath: DataMountPath,
			},
			{
				Name:      credsVolumeName,
				MountPath: naming.CredsMountPath,
			},
		},
		Command:                  []string{"/opt/percona/heartbeat-entrypoint.sh"},
		TerminationMessagePath:   "/dev/termination-log",
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
	}
}

func appendUniqueContainers(containers []corev1.Container, more ...corev1.Container) []corev1.Container {
	if len(more) == 0 {
		return containers
	}

	exists := make(map[string]bool)
	for i := range containers {
		exists[containers[i].Name] = true
	}

	for i := range more {
		name := more[i].Name
		if exists[name] {
			continue
		}

		containers = append(containers, more[i])
		exists[name] = true
	}

	return containers
}
