/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1

import (
	"context"
	"fmt"
	"hash/fnv"
	"maps"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	v "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
	"github.com/robfig/cron/v3"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

const (
	defaultGracePeriodSec int64 = 600

	defaultFailoverTimeout = time.Hour
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// PerconaServerMySQLSpec defines the desired state of PerconaServerMySQL
// +kubebuilder:validation:XValidation:rule="!(self.mysql.clusterType == 'async') || self.unsafeFlags.orchestrator || (has(self.orchestrator) && self.orchestrator.enabled)",message="Invalid configuration: When 'mysql.clusterType' is set to 'async', 'orchestrator.enabled' must be true unless 'unsafeFlags.orchestrator' is enabled"
// +kubebuilder:validation:XValidation:rule="!(self.mysql.clusterType == 'async') || self.unsafeFlags.asyncFailoverWithPossibleDataLoss || (has(self.backup) && self.backup.enabled)",message="Invalid configuration: When 'mysql.clusterType' is set to 'async', 'backup.enabled' must be true unless 'unsafeFlags.asyncFailoverWithPossibleDataLoss' is enabled. Without backups a failover cannot recover the transactions stranded on the old primary"
// +kubebuilder:validation:XValidation:rule="!(self.mysql.clusterType == 'async') || self.unsafeFlags.proxy || (has(self.proxy) && has(self.proxy.haproxy) && self.proxy.haproxy.enabled)",message="Invalid configuration: When 'mysql.clusterType' is set to 'async', 'proxy.haproxy.enabled' must be true unless 'unsafeFlags.proxy' is enabled"
// +kubebuilder:validation:XValidation:rule="!(self.mysql.clusterType == 'async') || !has(self.proxy) || !has(self.proxy.router) || !has(self.proxy.router.enabled) || !self.proxy.router.enabled",message="Invalid configuration: When 'mysql.clusterType' is set to 'async', 'proxy.router.enabled' must be disabled"
// +kubebuilder:validation:XValidation:rule="!(self.mysql.clusterType == 'async' && has(self.mysql.size) && self.mysql.size < 2) || self.unsafeFlags.mysqlSize",message="Invalid configuration: For 'async' replication, MySQL size must be 2 or greater unless 'unsafeFlags.mysqlSize' is enabled"
// +kubebuilder:validation:XValidation:rule="!(self.mysql.clusterType == 'group-replication' && has(self.mysql.size) && self.mysql.size >= 9) || self.unsafeFlags.mysqlSize",message="Invalid configuration: For 'group replication', scaling MySQL replicas above 9 requires 'unsafeFlags.mysqlSize: true'"
// +kubebuilder:validation:XValidation:rule="!(self.mysql.clusterType == 'group-replication' && has(self.mysql.size) && self.mysql.size % 2 == 0) || self.unsafeFlags.mysqlSize",message="Invalid configuration: For 'group replication', using an even number of MySQL replicas requires 'unsafeFlags.mysqlSize: true'"
// +kubebuilder:validation:XValidation:rule="!(self.mysql.clusterType == 'group-replication') || self.unsafeFlags.proxy || (has(self.proxy) && ((has(self.proxy.router) && self.proxy.router.enabled) || (has(self.proxy.haproxy) && self.proxy.haproxy.enabled)))",message="Invalid configuration: For 'group replication', MySQL Router or HAProxy must be enabled unless 'unsafeFlags.proxy' is enabled"
// +kubebuilder:validation:XValidation:rule="self.unsafeFlags.proxySize || !(self.mysql.clusterType == 'group-replication' && has(self.proxy) && has(self.proxy.router) && self.proxy.router.enabled && has(self.proxy.router.size) && self.proxy.router.size < 2)",message="Invalid configuration: For 'group replication', Router size must be 2 or greater unless 'unsafeFlags.proxySize' is enabled"
// +kubebuilder:validation:XValidation:rule="!(self.mysql.clusterType == 'group-replication' && has(self.mysql.size) && self.mysql.size < 3) || self.unsafeFlags.mysqlSize",message="Invalid configuration: For 'group replication', MySQL size must be 3 or greater unless 'unsafeFlags.mysqlSize' is enabled"
// +kubebuilder:validation:XValidation:rule="self.unsafeFlags.orchestratorSize || !(self.mysql.clusterType == 'async' && has(self.orchestrator) && has(self.orchestrator.size) && (self.orchestrator.size < 3 || self.orchestrator.size % 2 == 0) && self.orchestrator.size > 0)",message="Invalid configuration: For 'async' replication, Orchestrator size must be 3 or greater and odd unless 'unsafeFlags.orchestratorSize' is enabled"
// +kubebuilder:validation:XValidation:rule="!(self.mysql.clusterType == 'async' && self.updateStrategy == 'SmartUpdate') || (has(self.orchestrator) && self.orchestrator.enabled)",message="Invalid configuration: For 'async' replication, SmartUpdate requires Orchestrator to be enabled"
// +kubebuilder:validation:XValidation:rule="!has(self.proxy) || !(has(self.proxy.router) && has(self.proxy.router.enabled) && self.proxy.router.enabled && has(self.proxy.haproxy) && has(self.proxy.haproxy.enabled) && self.proxy.haproxy.enabled)",message="Invalid configuration: MySQL Router and HAProxy can't be enabled at the same time"
// +kubebuilder:validation:XValidation:rule="(oldSelf.mysql.clusterType == self.mysql.clusterType) || self.mysql.clusterType == 'async' || !self.?orchestrator.?enabled.orValue(false)",message="spec.orchestrator.enabled should be false when switching from async cluster type"
type PerconaServerMySQLSpec struct {
	Metadata  *Metadata `json:"metadata,omitempty"`
	CRVersion string    `json:"crVersion,omitempty"`
	Pause     bool      `json:"pause,omitempty"`
	// Deprecated: use `.spec.storageScaling.enableVolumeScaling` instead.
	VolumeExpansionEnabled  bool                                 `json:"enableVolumeExpansion,omitempty"`
	StorageScaling          *StorageScalingSpec                  `json:"storageScaling,omitempty"`
	SecretsName             string                               `json:"secretsName,omitempty"`
	SSLSecretName           string                               `json:"sslSecretName,omitempty"`
	Unsafe                  UnsafeFlags                          `json:"unsafeFlags,omitempty"`
	IgnoreAnnotations       []string                             `json:"ignoreAnnotations,omitempty"`
	IgnoreLabels            []string                             `json:"ignoreLabels,omitempty"`
	MySQL                   MySQLSpec                            `json:"mysql,omitempty"`
	Orchestrator            OrchestratorSpec                     `json:"orchestrator,omitempty"`
	PMM                     *PMMSpec                             `json:"pmm,omitempty"`
	LogCollector            *LogCollectorSpec                    `json:"logcollector,omitempty"`
	Backup                  *BackupSpec                          `json:"backup,omitempty"`
	Proxy                   ProxySpec                            `json:"proxy,omitempty"`
	TLS                     *TLSSpec                             `json:"tls,omitempty"`
	Toolkit                 *ToolkitSpec                         `json:"toolkit,omitempty"`
	UpgradeOptions          UpgradeOptions                       `json:"upgradeOptions,omitempty"`
	UpdateStrategy          appsv1.StatefulSetUpdateStrategyType `json:"updateStrategy,omitempty"`
	ClusterServiceDNSSuffix string                               `json:"clusterServiceDNSSuffix,omitempty"`

	// Deprecated: not supported since v0.12.0. Use initContainer instead
	InitImage     string            `json:"initImage,omitempty"`
	InitContainer InitContainerSpec `json:"initContainer,omitempty"`

	// +listType=map
	// +listMapKey=name
	Users []User `json:"users,omitempty"`
}

// StorageAutoscaling returns the storage autoscaling configuration, if any.
func (spec *PerconaServerMySQLSpec) StorageAutoscaling() *AutoscalingSpec {
	if spec.StorageScaling == nil {
		return nil
	}
	return spec.StorageScaling.Autoscaling
}

// IsVolumeExpansionEnabled returns whether volume expansion is enabled.
func (spec *PerconaServerMySQLSpec) IsVolumeExpansionEnabled() bool {
	if spec.StorageScaling != nil {
		return spec.StorageScaling.EnableVolumeScaling
	}
	return spec.VolumeExpansionEnabled
}

// validateStorageAutoscaling validates the storage autoscaling configuration
func (cr *PerconaServerMySQL) validateStorageAutoscaling() error {
	spec := cr.Spec.StorageAutoscaling()
	if spec == nil || !spec.Enabled {
		return nil
	}

	if maxSize := spec.MaxSize; maxSize != nil && !maxSize.IsZero() {
		minSize := resource.MustParse("1Gi")
		if maxSize.Cmp(minSize) < 0 {
			return errors.Errorf("maxSize must be at least 1Gi")
		}
	}

	return nil
}

// setStorageAutoscalingDefaults sets default values for storage autoscaling configuration
func (cr *PerconaServerMySQL) setStorageAutoscalingDefaults() {
	spec := cr.Spec.StorageAutoscaling()
	if spec == nil {
		return
	}

	if spec.TriggerThresholdPercent == 0 {
		spec.TriggerThresholdPercent = 80
	}

	if spec.GrowthStep.IsZero() {
		spec.GrowthStep = resource.MustParse("2Gi")
	}
}

// StorageScalingSpec defines the configuration for storage scaling behavior
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.autoscaling.enabled) || !self.autoscaling.enabled || self.enableVolumeScaling",message="autoscaling cannot be enabled when enableVolumeScaling is disabled"
type StorageScalingSpec struct {
	// EnableVolumeScaling allows volume expansion/resizing operations
	// When disabled, PVC sizes will not be modified even if storage changes in the spec
	EnableVolumeScaling bool `json:"enableVolumeScaling,omitempty"`

	// Autoscaling configures automatic storage expansion based on disk usage
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

	VolumeExternalAutoscaling bool `json:"enableExternalAutoscaling,omitempty"`
}

// AutoscalingSpec defines the configuration for automatic storage expansion
type AutoscalingSpec struct {
	// Enabled enables storage autoscaling
	Enabled bool `json:"enabled,omitempty"`

	// TriggerThresholdPercent is the percentage of disk usage that triggers automatic storage expansion
	// +kubebuilder:validation:Minimum=50
	// +kubebuilder:validation:Maximum=95
	// +kubebuilder:default=80
	TriggerThresholdPercent int `json:"triggerThresholdPercent,omitempty"`

	// GrowthStep is the amount to add to storage when the threshold is exceeded (e.g., "2Gi")
	// +kubebuilder:validation:XValidation:rule="isQuantity(self)",message="growthStep must be a valid Kubernetes quantity (e.g., '2Gi')"
	// +kubebuilder:validation:XValidation:rule="sign(quantity(self)) == 1",message="growthStep must be a positive quantity"
	// +kubebuilder:default="2Gi"
	GrowthStep resource.Quantity `json:"growthStep,omitempty"`

	// MaxSize is the maximum size for PVCs (e.g., "100Gi")
	// If set, autoscaling will not increase storage beyond this limit
	// +kubebuilder:validation:XValidation:rule="isQuantity(self)",message="maxSize must be a valid Kubernetes quantity (e.g., '2Gi')"
	// +kubebuilder:validation:XValidation:rule="sign(quantity(self)) == 1",message="maxSize must be a positive quantity"
	// +kubebuilder:validation:XValidation:rule="quantity(self).compareTo(quantity('1Gi')) >= 0",message="maxSize should be at least 1Gi"
	MaxSize *resource.Quantity `json:"maxSize,omitempty"`
}

// StorageAutoscalingStatus tracks the autoscaling state for a specific PVC
type StorageAutoscalingStatus struct {
	CurrentSize    string      `json:"currentSize,omitempty"`
	LastResizeTime metav1.Time `json:"lastResizeTime,omitempty"`
	ResizeCount    int32       `json:"resizeCount,omitempty"`
	LastError      string      `json:"lastError,omitempty"`
}

type InitContainerSpec struct {
	Image                    string                       `json:"image,omitempty"`
	Resources                *corev1.ResourceRequirements `json:"resources,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext      `json:"containerSecurityContext,omitempty"`
}

type UnsafeFlags struct {
	// MySQLSize allows to set MySQL size to a value less than the minimum safe size or higher than the maximum safe size.
	MySQLSize bool `json:"mysqlSize,omitempty"`

	// BackupNonReadyCluster allows backups to run even when the cluster is not in ready state.
	BackupNonReadyCluster bool `json:"backupNonReadyCluster,omitempty"`

	// Proxy allows to disable proxy.
	Proxy bool `json:"proxy,omitempty"`
	// ProxySize allows to set proxy (HAProxy / Router) size to a value less than the minimum safe size.
	ProxySize bool `json:"proxySize,omitempty"`

	// AsyncFailoverWithPossibleDataLoss allows to disable backups for async clusters.
	// Failover then cannot recover the transactions stranded on the old primary.
	AsyncFailoverWithPossibleDataLoss bool `json:"asyncFailoverWithPossibleDataLoss,omitempty"`

	// Orchestrator allows to disable Orchestrator.
	Orchestrator bool `json:"orchestrator,omitempty"`
	// OrchestratorSize allows to set Orchestrator size to a value less than the minimum safe size.
	OrchestratorSize bool `json:"orchestratorSize,omitempty"`
}

type TLSSpec struct {
	SANs       []string                `json:"SANs,omitempty"`
	IssuerConf *cmmeta.IssuerReference `json:"issuerConf,omitempty"`
}

type ClusterType string

const (
	ClusterTypeGR    ClusterType = "group-replication"
	ClusterTypeAsync ClusterType = "async"
)

// Checks if the provided ClusterType is valid.
func (t ClusterType) isValid() bool {
	switch t {
	case ClusterTypeGR, ClusterTypeAsync:
		return true
	}

	return false
}

// +kubebuilder:validation:XValidation:rule="has(self.image) && size(self.image) > 0",message="mysql.image is required"
// +kubebuilder:validation:XValidation:rule="has(self.size) && self.size > 0",message="mysql.size must be greater than 0"
// +kubebuilder:validation:XValidation:rule="!(self.?autoConfig.?enabled.orValue(false)) || (has(self.resources) && ((has(self.resources.limits) && 'cpu' in self.resources.limits) || (has(self.resources.requests) && 'cpu' in self.resources.requests)) && ((has(self.resources.limits) && 'memory' in self.resources.limits) || (has(self.resources.requests) && 'memory' in self.resources.requests)))",message="mysql.resources must set cpu and memory (via limits or requests) when mysql.autoConfig.enabled is true"
// +kubebuilder:validation:XValidation:rule="!(self.?autoConfig.?enabled.orValue(false)) || sign(quantity(string(has(self.resources.limits) && 'cpu' in self.resources.limits ? self.resources.limits['cpu'] : self.resources.requests['cpu']))) == 1",message="mysql.resources cpu must be greater than 0 when mysql.autoConfig.enabled is true"
// +kubebuilder:validation:XValidation:rule="!(self.?autoConfig.?enabled.orValue(false)) || quantity(string(has(self.resources.limits) && 'memory' in self.resources.limits ? self.resources.limits['memory'] : self.resources.requests['memory'])).compareTo(quantity('12Mi')) >= 0",message="mysql.resources memory must be at least 12Mi when mysql.autoConfig.enabled is true"
// +kubebuilder:validation:XValidation:rule="!(self.?autoConfig.?enabled.orValue(false)) || (has(self.autoConfig.version) && size(self.autoConfig.version) > 0)",message="mysql.autoConfig.version is required when mysql.autoConfig.enabled is true"
// +kubebuilder:validation:XValidation:rule="!(self.?expose.?advertiseExternalAddress.orValue(false)) || (self.?clusterType.orValue('group-replication') == 'group-replication' && self.?expose.?enabled.orValue(false) && self.?expose.?type.orValue(\"\") == 'LoadBalancer')",message="mysql.expose.advertiseExternalAddress requires clusterType group-replication, expose.enabled: true and expose.type: LoadBalancer"
type MySQLSpec struct {
	// +kubebuilder:validation:Enum=group-replication;async
	// +kubebuilder:default=group-replication
	ClusterType   ClusterType            `json:"clusterType,omitempty"`
	Bootstrap     BootstrapConfig        `json:"bootstrap,omitempty"`
	AutoConfig    AutoConfigSpec         `json:"autoConfig,omitempty"`
	ExposePrimary ServiceExposeTogglable `json:"exposePrimary,omitempty"`
	Expose        MySQLExpose            `json:"expose,omitempty"`

	// AutoRecovery lets the cluster recover from failures on its own: a full
	// cluster crash with group replication, orchestrator's failover of a dead
	// primary with async replication (crVersion 1.4.0 and later).
	AutoRecovery bool `json:"autoRecovery,omitempty"`

	Sidecars       []corev1.Container `json:"sidecars,omitempty"`
	SidecarVolumes []corev1.Volume    `json:"sidecarVolumes,omitempty"`
	SidecarPVCs    []SidecarPVC       `json:"sidecarPVCs,omitempty"`

	VaultSecretName string `json:"vaultSecretName,omitempty"`

	VolumeSpec *VolumeSpec `json:"volumeSpec,omitempty"`

	PodSpec `json:",inline"`
}

type AutoConfigLoadType string

const (
	AutoConfigLoadTypeMostlyReads      AutoConfigLoadType = "mostlyReads"
	AutoConfigLoadTypeSomeWrites       AutoConfigLoadType = "someWrites"
	AutoConfigLoadTypeEqualReadsWrites AutoConfigLoadType = "equalReadsWrites"
	AutoConfigLoadTypeHeavyWrites      AutoConfigLoadType = "heavyWrites"
)

type AutoConfigSpec struct {
	Enabled *bool `json:"enabled,omitempty"`
	// +kubebuilder:validation:Enum=mostlyReads;someWrites;equalReadsWrites;heavyWrites
	LoadType AutoConfigLoadType `json:"loadType,omitempty"`
	// Version is the MySQL version the configuration is calculated for. It does
	// not change which server is deployed.
	// +kubebuilder:validation:Pattern=`^\d+\.\d+\.\d+$`
	Version string `json:"version,omitempty"`
}

// IsEnabled reports whether autoconfig is turned on.
func (s AutoConfigSpec) IsEnabled() bool {
	return s.Enabled != nil && *s.Enabled
}

type BootstrapMode string

const (
	BootstrapModeAuto   BootstrapMode = "auto"
	BootstrapModeManual BootstrapMode = "manual"
)

type BootstrapConfig struct {
	// +kubebuilder:validation:Enum=auto;manual
	// +kubebuilder:default=auto
	Mode *BootstrapMode `json:"mode,omitempty"`
}

// Checks if the MySQL cluster type is asynchronous.
func (m MySQLSpec) IsAsync() bool {
	return m.ClusterType == ClusterTypeAsync
}

// Checks if the MySQL cluster type is Group Replication (GR).
func (m MySQLSpec) IsGR() bool {
	return m.ClusterType == ClusterTypeGR
}

type SidecarPVC struct {
	Name string `json:"name"`

	Spec corev1.PersistentVolumeClaimSpec `json:"spec"`
}

// +kubebuilder:validation:XValidation:rule="!(has(self.enabled) && self.enabled) || (has(self.image) && size(self.image) > 0)",message="orchestrator.image is required when orchestrator is enabled"
// +kubebuilder:validation:XValidation:rule="!(has(self.enabled) && self.enabled) || (has(self.size) && self.size > 0)",message="orchestrator.size must be greater than 0 when orchestrator is enabled"
type OrchestratorSpec struct {
	Enabled bool          `json:"enabled,omitempty"`
	Expose  ServiceExpose `json:"expose,omitempty"`

	// Failover configures how the cluster recovers from a primary that is gone.
	// +kubebuilder:validation:Optional
	Failover *FailoverSpec `json:"failover,omitempty"`

	PodSpec `json:",inline"`
}

// FailoverPolicy decides what happens once a failover has spent its whole
// timeout without recovering the transactions stranded on the dead primary.
type FailoverPolicy string

const (
	// FailoverPolicyAbort leaves the cluster without a writable primary. Nothing
	// is lost, but nothing is promoted either, until someone intervenes.
	FailoverPolicyAbort FailoverPolicy = "Abort"

	// FailoverPolicyForce promotes the best candidate anyway, giving up whatever
	// the dead primary committed and never delivered. It does not apply when the
	// old primary is reachable again and holds transactions the candidate does
	// not have: promoting then would leave two writable primaries.
	FailoverPolicyForce FailoverPolicy = "ForceWithPossibleDataLoss"
)

func (p FailoverPolicy) Valid() bool {
	return p == FailoverPolicyAbort || p == FailoverPolicyForce
}

type FailoverSpec struct {
	// Timeout bounds how long the cluster tries to recover the transactions
	// stranded on the dead primary. It is measured from the moment the failure is
	// first seen and covers every retry, not a single attempt. The clock restarts
	// if the Orchestrator raft leader changes mid-failover, which delays the
	// OnTimeout decision rather than bringing it forward.
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+$`
	// +kubebuilder:default="1h"
	Timeout string `json:"timeout,omitempty"`

	// OnTimeout decides what happens when Timeout expires.
	// +kubebuilder:validation:Enum=Abort;ForceWithPossibleDataLoss
	// +kubebuilder:default=Abort
	OnTimeout FailoverPolicy `json:"onTimeout,omitempty"`
}

func (s *FailoverSpec) SetDefaults() {
	if s.Timeout == "" {
		s.Timeout = defaultFailoverTimeout.String()
	}
	if s.OnTimeout == "" {
		s.OnTimeout = FailoverPolicyAbort
	}
}

func (s *FailoverSpec) validate() error {
	d, err := time.ParseDuration(s.Timeout)
	if err != nil {
		return errors.Wrap(err, "failed to parse orchestrator.failover.timeout")
	}
	// it ends up as whole seconds in orchestrator's configuration
	if d < time.Second {
		return errors.New("orchestrator.failover.timeout should be at least 1s")
	}

	if !s.OnTimeout.Valid() {
		return errors.Errorf("orchestrator.failover.onTimeout should be one of %s, %s", FailoverPolicyAbort, FailoverPolicyForce)
	}

	return nil
}

// TimeoutDuration returns Timeout, falling back to the default when it is unset
// or unparsable. CheckNSetDefaults rejects both, so the fallback only covers
// objects that never went through it.
func (s *FailoverSpec) TimeoutDuration() time.Duration {
	return parseDurationOr(s.Timeout, defaultFailoverTimeout)
}

func parseDurationOr(value string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(value)
	if err != nil || d < time.Second {
		return fallback
	}

	return d
}

// FailoverSpec returns the failover configuration with every default filled in
func (cr *PerconaServerMySQL) FailoverSpec() *FailoverSpec {
	spec := new(FailoverSpec)
	if cr.Spec.Orchestrator.Failover != nil {
		spec = cr.Spec.Orchestrator.Failover.DeepCopy()
	}
	spec.SetDefaults()

	return spec
}

type ContainerSpec struct {
	Image            string                        `json:"image,omitempty"`
	ImagePullPolicy  corev1.PullPolicy             `json:"imagePullPolicy,omitempty"`
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	Resources        corev1.ResourceRequirements   `json:"resources,omitempty"`

	StartupProbe   corev1.Probe `json:"startupProbe,omitempty"`
	ReadinessProbe corev1.Probe `json:"readinessProbe,omitempty"`
	LivenessProbe  corev1.Probe `json:"livenessProbe,omitempty"`

	ContainerSecurityContext *corev1.SecurityContext `json:"containerSecurityContext,omitempty"`

	Env     []corev1.EnvVar        `json:"env,omitempty"`
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`
}

type PodSpec struct {
	Size        int32             `json:"size,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`

	// Deprecated: not supported since v0.12.0. Use initContainer instead
	InitImage     string             `json:"initImage,omitempty"`
	InitContainer *InitContainerSpec `json:"initContainer,omitempty"`

	Affinity                      *PodAffinity                      `json:"affinity,omitempty"`
	TopologySpreadConstraints     []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
	NodeSelector                  map[string]string                 `json:"nodeSelector,omitempty"`
	Tolerations                   []corev1.Toleration               `json:"tolerations,omitempty"`
	PriorityClassName             string                            `json:"priorityClassName,omitempty"`
	TerminationGracePeriodSeconds *int64                            `json:"gracePeriod,omitempty"`
	SchedulerName                 string                            `json:"schedulerName,omitempty"`
	RuntimeClassName              *string                           `json:"runtimeClassName,omitempty"`

	PodSecurityContext  *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`
	ServiceAccountName  string                     `json:"serviceAccountName,omitempty"`
	PodDisruptionBudget *PodDisruptionBudgetSpec   `json:"podDisruptionBudget,omitempty"`

	Configuration string `json:"configuration,omitempty"`

	ContainerSpec `json:",inline"`
}

func (s *PodSpec) Core(selector map[string]string, volumes []corev1.Volume, initContainers []corev1.Container, containers []corev1.Container) corev1.PodSpec {
	return corev1.PodSpec{
		Volumes:                       volumes,
		InitContainers:                initContainers,
		Containers:                    containers,
		RestartPolicy:                 corev1.RestartPolicyAlways,
		TerminationGracePeriodSeconds: s.GetTerminationGracePeriodSeconds(),
		DNSPolicy:                     corev1.DNSClusterFirst,
		NodeSelector:                  s.NodeSelector,
		ServiceAccountName:            s.ServiceAccountName,
		SecurityContext:               s.PodSecurityContext,
		ImagePullSecrets:              s.ImagePullSecrets,
		Affinity:                      s.GetAffinity(selector),
		SchedulerName:                 s.SchedulerName,
		Tolerations:                   s.Tolerations,
		PriorityClassName:             s.PriorityClassName,
		RuntimeClassName:              s.RuntimeClassName,
		TopologySpreadConstraints:     s.GetTopologySpreadConstraints(selector),
	}
}

type Metadata struct {
	// Map of string keys and values that can be used to organize and categorize
	// (scope and select) objects. May match selectors of replication controllers
	// and services.
	// More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/labels
	// +optional
	Labels map[string]string `json:"labels,omitempty" protobuf:"bytes,11,rep,name=labels"`

	// Annotations is an unstructured key value map stored with a resource that may be
	// set by external tools to store and retrieve arbitrary metadata. They are not
	// queryable and should be preserved when modifying objects.
	// More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/annotations
	// +optional
	Annotations map[string]string `json:"annotations,omitempty" protobuf:"bytes,12,rep,name=annotations"`
}

// GetTerminationGracePeriodSeconds returns the configured termination grace period for the Pod.
// If not explicitly set, it returns the default grace period.
func (s PodSpec) GetTerminationGracePeriodSeconds() *int64 {
	gp := defaultGracePeriodSec
	if s.TerminationGracePeriodSeconds != nil {
		return s.TerminationGracePeriodSeconds
	}
	return &gp
}

func (s *PodSpec) GetInitSpec(cr *PerconaServerMySQL) InitContainerSpec {
	if s.InitContainer == nil {
		if cr.CompareVersion("0.12.0") < 0 {
			return InitContainerSpec{
				Image: s.InitImage,
			}
		}
		return InitContainerSpec{}
	}
	return *s.InitContainer
}

// +kubebuilder:validation:XValidation:rule="!(has(self.enabled) && self.enabled) || (has(self.image) && size(self.image) > 0)",message="pmm.image is required when pmm is enabled"
type PMMSpec struct {
	Enabled                  bool                        `json:"enabled,omitempty"`
	Image                    string                      `json:"image,omitempty"`
	MySQLParams              string                      `json:"mysqlParams,omitempty"`
	HAProxyParams            string                      `json:"haproxyParams,omitempty"`
	ServerHost               string                      `json:"serverHost,omitempty"`
	CustomClusterName        string                      `json:"customClusterName,omitempty"`
	Resources                corev1.ResourceRequirements `json:"resources,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext     `json:"containerSecurityContext,omitempty"`
	ImagePullPolicy          corev1.PullPolicy           `json:"imagePullPolicy,omitempty"`
	LivenessProbe            *corev1.Probe               `json:"livenessProbe,omitempty"`
	ReadinessProbe           *corev1.Probe               `json:"readinessProbe,omitempty"`
}

type EncryptionKeySecretSelector struct {
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:default:=encryptionKey
	Key string `json:"key,omitempty"`
}

const DefaultCABundleKey = "ca.crt"

type CABundleSecretSelector struct {
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:default:=ca.crt
	Key string `json:"key,omitempty"`
}

type BackupSpec struct {
	Enabled   bool   `json:"enabled,omitempty"`
	SourcePod string `json:"sourcePod,omitempty"`
	// SourceRole selects the role of the MySQL instance to take backups from
	// when sourcePod is not set. Applies to both on-demand and scheduled backups
	// and can be overridden by spec.sourceRole in PerconaServerMySQLBackup.
	// Defaults to primary (replica for crVersion < 1.4.0). A backup taken from
	// a lagging replica misses the transactions it has not applied yet.
	// Incremental backups always use the instance of the previous backup in their chain.
	// +kubebuilder:validation:Enum=primary;replica
	SourceRole               BackupSourceRole              `json:"sourceRole,omitempty"`
	Image                    string                        `json:"image,omitempty"`
	ImagePullSecrets         []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	ImagePullPolicy          corev1.PullPolicy             `json:"imagePullPolicy,omitempty"`
	ServiceAccountName       string                        `json:"serviceAccountName,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext       `json:"containerSecurityContext,omitempty"`
	Resources                corev1.ResourceRequirements   `json:"resources,omitempty"`
	// +kubebuilder:validation:MaxProperties=100
	Storages     map[string]*BackupStorageSpec `json:"storages,omitempty"`
	BackoffLimit *int32                        `json:"backoffLimit,omitempty"`
	// +kubebuilder:validation:Minimum=0
	StartingDeadlineSeconds *int64 `json:"startingDeadlineSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	SuspendedDeadlineSeconds *int64           `json:"suspendedDeadlineSeconds,omitempty"`
	PiTR                     PiTRSpec         `json:"pitr,omitempty"`
	Schedule                 []BackupSchedule `json:"schedule,omitempty"`

	// Deprecated: not supported since v0.12.0. Use initContainer instead
	InitImage     string             `json:"initImage,omitempty"`
	InitContainer *InitContainerSpec `json:"initContainer,omitempty"`

	// EncryptionKeySecret is the secret key selector for the backup encryption key.
	EncryptionKeySecret *EncryptionKeySecretSelector `json:"encryptionKeySecret,omitempty"`
}

func (s *BackupSpec) GetEncryptionEnabled(storage *BackupStorageSpec) bool {
	if s.EncryptionKeySecret != nil {
		return true
	}
	if storage != nil && storage.EncryptionKeySecret != nil {
		return true
	}
	return false
}

type BackupSchedule struct {
	// +kubebuilder:validation:Required
	Name string `json:"name,omitempty"`
	// +kubebuilder:validation:Required
	Schedule string `json:"schedule,omitempty"`
	Keep     int    `json:"keep,omitempty"`
	// +kubebuilder:validation:Required
	StorageName string `json:"storageName,omitempty"`
	// +kubebuilder:validation:Enum=full;incremental
	// +kubebuilder:default:=full
	Type BackupType `json:"type,omitempty"`
	// SourceRole selects the role of the MySQL instance to take scheduled backups from.
	// Overrides spec.backup.sourceRole and spec.backup.sourcePod for this schedule.
	// +kubebuilder:validation:Enum=primary;replica
	SourceRole BackupSourceRole `json:"sourceRole,omitempty"`
}

func (s *BackupSpec) GetInitSpec(cr *PerconaServerMySQL) InitContainerSpec {
	if s.InitContainer == nil {
		if cr.CompareVersion("0.12.0") < 0 {
			return InitContainerSpec{
				Image: s.InitImage,
			}
		}
		return InitContainerSpec{}
	}
	return *s.InitContainer
}

type BackupStorageType string

const (
	BackupStorageS3    BackupStorageType = "s3"
	BackupStorageGCS   BackupStorageType = "gcs"
	BackupStorageAzure BackupStorageType = "azure"
)

type BackupStorageSpec struct {
	Type                      BackupStorageType                 `json:"type"`
	Volume                    *VolumeSpec                       `json:"volumeSpec,omitempty"`
	S3                        *BackupStorageS3Spec              `json:"s3,omitempty"`
	GCS                       *BackupStorageGCSSpec             `json:"gcs,omitempty"`
	Azure                     *BackupStorageAzureSpec           `json:"azure,omitempty"`
	NodeSelector              map[string]string                 `json:"nodeSelector,omitempty"`
	Resources                 corev1.ResourceRequirements       `json:"resources,omitempty"`
	Affinity                  *corev1.Affinity                  `json:"affinity,omitempty"`
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
	Tolerations               []corev1.Toleration               `json:"tolerations,omitempty"`
	Annotations               map[string]string                 `json:"annotations,omitempty"`
	Labels                    map[string]string                 `json:"labels,omitempty"`
	SchedulerName             string                            `json:"schedulerName,omitempty"`
	PriorityClassName         string                            `json:"priorityClassName,omitempty"`
	PodSecurityContext        *corev1.PodSecurityContext        `json:"podSecurityContext,omitempty"`
	ContainerSecurityContext  *corev1.SecurityContext           `json:"containerSecurityContext,omitempty"`
	RuntimeClassName          *string                           `json:"runtimeClassName,omitempty"`
	VerifyTLS                 *bool                             `json:"verifyTLS,omitempty"`
	ContainerOptions          *BackupContainerOptions           `json:"containerOptions,omitempty"`

	// EncryptionKeySecret is the secret key selector for the backup encryption key.
	// This takes precedence over the encryption key secret in the backup spec.
	// +optional
	EncryptionKeySecret *EncryptionKeySecretSelector `json:"encryptionKeySecret,omitempty"`
}

type BackupContainerOptions struct {
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`
	// +optional
	Args BackupContainerArgs `json:"args"`
}

func (b *BackupContainerOptions) GetEnv() []corev1.EnvVar {
	if b == nil {
		return nil
	}
	return util.MergeEnvLists(b.Env, b.Args.env())
}

func (b *BackupContainerOptions) GetArgs() BackupContainerArgs {
	if b == nil {
		return BackupContainerArgs{}
	}
	return b.Args
}

func (args BackupContainerArgs) GetXtrabackupFlagValue(flag string) string {
	matchPrefix := flag + "="
	for _, arg := range args.Xtrabackup {
		if !strings.HasPrefix(arg, matchPrefix) {
			continue
		}

		return strings.TrimPrefix(arg, matchPrefix)
	}
	return ""
}

type BackupContainerArgs struct {
	// XtraBackup requires --defaults-file to precede every other option.
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MaxLength=1024
	// +kubebuilder:validation:XValidation:rule="!self.exists(arg, arg == '--defaults-file' || arg.startsWith('--defaults-file=')) || (self[0].startsWith('--defaults-file=') && self[0] != '--defaults-file=')",message="--defaults-file must use --defaults-file=<path> syntax and be the first xtrabackup argument"
	// +kubebuilder:validation:XValidation:rule="!self.exists(arg, arg == '--defaults-extra-file' || arg.startsWith('--defaults-extra-file='))",message="--defaults-extra-file is managed by the operator and cannot be specified"
	Xtrabackup []string `json:"xtrabackup,omitempty"`
	Xbcloud    []string `json:"xbcloud,omitempty"`
	Xbstream   []string `json:"xbstream,omitempty"`
}

func (b *BackupContainerArgs) env() []corev1.EnvVar {
	envs := []corev1.EnvVar{}
	if len(b.Xtrabackup) > 0 {
		envs = append(envs, corev1.EnvVar{
			Name:  "XB_EXTRA_ARGS",
			Value: strings.Join(b.Xtrabackup, " "),
		})
	}
	if len(b.Xbcloud) > 0 {
		envs = append(envs, corev1.EnvVar{
			Name:  "XBCLOUD_EXTRA_ARGS",
			Value: strings.Join(b.Xbcloud, " "),
		})
	}
	if len(b.Xbstream) > 0 {
		envs = append(envs, corev1.EnvVar{
			Name:  "XBSTREAM_EXTRA_ARGS",
			Value: strings.Join(b.Xbstream, " "),
		})
	}
	return envs
}

type BackupStorageS3Spec struct {
	Bucket            BucketWithPrefix `json:"bucket"`
	Prefix            string           `json:"prefix,omitempty"`
	CredentialsSecret string           `json:"credentialsSecret"`
	Region            string           `json:"region,omitempty"`
	EndpointURL       string           `json:"endpointUrl,omitempty"`
	// CABundle selects a custom CA certificate bundle for TLS connections to the S3 endpoint.
	// +optional
	CABundle *CABundleSecretSelector `json:"caBundle,omitempty"`
}

// BucketAndPrefix returns bucket name and backup prefix from Bucket concatenated with Prefix.
// BackupStorageS3Spec.Bucket can contain backup path in format `<bucket-name>/<backup-prefix>`.
func (b *BackupStorageS3Spec) BucketAndPrefix() (string, string) {
	bucket := b.Bucket.bucket()
	prefix := b.Bucket.prefix()
	if b.Prefix != "" {
		prefix = path.Join(prefix, b.Prefix)
	}
	if prefix != "" {
		prefix = strings.TrimSuffix(prefix, "/")
		prefix += "/"
	}

	return bucket, prefix
}

// BucketWithPrefix contains a bucket name with or without a prefix in a format <bucket>/<prefix>
type BucketWithPrefix string

// Extracts the bucket name from a combined bucket with prefix string.
func (b BucketWithPrefix) bucket() string {
	bucket, _, _ := strings.Cut(string(b), "/")
	return bucket
}

// Extracts the prefix from a combined bucket with prefix string.
func (b BucketWithPrefix) prefix() string {
	_, prefix, _ := strings.Cut(string(b), "/")
	return prefix
}

type BackupStorageGCSSpec struct {
	Bucket            BucketWithPrefix `json:"bucket"`
	Prefix            string           `json:"prefix,omitempty"`
	CredentialsSecret string           `json:"credentialsSecret"`
	EndpointURL       string           `json:"endpointUrl,omitempty"`

	// STANDARD, NEARLINE, COLDLINE, ARCHIVE
	StorageClass string `json:"storageClass,omitempty"`
}

// BucketAndPrefix returns bucket name and backup prefix from Bucket concatenated with Prefix.
// BackupStorageGCSSpec.Bucket can contain backup path in format `<bucket-name>/<backup-prefix>`.
func (b *BackupStorageGCSSpec) BucketAndPrefix() (string, string) {
	bucket := b.Bucket.bucket()
	prefix := b.Bucket.prefix()
	if b.Prefix != "" {
		prefix = path.Join(prefix, b.Prefix)
	}
	if prefix != "" {
		prefix = strings.TrimSuffix(prefix, "/")
		prefix += "/"
	}

	return bucket, prefix
}

type BackupStorageAzureSpec struct {
	// A container name is a valid DNS name that conforms to the Azure naming rules.
	ContainerName BucketWithPrefix `json:"container"`

	// A prefix is a sub-folder to the backups inside the container
	Prefix string `json:"prefix,omitempty"`

	// A generated key that can be used to authorize access to data in your account using the Shared Key authorization.
	CredentialsSecret string `json:"credentialsSecret"`

	// The endpoint allows clients to securely access data
	EndpointURL string `json:"endpointUrl,omitempty"`

	// Hot (Frequently accessed or modified data), Cool (Infrequently accessed or modified data), Archive (Rarely accessed or modified data)
	StorageClass string `json:"storageClass,omitempty"`
}

// ContainerAndPrefix returns container name from ContainerName and backup prefix from ContainerName concatenated with Prefix.
// BackupStorageAzureSpec.ContainerName can contain backup path in format `<container-name>/<backup-prefix>`.
func (b *BackupStorageAzureSpec) ContainerAndPrefix() (string, string) {
	container := b.ContainerName.bucket()
	prefix := b.ContainerName.prefix()
	if b.Prefix != "" {
		prefix = path.Join(prefix, b.Prefix)
	}
	if prefix != "" {
		prefix = strings.TrimSuffix(prefix, "/")
		prefix += "/"
	}

	return container, prefix
}

// +kubebuilder:validation:XValidation:rule="!(has(self.enabled) && self.enabled) || !has(self.binlogServer) || (has(self.binlogServer.image) && self.binlogServer.image != '')",message="binlogServer.image is required when pitr is enabled"
// +kubebuilder:validation:XValidation:rule="!(has(self.enabled) && self.enabled) || !has(self.binlogServer) || (has(self.binlogServer.size) && self.binlogServer.size > 0)",message="binlogServer.size is required when pitr is enabled"

type PiTRSpec struct {
	Enabled bool `json:"enabled,omitempty"`

	BinlogServer *BinlogServerSpec `json:"binlogServer,omitempty"`
}

type BinlogServerStorageSpec struct {
	S3         *BackupStorageS3Spec               `json:"s3,omitempty"`
	Encryption *BinlogServerStorageEncryptionSpec `json:"encryption,omitempty"`
}

type BinlogServerStorageEncryptionSpec struct {
	// KekID is the ID of the key encryption key (KEK) used to encrypt the data encryption key (DEK) in the keyring file.
	// If unspecified, uses the first key in the file.
	// +kubebuilder:validation:Optional
	KekID string `json:"kekId,omitempty"`
	// +kubebuilder:default=AES-256-CTR
	// +kubebuilder:validation:Enum=AES-128-CTR;AES-192-CTR;AES-256-CTR
	Cipher string `json:"cipher,omitempty"`
}

type BinlogServerKeyringSecretSelector struct {
	// Name of the secret containing the keyring file.
	// +kubebuilder:validation:Required
	Name string `json:"name"`
	// Key in the Secret containing the keyring file. Defaults to "keyring.json".
	// +kubebuilder:default=keyring.json
	Key string `json:"key,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.size) || self.size <= 1",message="binlogServer size cannot be more than 1"
// +kubebuilder:validation:XValidation:rule="!self.?storage.?encryption.hasValue() || has(self.keyringSecret)",message="binlogServer.keyringSecret is required when binlogServer.storage.encryption is set"
type BinlogServerSpec struct {
	Storage BinlogServerStorageSpec `json:"storage,omitempty"`

	// KeyringSecret is a reference to a Secret containing the keyring file.
	// It is required to encrypt new binlog files and to read already encrypted
	// ones, so it must stay configured even after storage encryption is disabled
	// if the storage still holds encrypted binlogs.
	KeyringSecret *BinlogServerKeyringSecretSelector `json:"keyringSecret,omitempty"`

	// The number of seconds the MySQL client library will wait to establish a connection with a remote host
	// +kubebuilder:default=30
	ConnectTimeout int32 `json:"connectTimeout,omitempty"`
	// The number of seconds the MySQL client library will wait to read data from a remote server.
	// +kubebuilder:default=30
	ReadTimeout int32 `json:"readTimeout,omitempty"`
	// The number of seconds the MySQL client library will wait to write data to a remote server.
	// +kubebuilder:default=30
	WriteTimeout int32 `json:"writeTimeout,omitempty"`
	// Specifies the server ID that the utility will be using when connecting to a remote MySQL server
	ServerID int32 `json:"serverId,omitempty"`
	// The number of seconds the utility will spend in disconnected mode between reconnection attempts.
	// +kubebuilder:default=30
	IdleTime int32 `json:"idleTime,omitempty"`
	// SSLMode specifies the SSL mode for the connection to MySQL.
	// +kubebuilder:default="verify_identity"
	SSLMode string `json:"sslMode,omitempty"`
	// VerifyChecksum enables checksum verification during replication.
	// +kubebuilder:default=true
	VerifyChecksum *bool `json:"verifyChecksum,omitempty"`
	// RewriteFileSize specifies the maximum binlog file size for rewrite.
	// +kubebuilder:default="128M"
	RewriteFileSize string `json:"rewriteFileSize,omitempty"`
	// CheckpointSize specifies the storage checkpoint size.
	// +kubebuilder:default="16M"
	CheckpointSize string `json:"checkpointSize,omitempty"`
	// CheckpointInterval specifies the storage checkpoint interval.
	// +kubebuilder:default="30s"
	CheckpointInterval string `json:"checkpointInterval,omitempty"`
	// LogLevel specifies the log level.
	// +kubebuilder:default="info"
	LogLevel string `json:"logLevel,omitempty"`

	PodSpec `json:",inline"`
}

func (s *BinlogServerSpec) SetDefaults() {
	if s.KeyringSecret != nil && s.KeyringSecret.Key == "" {
		s.KeyringSecret.Key = "keyring.json"
	}
	if s.Storage.Encryption != nil && s.Storage.Encryption.Cipher == "" {
		s.Storage.Encryption.Cipher = "AES-256-CTR"
	}
	if s.SSLMode == "" {
		s.SSLMode = "verify_identity"
	}
	if s.VerifyChecksum == nil {
		t := true
		s.VerifyChecksum = &t
	}
	if s.RewriteFileSize == "" {
		s.RewriteFileSize = "128M"
	}
	if s.CheckpointSize == "" {
		s.CheckpointSize = "16M"
	}
	if s.CheckpointInterval == "" {
		s.CheckpointInterval = "30s"
	}
	if s.ConnectTimeout == 0 {
		s.ConnectTimeout = 30
	}
	if s.ReadTimeout == 0 {
		s.ReadTimeout = 30
	}
	if s.WriteTimeout == 0 {
		s.WriteTimeout = 30
	}
	if s.IdleTime == 0 {
		s.IdleTime = 30
	}
	if s.LogLevel == "" {
		s.LogLevel = "info"
	}
	if s.ServerID == 0 {
		s.ServerID = 100
	}
}

type ProxySpec struct {
	Router  *MySQLRouterSpec `json:"router,omitempty"`
	HAProxy *HAProxySpec     `json:"haproxy,omitempty"`
}

func (p *ProxySpec) LoadBalancerExposed() bool {
	if p.Router != nil && p.Router.Enabled && p.Router.Expose.Type == corev1.ServiceTypeLoadBalancer {
		return true
	}
	if p.HAProxy != nil && p.HAProxy.Enabled && p.HAProxy.Expose.Type == corev1.ServiceTypeLoadBalancer {
		return true
	}

	return false
}

// +kubebuilder:validation:XValidation:rule="!(has(self.enabled) && self.enabled) || (has(self.image) && size(self.image) > 0)",message="router.image is required when router is enabled"
// +kubebuilder:validation:XValidation:rule="!(has(self.enabled) && self.enabled) || (has(self.size) && self.size > 0)",message="router.size must be greater than 0 when router is enabled"
type MySQLRouterSpec struct {
	Enabled bool `json:"enabled,omitempty"`

	Expose ServiceExpose `json:"expose,omitempty"`

	Ports []corev1.ServicePort `json:"ports,omitempty"`

	PodSpec `json:",inline"`
}

// +kubebuilder:validation:XValidation:rule="has(self.image) && size(self.image) > 0",message="toolkit.image is required"
type ToolkitSpec struct {
	ContainerSpec `json:",inline"`
}

// +kubebuilder:validation:XValidation:rule="!(has(self.enabled) && self.enabled) || (has(self.image) && size(self.image) > 0)",message="haproxy.image is required when haproxy is enabled"
// +kubebuilder:validation:XValidation:rule="!(has(self.enabled) && self.enabled) || (has(self.size) && self.size > 0)",message="haproxy.size must be greater than 0 when haproxy is enabled"
type HAProxySpec struct {
	Enabled bool `json:"enabled,omitempty"`

	Expose ServiceExpose `json:"expose,omitempty"`

	PodSpec `json:",inline"`

	// SidecarResources defines resource limits and requests per sidecar container name
	// (e.g. "mysql-monit"). If a container is not listed, it runs without resource constraints.
	SidecarResources map[string]corev1.ResourceRequirements `json:"sidecarResources,omitempty"`
}

type PodDisruptionBudgetSpec struct {
	MinAvailable   *intstr.IntOrString `json:"minAvailable,omitempty"`
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}

type PodAffinity struct {
	TopologyKey *string          `json:"antiAffinityTopologyKey,omitempty"`
	Advanced    *corev1.Affinity `json:"advanced,omitempty"`
}

type VolumeSpec struct {
	// EmptyDir to use as data volume for mysql. EmptyDir represents a temporary
	// directory that shares a pod's lifetime.
	// +optional
	EmptyDir *corev1.EmptyDirVolumeSource `json:"emptyDir,omitempty"`

	// HostPath to use as data volume for mysql. HostPath represents a
	// pre-existing file or directory on the host machine that is directly
	// exposed to the container.
	// +optional
	HostPath *corev1.HostPathVolumeSource `json:"hostPath,omitempty"`

	// PersistentVolumeClaim to specify PVC spec for the volume for mysql data.
	// It has the highest level of precedence, followed by HostPath and
	// EmptyDir. And represents the PVC specification.
	// +optional
	PersistentVolumeClaim *corev1.PersistentVolumeClaimSpec `json:"persistentVolumeClaim,omitempty"`
}

type ServiceExpose struct {
	Type                          corev1.ServiceType                       `json:"type,omitempty"`
	LoadBalancerSourceRanges      []string                                 `json:"loadBalancerSourceRanges,omitempty"`
	AllocateLoadBalancerNodePorts *bool                                    `json:"allocateLoadBalancerNodePorts,omitempty"`
	Annotations                   map[string]string                        `json:"annotations,omitempty"`
	Labels                        map[string]string                        `json:"labels,omitempty"`
	InternalTrafficPolicy         *corev1.ServiceInternalTrafficPolicyType `json:"internalTrafficPolicy,omitempty"` //nolint:staticcheck //FIXME: https://perconadev.atlassian.net/browse/K8SPS-764
	ExternalTrafficPolicy         corev1.ServiceExternalTrafficPolicyType  `json:"externalTrafficPolicy,omitempty"` //nolint:staticcheck //FIXME: https://perconadev.atlassian.net/browse/K8SPS-764
}

// SaveOldMeta determines if both annotations and labels of the service expose are empty.
func (e *ServiceExpose) SaveOldMeta() bool {
	return len(e.Annotations) == 0 && len(e.Labels) == 0
}

type ServiceExposeTogglable struct {
	Enabled bool `json:"enabled,omitempty"`

	ServiceExpose `json:",inline"`
}

type MySQLExpose struct {
	ServiceExposeTogglable `json:",inline"`

	// AdvertiseExternalAddress makes each member announce its per-pod
	// LoadBalancer address as report_host. Requires group-replication,
	// expose.enabled and expose.type LoadBalancer. If
	// loadBalancerSourceRanges is set it must include the pod CIDRs of
	// every Kubernetes cluster in the ClusterSet.
	AdvertiseExternalAddress bool `json:"advertiseExternalAddress,omitempty"`
}

type StatefulAppState string

func (s StatefulAppState) String() string {
	return cases.Title(language.English).String(string(s))
}

const (
	StateNew          StatefulAppState = ""
	StateInitializing StatefulAppState = "initializing"
	StateStopping     StatefulAppState = "stopping"
	StatePaused       StatefulAppState = "paused"
	StateReady        StatefulAppState = "ready"
	StateError        StatefulAppState = "error"
)

type StatefulAppStatus struct {
	Size    int32            `json:"size,omitempty"`
	Ready   int32            `json:"ready,omitempty"`
	State   StatefulAppState `json:"state,omitempty"`
	Version string           `json:"version,omitempty"`
	ImageID string           `json:"imageID,omitempty"`
}

// PerconaServerMySQLStatus defines the observed state of PerconaServerMySQL
type PerconaServerMySQLStatus struct { // INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file
	MySQL          StatefulAppStatus  `json:"mysql,omitempty"`
	Orchestrator   StatefulAppStatus  `json:"orchestrator,omitempty"`
	HAProxy        StatefulAppStatus  `json:"haproxy,omitempty"`
	Router         StatefulAppStatus  `json:"router,omitempty"`
	BinlogServer   StatefulAppStatus  `json:"binlogServer,omitempty"`
	State          StatefulAppState   `json:"state,omitempty"`
	ClusterType    ClusterType        `json:"clusterType,omitempty"`
	BackupVersion  string             `json:"backupVersion,omitempty"`
	PMMVersion     string             `json:"pmmVersion,omitempty"`
	ToolkitVersion string             `json:"toolkitVersion,omitempty"`
	Conditions     []metav1.Condition `json:"conditions,omitempty"`
	// +optional
	Host               string                              `json:"host"`
	InnoDBClusterName  string                              `json:"innodbClusterName,omitempty"`
	StorageAutoscaling map[string]StorageAutoscalingStatus `json:"storageAutoscaling,omitempty"`
	// StartedMySQLPods is how many MySQL pods, counted from ordinal 0, have been
	// ready together since the cluster last started from zero pods.
	StartedMySQLPods int32 `json:"startedMySQLPods,omitempty"`
}

type UserSecretKeySelector struct {
	// +kubebuilder:validation:Required
	Name string `json:"name"`
	// +kubebuilder:validation:Optional
	// +kubebuilder:default:=password
	Key string `json:"key"`
}

// User defines a MySQL user
type User struct {
	// Name of the user to be created.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern="^[^`'\\\\]*$"
	Name string `json:"name"`
	// PasswordSecretRef is a reference to the Secret that holds this user's password.
	// +kubebuilder:validation:Optional
	PasswordSecretRef *UserSecretKeySelector `json:"passwordSecretRef,omitempty"`
	// DBs is a list of databases that the user has access to. If empty, the user will have access to all databases.
	// +kubebuilder:validation:items:Pattern="^[^`'\\\\]*$"
	DBs []string `json:"dbs,omitempty"`
	// Hosts is a list of hosts that the user can connect from. If empty, the user will be able to connect from any host.
	// +kubebuilder:validation:items:Pattern="^[^`'\\\\]*$"
	Hosts []string `json:"hosts,omitempty"`
	// Grants is a list of grants that the user has. If empty, the user will have all privileges.
	Grants []string `json:"grants,omitempty"`
	// WithGrantOption grants the user the ability to grant their own privileges to other users.
	WithGrantOption bool `json:"withGrantOption,omitempty"`
}

var invalidSecretNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

// DefaultCustomUserSecretName returns the name of the Secret that stores the
// auto-generated password for a custom user.
func (cr *PerconaServerMySQL) DefaultCustomUserSecretName(u User) string {
	name := fmt.Sprintf("%s-user-%s", cr.GetName(), u.Name)
	if len(validation.IsDNS1123Subdomain(name)) == 0 {
		return name
	}

	sanitized := strings.Trim(invalidSecretNameChars.ReplaceAllString(strings.ToLower(u.Name), "-"), "-")
	hash := FNVHash([]byte(u.Name))
	return fmt.Sprintf("%s-user-%s-%s", cr.GetName(), sanitized, hash)
}

func (cr *PerconaServerMySQL) InternalCustomUserSecretName() string {
	return fmt.Sprintf("%s-internal-custom-users", cr.GetName())
}

func (s *PerconaServerMySQLStatus) CompareMySQLVersion(ver string) int {
	return v.Must(v.NewVersion(s.MySQL.Version)).Compare(v.Must(v.NewVersion(ver)))
}

const (
	ConditionInnoDBClusterBootstrapped   string = "InnoDBClusterBootstrapped"
	ConditionClusterSetMember            string = "ClusterSetMember"
	ConditionAwaitingExternalBootstrap   string = "AwaitingExternalBootstrap"
	ConditionMySQLConfigSynced                  = "MySQLConfigSynced"
	ConditionClusterTypeSwitchInProgress string = "ClusterTypeSwitchInProgress"
	ConditionPrimaryWritable             string = "PrimaryWritable"
	ConditionFailoverInProgress          string = "FailoverInProgress"
	ConditionReplicationLagging          string = "ReplicationLagging"

	// ConditionBinlogPurgeInProgress reports the binlog purge requested with the
	// percona.com/purge-binlogs-to or percona.com/purge-binlogs-before annotation.
	// It is True while the purge is in progress (or waits for a restore to finish,
	// reason WaitingForRestore). Once the purge is finished, the outcome is reported
	// in an event (e.g. BinlogPurgeSucceeded or BinlogPurgeFailed) and the condition
	// is removed, unless the purge failed: then it is False with the failure reason
	// (PurgeFailed, PurgePartiallyFailed or InvalidRequest) until the next purge
	// starts. ObservedGeneration is the generation of the cluster when the condition
	// was written. Annotations don't change the generation, so it identifies the
	// spec the purge ran with, not the purge request.
	ConditionBinlogPurgeInProgress string = "BinlogPurgeInProgress"

	// Deprecated, preserved only for backward compatibility
	ConditionClusterSetReplicationRunning string = "ClusterSetReplicationRunning"
	// Deprecated: replaced by ConditionPrimaryWritable and ConditionFailoverInProgress from crVersion 1.4.0.
	ConditionAsyncFailoverBlocked string = "AsyncFailoverBlocked"
)

const (
	ClusterSetMemberReasonPrimary = "Primary"
	ClusterSetMemberReasonReplica = "Replica"
)

// Reasons of the BinlogPurgeInProgress condition.
const (
	// BinlogPurgeReasonWaitingForRestore means that the purge is requested but
	// waits for a running restore to finish. The binlog server keeps running.
	BinlogPurgeReasonWaitingForRestore = "WaitingForRestore"
	BinlogPurgeReasonStopping          = "StoppingBinlogServer"
	BinlogPurgeReasonRunning           = "PurgeJobRunning"
	// BinlogPurgeReasonPending means that the purge Job is created but its pod
	// can't start (e.g. it is unschedulable or its image can't be pulled). The
	// binlog server is stopped. Removing the purge annotation cancels the purge.
	BinlogPurgeReasonPending = "PurgeJobPending"
	// BinlogPurgeReasonCanceling means that the purge annotation was removed
	// before the purge started, and the operator is deleting the purge Job.
	BinlogPurgeReasonCanceling = "Canceling"
	BinlogPurgeReasonFailed    = "PurgeFailed"
	// BinlogPurgeReasonPartiallyFailed means that binlog_server failed to delete
	// some of the binary logs. Deleted binary logs can't be restored.
	BinlogPurgeReasonPartiallyFailed = "PurgePartiallyFailed"
	BinlogPurgeReasonInvalidRequest  = "InvalidRequest"
	// BinlogPurgeReasonResultUnknown means that the purge Job completed, but the
	// result of the purge helper is not available, so the binary logs may have
	// been purged fully or partially. The purge Job logs contain the result.
	BinlogPurgeReasonResultUnknown = "PurgeResultUnknown"
)

// PerconaServerMySQL is the Schema for the perconaservermysqls API
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Replication",type=string,JSONPath=".spec.mysql.clusterType"
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=".status.host"
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=".status.state"
// +kubebuilder:printcolumn:name="MySQL",type=string,JSONPath=".status.mysql.ready"
// +kubebuilder:printcolumn:name="Orchestrator",type=string,JSONPath=".status.orchestrator.ready"
// +kubebuilder:printcolumn:name="HAProxy",type=string,JSONPath=".status.haproxy.ready"
// +kubebuilder:printcolumn:name="Router",type=string,JSONPath=".status.router.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:resource:shortName=ps
type PerconaServerMySQL struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PerconaServerMySQLSpec   `json:"spec,omitempty"`
	Status PerconaServerMySQLStatus `json:"status,omitempty"` // Make sure that the Status is updated after making changes. See the description of `(*PerconaServerMySQLReconciler) reconcileCRStatus` method for details.
}

//+kubebuilder:object:root=true

// PerconaServerMySQLList contains a list of PerconaServerMySQL
type PerconaServerMySQLList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PerconaServerMySQL `json:"items"`
}

type SystemUser string

const (
	UserHeartbeat      SystemUser = "heartbeat"
	UserMonitor        SystemUser = "monitor"
	UserOperator       SystemUser = "operator"
	UserOrchestrator   SystemUser = "orchestrator"
	UserPMMServerToken SystemUser = "pmmservertoken"
	UserReplication    SystemUser = "replication"
	UserRoot           SystemUser = "root"
	UserXtraBackup     SystemUser = "xtrabackup"
	UserClusterSet     SystemUser = "clusterset"
	UserConfigurator   SystemUser = "configurator"
)

// systemUsers is the canonical, ordered list of every SystemUser value.
// It is the single source of truth used to build knownSystemUsers (path
// validation) and to derive the password-managed subset returned by
// secret.SystemUsers.
var systemUsers = []SystemUser{
	UserHeartbeat,
	UserMonitor,
	UserOperator,
	UserOrchestrator,
	UserPMMServerToken,
	UserReplication,
	UserRoot,
	UserXtraBackup,
	UserClusterSet,
	UserConfigurator,
}

// knownSystemUsers is the closed set of SystemUser values. Callers that join
// SystemUser into a filesystem path (e.g. naming.CredsMountPath/<user>) must
// validate against this set so an unexpected value cannot traverse outside.
var knownSystemUsers = func() map[SystemUser]struct{} {
	m := make(map[SystemUser]struct{}, len(systemUsers))
	for _, u := range systemUsers {
		m[u] = struct{}{}
	}
	return m
}()

// AllSystemUsers returns a copy of the canonical SystemUser list.
func AllSystemUsers() []SystemUser {
	out := make([]SystemUser, len(systemUsers))
	copy(out, systemUsers)
	return out
}

func (u SystemUser) IsKnown() bool {
	_, ok := knownSystemUsers[u]
	return ok
}

// MySQLSpec returns the MySQL specification from the PerconaServerMySQL custom resource.
func (cr *PerconaServerMySQL) MySQLSpec() *MySQLSpec {
	return &cr.Spec.MySQL
}

// PMMSpec returns the PMM specification from the PerconaServerMySQL custom resource.
func (cr *PerconaServerMySQL) PMMSpec() *PMMSpec {
	return cr.Spec.PMM
}

// OrchestratorSpec returns the Orchestrator specification from the PerconaServerMySQL custom resource.
func (cr *PerconaServerMySQL) OrchestratorSpec() *OrchestratorSpec {
	return &cr.Spec.Orchestrator
}

func (cr *PerconaServerMySQL) GlobalLabels() map[string]string {
	if cr.Spec.Metadata == nil || cr.Spec.Metadata.Labels == nil {
		return nil
	}

	m := make(map[string]string, len(cr.Spec.Metadata.Labels))
	maps.Copy(m, cr.Spec.Metadata.Labels)

	return m
}

func (cr *PerconaServerMySQL) GlobalAnnotations() map[string]string {
	if cr.Spec.Metadata == nil || cr.Spec.Metadata.Annotations == nil {
		return nil
	}

	m := make(map[string]string, len(cr.Spec.Metadata.Annotations))
	maps.Copy(m, cr.Spec.Metadata.Annotations)

	return m
}

func (cr *PerconaServerMySQL) CanBackup() error {
	if cr.Status.State == StateReady {
		return nil
	}

	if !cr.Spec.Unsafe.BackupNonReadyCluster {
		return errors.Errorf("unsafeFlags.backupNonReadyCluster must be true to run backup on cluster with status %s", cr.Status.State)
	}

	if cr.Status.MySQL.Ready < int32(1) {
		return errors.New("there are no ready MySQL nodes")
	}

	return nil
}

func (cr *PerconaServerMySQL) Version() *v.Version {
	return v.Must(v.NewVersion(cr.Spec.CRVersion))
}

// CompareVersion compares given version to current version.
// Returns -1, 0, or 1 if given version is smaller, equal, or larger than the current version, respectively.
func (cr *PerconaServerMySQL) CompareVersion(ver string) int {
	return cr.Version().Compare(v.Must(v.NewVersion(ver)))
}

func (cr *PerconaServerMySQL) DefaultSecretName() string {
	return cr.Name + "-secrets"
}

func (cr *PerconaServerMySQL) DefaultSSLSecretName() string {
	return cr.Name + "-ssl"
}

// CheckNSetDefaults validates and sets default values for the PerconaServerMySQL custom resource.
func (cr *PerconaServerMySQL) CheckNSetDefaults(_ context.Context, serverVersion *platform.ServerVersion) error {
	if len(cr.Spec.MySQL.ClusterType) == 0 {
		cr.Spec.MySQL.ClusterType = ClusterTypeGR
	}

	if valid := cr.Spec.MySQL.ClusterType.isValid(); !valid {
		return errors.Errorf("%s is not a valid clusterType, valid options are %s and %s", cr.Spec.MySQL.ClusterType, ClusterTypeGR, ClusterTypeAsync)
	}

	if cr.Spec.MySQL.AutoConfig.IsEnabled() && cr.Spec.MySQL.AutoConfig.LoadType == "" {
		cr.Spec.MySQL.AutoConfig.LoadType = AutoConfigLoadTypeSomeWrites
	}

	if cr.Spec.Orchestrator.Failover != nil {
		if cr.Spec.MySQL.ClusterType != ClusterTypeAsync {
			return errors.Errorf("orchestrator.failover only applies to %s clusters", ClusterTypeAsync)
		}

		cr.Spec.Orchestrator.Failover.SetDefaults()

		if err := cr.Spec.Orchestrator.Failover.validate(); err != nil {
			return err
		}
	}

	if err := cr.validateStorageAutoscaling(); err != nil {
		return errors.Wrap(err, "validate storage autoscaling")
	}

	if err := cr.validateLogCollector(); err != nil {
		return errors.Wrap(err, "validate log collector")
	}
	cr.setStorageAutoscalingDefaults()

	if cr.Spec.Backup == nil {
		cr.Spec.Backup = new(BackupSpec)
	}
	for _, storage := range cr.Spec.Backup.Storages {
		if storage != nil && storage.S3 != nil && storage.S3.CABundle != nil && storage.S3.CABundle.Key == "" {
			storage.S3.CABundle.Key = DefaultCABundleKey
		}
	}
	if binlogServer := cr.Spec.Backup.PiTR.BinlogServer; binlogServer != nil &&
		binlogServer.Storage.S3 != nil && binlogServer.Storage.S3.CABundle != nil &&
		binlogServer.Storage.S3.CABundle.Key == "" {
		binlogServer.Storage.S3.CABundle.Key = DefaultCABundleKey
	}

	if cr.Spec.Backup.Enabled {
		if len(cr.Spec.Backup.Image) == 0 {
			return errors.New("backup.image can't be empty")
		}

		scheduleNames := make(map[string]struct{}, len(cr.Spec.Backup.Schedule))
		for _, sch := range cr.Spec.Backup.Schedule {
			if _, ok := scheduleNames[sch.Name]; ok {
				return errors.Errorf("scheduled backups should have different names: %s name is used by multiple schedules", sch.Name)
			}
			scheduleNames[sch.Name] = struct{}{}
			_, ok := cr.Spec.Backup.Storages[sch.StorageName]
			if !ok {
				return errors.Errorf("storage %s doesn't exist", sch.StorageName)
			}
			if sch.Schedule != "" {
				_, err := cron.ParseStandard(sch.Schedule)
				if err != nil {
					return errors.Wrap(err, "invalid schedule format")
				}
			}
		}

		for i, sch := range cr.Spec.Backup.Schedule {
			if sch.Type == "" {
				cr.Spec.Backup.Schedule[i].Type = BackupTypeFull
			}
		}
	}

	if cr.Spec.MySQL.StartupProbe.InitialDelaySeconds == 0 {
		cr.Spec.MySQL.StartupProbe.InitialDelaySeconds = 15
	}
	if cr.Spec.MySQL.StartupProbe.PeriodSeconds == 0 {
		cr.Spec.MySQL.StartupProbe.PeriodSeconds = 10
	}
	if cr.Spec.MySQL.StartupProbe.FailureThreshold == 0 {
		cr.Spec.MySQL.StartupProbe.FailureThreshold = 1
	}
	if cr.Spec.MySQL.StartupProbe.SuccessThreshold == 0 {
		cr.Spec.MySQL.StartupProbe.SuccessThreshold = 1
	}
	if cr.Spec.MySQL.StartupProbe.TimeoutSeconds == 0 {
		// The startup probe runs the bootstrap (including the clone), so its
		// timeout caps how long a clone may take. From 1.3.0 a clone may run for
		// as long as it keeps making progress (the stall watchdog aborts only a
		// frozen clone), so we give it a much larger cap: 7 days. Only an
		// explicitly older crVersion keeps the previous 12 hours - an empty
		// crVersion is defaulted to the current version, so it uses the new cap
		// too (and this also avoids CompareVersion panicking on an empty value).
		if cr.Spec.CRVersion == "" || cr.CompareVersion("1.3.0") >= 0 {
			cr.Spec.MySQL.StartupProbe.TimeoutSeconds = 7 * 24 * 60 * 60
		} else {
			cr.Spec.MySQL.StartupProbe.TimeoutSeconds = 12 * 60 * 60
		}
	}

	if cr.Spec.MySQL.LivenessProbe.InitialDelaySeconds == 0 {
		cr.Spec.MySQL.LivenessProbe.InitialDelaySeconds = 15
	}
	if cr.Spec.MySQL.LivenessProbe.PeriodSeconds == 0 {
		cr.Spec.MySQL.LivenessProbe.PeriodSeconds = 10
	}
	if cr.Spec.MySQL.LivenessProbe.FailureThreshold == 0 {
		cr.Spec.MySQL.LivenessProbe.FailureThreshold = 3
	}
	if cr.Spec.MySQL.LivenessProbe.SuccessThreshold == 0 {
		cr.Spec.MySQL.LivenessProbe.SuccessThreshold = 1
	}
	if cr.Spec.MySQL.LivenessProbe.TimeoutSeconds == 0 {
		cr.Spec.MySQL.LivenessProbe.TimeoutSeconds = 10
	}

	if cr.Spec.MySQL.ReadinessProbe.InitialDelaySeconds == 0 {
		cr.Spec.MySQL.ReadinessProbe.InitialDelaySeconds = 30
	}
	if cr.Spec.MySQL.ReadinessProbe.PeriodSeconds == 0 {
		cr.Spec.MySQL.ReadinessProbe.PeriodSeconds = 5
	}
	if cr.Spec.MySQL.ReadinessProbe.FailureThreshold == 0 {
		cr.Spec.MySQL.ReadinessProbe.FailureThreshold = 3
	}
	if cr.Spec.MySQL.ReadinessProbe.SuccessThreshold == 0 {
		cr.Spec.MySQL.ReadinessProbe.SuccessThreshold = 1
	}
	if cr.Spec.MySQL.ReadinessProbe.TimeoutSeconds == 0 {
		cr.Spec.MySQL.ReadinessProbe.TimeoutSeconds = 3
	}

	if cr.Spec.Proxy.Router == nil {
		cr.Spec.Proxy.Router = new(MySQLRouterSpec)
	}

	if cr.Spec.Proxy.Router.StartupProbe.InitialDelaySeconds == 0 {
		cr.Spec.Proxy.Router.StartupProbe.InitialDelaySeconds = 5
	}
	if cr.Spec.Proxy.Router.StartupProbe.PeriodSeconds == 0 {
		cr.Spec.Proxy.Router.StartupProbe.PeriodSeconds = 5
	}
	if cr.Spec.Proxy.Router.StartupProbe.FailureThreshold == 0 {
		cr.Spec.Proxy.Router.StartupProbe.FailureThreshold = 1
	}
	if cr.Spec.Proxy.Router.StartupProbe.SuccessThreshold == 0 {
		cr.Spec.Proxy.Router.StartupProbe.SuccessThreshold = 1
	}
	if cr.Spec.Proxy.Router.StartupProbe.TimeoutSeconds == 0 {
		cr.Spec.Proxy.Router.StartupProbe.TimeoutSeconds = 3
	}

	if cr.Spec.Proxy.Router.ReadinessProbe.PeriodSeconds == 0 {
		cr.Spec.Proxy.Router.ReadinessProbe.PeriodSeconds = 5
	}
	if cr.Spec.Proxy.Router.ReadinessProbe.FailureThreshold == 0 {
		cr.Spec.Proxy.Router.ReadinessProbe.FailureThreshold = 3
	}
	if cr.Spec.Proxy.Router.ReadinessProbe.SuccessThreshold == 0 {
		cr.Spec.Proxy.Router.ReadinessProbe.SuccessThreshold = 1
	}
	if cr.Spec.Proxy.Router.ReadinessProbe.TimeoutSeconds == 0 {
		cr.Spec.Proxy.Router.ReadinessProbe.TimeoutSeconds = 3
	}

	if cr.Spec.Proxy.HAProxy == nil {
		cr.Spec.Proxy.HAProxy = new(HAProxySpec)
	}

	if cr.Spec.Proxy.HAProxy.LivenessProbe.InitialDelaySeconds == 0 {
		cr.Spec.Proxy.HAProxy.LivenessProbe.InitialDelaySeconds = 60
	}
	if cr.Spec.Proxy.HAProxy.LivenessProbe.TimeoutSeconds == 0 {
		cr.Spec.Proxy.HAProxy.LivenessProbe.TimeoutSeconds = 3
	}
	if cr.Spec.Proxy.HAProxy.LivenessProbe.PeriodSeconds == 0 {
		cr.Spec.Proxy.HAProxy.LivenessProbe.PeriodSeconds = 30
	}
	if cr.Spec.Proxy.HAProxy.LivenessProbe.SuccessThreshold == 0 {
		cr.Spec.Proxy.HAProxy.LivenessProbe.SuccessThreshold = 1
	}
	if cr.Spec.Proxy.HAProxy.LivenessProbe.FailureThreshold == 0 {
		cr.Spec.Proxy.HAProxy.LivenessProbe.FailureThreshold = 4
	}

	if cr.Spec.Proxy.HAProxy.ReadinessProbe.InitialDelaySeconds == 0 {
		cr.Spec.Proxy.HAProxy.ReadinessProbe.InitialDelaySeconds = 15
	}
	if cr.Spec.Proxy.HAProxy.ReadinessProbe.TimeoutSeconds == 0 {
		cr.Spec.Proxy.HAProxy.ReadinessProbe.TimeoutSeconds = 1
	}
	if cr.Spec.Proxy.HAProxy.ReadinessProbe.PeriodSeconds == 0 {
		cr.Spec.Proxy.HAProxy.ReadinessProbe.PeriodSeconds = 5
	}
	if cr.Spec.Proxy.HAProxy.ReadinessProbe.SuccessThreshold == 0 {
		cr.Spec.Proxy.HAProxy.ReadinessProbe.SuccessThreshold = 1
	}
	if cr.Spec.Proxy.HAProxy.ReadinessProbe.FailureThreshold == 0 {
		cr.Spec.Proxy.HAProxy.ReadinessProbe.FailureThreshold = 3
	}

	if cr.Spec.Proxy.HAProxy.StartupProbe.InitialDelaySeconds == 0 {
		cr.Spec.Proxy.HAProxy.StartupProbe.InitialDelaySeconds = 10
	}
	if cr.Spec.Proxy.HAProxy.StartupProbe.PeriodSeconds == 0 {
		cr.Spec.Proxy.HAProxy.StartupProbe.PeriodSeconds = 10
	}
	if cr.Spec.Proxy.HAProxy.StartupProbe.SuccessThreshold == 0 {
		cr.Spec.Proxy.HAProxy.StartupProbe.SuccessThreshold = 1
	}
	if cr.Spec.Proxy.HAProxy.StartupProbe.TimeoutSeconds == 0 {
		cr.Spec.Proxy.HAProxy.StartupProbe.TimeoutSeconds = 3
	}
	if cr.Spec.Proxy.HAProxy.StartupProbe.FailureThreshold == 0 {
		cr.Spec.Proxy.HAProxy.StartupProbe.FailureThreshold = 10
	}

	var fsgroup *int64
	if serverVersion != nil && serverVersion.Platform != platform.Openshift {
		var tp int64 = 1001
		fsgroup = &tp
	}
	sc := &corev1.PodSecurityContext{
		SupplementalGroups: []int64{1001},
		FSGroup:            fsgroup,
	}

	if cr.Spec.MySQL.PodSecurityContext == nil {
		cr.Spec.MySQL.PodSecurityContext = sc
	}

	if cr.Spec.Orchestrator.PodSecurityContext == nil {
		cr.Spec.Orchestrator.PodSecurityContext = sc
	}

	if cr.Spec.Orchestrator.ServiceAccountName == "" {
		cr.Spec.Orchestrator.ServiceAccountName = "percona-server-mysql-operator-orchestrator"
	}

	var err error
	cr.Spec.MySQL.VolumeSpec, err = cr.Spec.MySQL.VolumeSpec.validateVolume()
	if err != nil {
		return errors.Wrap(err, "reconcile mysql volumeSpec")
	}

	for i := range cr.Spec.MySQL.SidecarPVCs {
		defaultPVCSpec(&cr.Spec.MySQL.SidecarPVCs[i].Spec)
	}

	cr.Spec.MySQL.reconcileAffinityOpts()
	cr.Spec.Orchestrator.reconcileAffinityOpts()

	if cr.Spec.MySQL.Size == 1 {
		cr.Spec.UpdateStrategy = appsv1.RollingUpdateStatefulSetStrategyType
	}

	if cr.Spec.MySQL.ClusterType == ClusterTypeAsync {
		for _, env := range cr.Spec.MySQL.Env {
			switch env.Name {
			case naming.EnvBootstrapReadTimeout:
				readTimeout, err := strconv.Atoi(env.Value)
				if err != nil {
					return errors.Wrap(err, "failed to parse BOOTSTRAP_READ_TIMEOUT")
				}
				if readTimeout < 0 {
					return errors.New("BOOTSTRAP_READ_TIMEOUT should be a positive value")
				}
			case naming.EnvAsyncSourceRetryCount:
				sourceRetryCount, err := strconv.Atoi(env.Value)
				if err != nil {
					return errors.Wrap(err, "failed to parse ASYNC_SOURCE_RETRY_COUNT")
				}
				if sourceRetryCount < 0 {
					return errors.New("ASYNC_SOURCE_RETRY_COUNT should be a positive value")
				}
			case naming.EnvAsyncSourceConnectRetry:
				connectRetry, err := strconv.Atoi(env.Value)
				if err != nil {
					return errors.Wrap(err, "failed to parse ASYNC_SOURCE_CONNECT_RETRY")
				}
				if connectRetry < 0 {
					return errors.New("ASYNC_SOURCE_CONNECT_RETRY should be a positive value")
				}
			}
		}
	}

	if cr.Spec.Proxy.HAProxy == nil {
		cr.Spec.Proxy.HAProxy = new(HAProxySpec)
	}

	if cr.Spec.PMM == nil {
		cr.Spec.PMM = new(PMMSpec)
	}

	if cr.Spec.Toolkit == nil {
		cr.Spec.Toolkit = new(ToolkitSpec)
	}

	if cr.Spec.Backup.PiTR.BinlogServer != nil {
		cr.Spec.Backup.PiTR.BinlogServer.SetDefaults()
	}

	if cr.Spec.Pause {
		cr.Spec.MySQL.Size = 0
		cr.Spec.Orchestrator.Size = 0
		cr.Spec.Proxy.Router.Size = 0
		cr.Spec.Proxy.HAProxy.Size = 0
		if cr.Spec.Backup.PiTR.BinlogServer != nil {
			cr.Spec.Backup.PiTR.BinlogServer.Size = 0
		}
	}

	if cr.Spec.SecretsName == "" {
		cr.Spec.SecretsName = cr.DefaultSecretName()
	}

	if cr.Spec.SSLSecretName == "" {
		cr.Spec.SSLSecretName = cr.DefaultSSLSecretName()
	}

	if cr.Spec.MySQL.VaultSecretName == "" {
		cr.Spec.MySQL.VaultSecretName = cr.Name + "-vault"
	}

	if cr.Spec.MySQL.Bootstrap.Mode == nil {
		cr.Spec.MySQL.Bootstrap.Mode = new(BootstrapModeAuto)
	}

	return nil
}

const (
	BinVolumeName = "bin"
	BinVolumePath = "/opt/percona"
)

// validateVolume validates and sets default values for a given VolumeSpec, ensuring it is properly defined.
func (v *VolumeSpec) validateVolume() (*VolumeSpec, error) {
	if v == nil {
		return nil, errors.New("volumeSpec provided is nil")
	}

	count := 0
	if v.EmptyDir != nil {
		count++
	}
	if v.HostPath != nil {
		count++
	}
	if v.PersistentVolumeClaim != nil {
		count++
	}

	if count == 0 {
		return nil, errors.New("volumeSpec must specify at least one volume source")
	}

	if count > 1 {
		return nil, errors.New("volumeSpec must specify at most one volume source — multiple sources set")
	}

	// if no PVC is defined, the following validations can be skipped.
	if v.PersistentVolumeClaim == nil {
		return v, nil
	}
	_, limits := v.PersistentVolumeClaim.Resources.Limits[corev1.ResourceStorage]
	_, requests := v.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage]
	if !(limits || requests) {
		return nil, errors.New("pvc's resources.limits[storage] or resources.requests[storage] should be specified")
	}

	defaultPVCSpec(v.PersistentVolumeClaim)

	return v, nil
}

// defaultPVCSpec sets default access mode for a PersistentVolumeClaimSpec if not already defined.
func defaultPVCSpec(pvc *corev1.PersistentVolumeClaimSpec) {
	if pvc == nil {
		return
	}

	if len(pvc.AccessModes) == 0 {
		pvc.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}
}

const AffinityTopologyKeyNone = "none"

var affinityValidTopologyKeys = map[string]struct{}{
	AffinityTopologyKeyNone:         {},
	"kubernetes.io/hostname":        {},
	"topology.kubernetes.io/zone":   {},
	"topology.kubernetes.io/region": {},
}

var defaultAffinityTopologyKey = "kubernetes.io/hostname"

// reconcileAffinityOpts ensures that the affinity is set to the valid values.
// - if the affinity doesn't set at all - set topology key to `defaultAffinityTopologyKey`
// - if topology key is set and the value not the one of `affinityValidTopologyKeys` - set to `defaultAffinityTopologyKey`
// - if topology key set to value of `AffinityTopologyKeyNone` - disable the affinity at all
// - if `Advanced` affinity is set - leave everything as it is and set topology key to nil (Advanced options has a higher priority)
func (p *PodSpec) reconcileAffinityOpts() {
	switch {
	case p.Affinity == nil:
		p.Affinity = &PodAffinity{
			TopologyKey: &defaultAffinityTopologyKey,
		}

	case p.Affinity.TopologyKey == nil:
		p.Affinity.TopologyKey = &defaultAffinityTopologyKey

	case p.Affinity.Advanced != nil:
		p.Affinity.TopologyKey = nil

	case p.Affinity != nil && p.Affinity.TopologyKey != nil:
		if _, ok := affinityValidTopologyKeys[*p.Affinity.TopologyKey]; !ok {
			p.Affinity.TopologyKey = &defaultAffinityTopologyKey
		}
	}
}

// GetAffinity derives an Affinity configuration based on the provided PodSpec's affinity settings and labels.
func (p *PodSpec) GetAffinity(selector map[string]string) *corev1.Affinity {
	if p.Affinity == nil {
		return nil
	}

	switch {
	case p.Affinity.Advanced != nil:
		return p.Affinity.Advanced
	case p.Affinity.TopologyKey != nil:
		if strings.ToLower(*p.Affinity.TopologyKey) == AffinityTopologyKeyNone {
			return nil
		}
		return &corev1.Affinity{
			PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
					{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: selector,
						},
						TopologyKey: *p.Affinity.TopologyKey,
					},
				},
			},
		}
	}

	return nil
}

func (p *PodSpec) GetTopologySpreadConstraints(selector map[string]string) []corev1.TopologySpreadConstraint {
	tscs := make([]corev1.TopologySpreadConstraint, 0)

	for _, tsc := range p.TopologySpreadConstraints {
		if tsc.LabelSelector == nil && tsc.MatchLabelKeys == nil {
			tsc.LabelSelector = &metav1.LabelSelector{
				MatchLabels: selector,
			}
		}
		tscs = append(tscs, tsc)
	}
	return tscs
}

// Labels returns a standardized set of labels for the PerconaServerMySQL custom resource.
func (cr *PerconaServerMySQL) Labels(name, component string) map[string]string {
	return naming.Labels(name, cr.Name, "percona-server", component)
}

// ClusterHint generates a unique identifier for the PerconaServerMySQL
// cluster using its name and namespace.
func (cr *PerconaServerMySQL) ClusterHint() string {
	return fmt.Sprintf("%s.%s", cr.Name, cr.Namespace)
}

// FNVHash computes a hash of the provided byte slice using the FNV-1a algorithm.
func FNVHash(p []byte) string {
	hash := fnv.New32()
	hash.Write(p)
	return fmt.Sprint(hash.Sum32())
}

// ClusterHash returns FNV hash of the CustomResource UID
func (cr *PerconaServerMySQL) ClusterHash() string {
	serverIDHash := FNVHash([]byte(string(cr.UID)))

	// We use only first 7 digits to give a space for pod number which is
	// appended to all server ids. If we don't do this, it can cause a
	// int32 overflow.
	// P.S max value is 4294967295
	if len(serverIDHash) > 7 {
		serverIDHash = serverIDHash[:7]
	}

	return serverIDHash
}

// InternalSecretName generates a name for the internal secret based on the PerconaServerMySQL name.
func (cr *PerconaServerMySQL) InternalSecretName() string {
	return "internal-" + cr.Name
}

// PMMEnabled checks if PMM is enabled and if the provided secret contains PMM-specific data.
func (cr *PerconaServerMySQL) PMMEnabled(secret *corev1.Secret) bool {
	if cr.Spec.PMM != nil && cr.Spec.PMM.Enabled && secret != nil && secret.Data != nil {
		return cr.Spec.PMM.HasSecret(secret)
	}
	return false
}

const (
	// LogCollectorContainerName is the name of the Fluent Bit sidecar.
	LogCollectorContainerName = "logs"

	// LogRotateContainerName is the name of the logrotate sidecar.
	LogRotateContainerName = "logrotate"
)

// LogCollectorSpec configures the log collector sidecars that tail, rotate and
// ship the on-disk logs of the cluster components.
type LogCollectorSpec struct {
	// Enabled turns the log collector on or off. When unset, it is off.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// +kubebuilder:validation:Required
	Image string `json:"image"`

	// +kubebuilder:validation:Enum={Always,Never,IfNotPresent}
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// Custom Fluent Bit configuration, merged into the log collector pipeline.
	// Must be in Fluent Bit's YAML configuration format (the classic ".conf"
	// format is not supported); this is what enables YAML-only features such as
	// pipeline processors (e.g. opentelemetry_envelope). Invalid configuration
	// is ignored by the collector at startup.
	// +optional
	Configuration string `json:"configuration,omitempty"`

	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// +optional
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`

	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// +optional
	ContainerSecurityContext *corev1.SecurityContext `json:"containerSecurityContext,omitempty"`

	// LivenessProbe sets the liveness probe for the fluent-bit log collector
	// container. When not set, the container has no liveness probe.
	// +optional
	LivenessProbe *corev1.Probe `json:"livenessProbe,omitempty"`

	// ReadinessProbe sets the readiness probe for the fluent-bit log collector
	// container. When not set, the container has no readiness probe.
	// +optional
	ReadinessProbe *corev1.Probe `json:"readinessProbe,omitempty"`

	// +optional
	VolumeMounts []corev1.VolumeMount `json:"volumeMounts,omitempty"`

	// +optional
	Volumes []corev1.Volume `json:"volumes,omitempty"`

	// +optional
	LogRotate *LogRotateSpec `json:"logRotate,omitempty"`
}

// LogRotateSpec configures the logrotate sidecar that rotates the on-disk logs.
type LogRotateSpec struct {
	// Configuration allows overriding the default logrotate configuration.
	// +optional
	Configuration string `json:"configuration,omitempty"`

	// ExtraConfig allows specifying logrotate configuration files in addition to
	// the main configuration file. This should be a reference to a ConfigMap in
	// the same namespace. Keys must contain the .conf extension to be processed
	// correctly.
	// +optional
	ExtraConfig corev1.LocalObjectReference `json:"extraConfig,omitempty"`

	// Schedule is the cron schedule on which logrotate runs.
	// +kubebuilder:default="0 0 * * *"
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// LivenessProbe sets the liveness probe for the logrotate container.
	// When not set, the container has no liveness probe.
	// +optional
	LivenessProbe *corev1.Probe `json:"livenessProbe,omitempty"`

	// ReadinessProbe sets the readiness probe for the logrotate container.
	// When not set, the container has no readiness probe.
	// +optional
	ReadinessProbe *corev1.Probe `json:"readinessProbe,omitempty"`
}

// LogCollectorEnabled reports whether the log collector sidecars should be
// wired into the cluster's pods.
func (cr *PerconaServerMySQL) LogCollectorEnabled() bool {
	return cr.CompareVersion("1.3.0") >= 0 &&
		cr.Spec.LogCollector != nil &&
		cr.Spec.LogCollector.Enabled != nil &&
		*cr.Spec.LogCollector.Enabled
}

// LogRotateExtraConfigMaps returns the names of the ConfigMaps the log collector
// references through logRotate.extraConfig.
func (cr *PerconaServerMySQL) LogRotateExtraConfigMaps() []string {
	if cr.Spec.LogCollector == nil || cr.Spec.LogCollector.LogRotate == nil ||
		cr.Spec.LogCollector.LogRotate.ExtraConfig.Name == "" {
		return nil
	}
	return []string{cr.Spec.LogCollector.LogRotate.ExtraConfig.Name}
}

// logCollectorConfigured reports whether the log collector sidecars end up in
// the pods. Unlike LogCollectorEnabled it tolerates an empty crVersion, since
// validation runs before the defaults are applied.
func (cr *PerconaServerMySQL) logCollectorConfigured() bool {
	// An empty crVersion is defaulted to the current version, so it reads as
	// new enough here (and CompareVersion panics on it).
	return (cr.Spec.CRVersion == "" || cr.CompareVersion("1.3.0") >= 0) &&
		cr.Spec.LogCollector != nil &&
		cr.Spec.LogCollector.Enabled != nil &&
		*cr.Spec.LogCollector.Enabled
}

// validateLogCollector rejects a log collector configuration the operator cannot
// turn into a valid pod: an unparsable logrotate schedule, or a user sidecar
// claiming one of the container names the log collector reserves.
func (cr *PerconaServerMySQL) validateLogCollector() error {
	if cr.Spec.LogCollector == nil {
		return nil
	}

	if lr := cr.Spec.LogCollector.LogRotate; lr != nil && lr.Schedule != "" {
		if strings.ContainsAny(lr.Schedule, "\n\r") {
			return errors.New("logcollector.logRotate.schedule can't contain newlines")
		}
		if _, err := cron.ParseStandard(lr.Schedule); err != nil {
			return errors.Wrap(err, "invalid logcollector.logRotate.schedule")
		}
	}

	if !cr.logCollectorConfigured() {
		return nil
	}

	for _, sidecar := range cr.Spec.MySQL.Sidecars {
		switch sidecar.Name {
		case LogCollectorContainerName, LogRotateContainerName:
			return errors.Errorf("mysql.sidecars can't use the container name %s, it's reserved by the log collector", sidecar.Name)
		}
	}

	return nil
}

const IndexFieldLogRotateExtraConfig = "psCluster.logRotateExtraConfig"

var LogRotateExtraConfigIndexerFunc client.IndexerFunc = func(obj client.Object) []string {
	cr, ok := obj.(*PerconaServerMySQL)
	if !ok {
		return nil
	}
	return cr.LogRotateExtraConfigMaps()
}

// HasSecret determines if the provided secret contains the necessary PMM server key.
func (pmm *PMMSpec) HasSecret(secret *corev1.Secret) bool {
	if secret.Data != nil {
		v, ok := secret.Data[string(UserPMMServerToken)]
		return ok && len(v) > 0
	}
	return false
}

// RouterEnabled checks if the router is enabled, considering the MySQL configuration.
func (cr *PerconaServerMySQL) RouterEnabled() bool {
	return cr.Spec.Proxy.Router != nil && cr.Spec.Proxy.Router.Enabled
}

// HAProxyEnabled verifies if HAProxy is enabled based on MySQL configuration and safety settings.
func (cr *PerconaServerMySQL) HAProxyEnabled() bool {
	return cr.Spec.Proxy.HAProxy != nil && cr.Spec.Proxy.HAProxy.Enabled
}

// PiTREnabled reports whether point-in-time recovery is fully configured:
// a backup spec exists, PiTR is enabled, and a binlog server is defined.
func (cr *PerconaServerMySQL) PiTREnabled() bool {
	return cr.Spec.Backup != nil &&
		cr.Spec.Backup.PiTR.Enabled &&
		cr.Spec.Backup.PiTR.BinlogServer != nil
}

// BinlogPurgeInProgress returns true if the binlog server is stopped
// (or being stopped) by the operator to purge binary logs. A purge waiting
// for a restore to finish is not in progress: the binlog server keeps running.
func (cr *PerconaServerMySQL) BinlogPurgeInProgress() bool {
	c := meta.FindStatusCondition(cr.Status.Conditions, ConditionBinlogPurgeInProgress)
	return c != nil && c.Status == metav1.ConditionTrue && c.Reason != BinlogPurgeReasonWaitingForRestore
}

// BinlogPurgeWaitingForRestore returns true if a requested purge waits for a restore to finish.
func (cr *PerconaServerMySQL) BinlogPurgeWaitingForRestore() bool {
	c := meta.FindStatusCondition(cr.Status.Conditions, ConditionBinlogPurgeInProgress)
	return c != nil && c.Status == metav1.ConditionTrue && c.Reason == BinlogPurgeReasonWaitingForRestore
}

func (cr *PerconaServerMySQL) AppliedClusterType() ClusterType {
	if cr.Status.ClusterType != "" {
		return cr.Status.ClusterType
	}

	return cr.Spec.MySQL.ClusterType
}

func (cr *PerconaServerMySQL) AppliedIsAsync() bool {
	return cr.AppliedClusterType() == ClusterTypeAsync
}

func (cr *PerconaServerMySQL) AppliedIsGR() bool {
	return cr.AppliedClusterType() == ClusterTypeGR
}

// MySQLPerPodLoadBalancer reports whether every MySQL pod gets its own LoadBalancer Service.
func (cr *PerconaServerMySQL) MySQLPerPodLoadBalancer() bool {
	return cr.Spec.MySQL.Expose.Enabled && cr.Spec.MySQL.Expose.Type == corev1.ServiceTypeLoadBalancer
}

// AdvertisesExternalAddress reports whether MySQL members announce their
// per-pod LoadBalancer address as report_host.
func (cr *PerconaServerMySQL) AdvertisesExternalAddress() bool {
	return cr.AppliedIsGR() && cr.MySQLPerPodLoadBalancer() && cr.Spec.MySQL.Expose.AdvertiseExternalAddress
}

func (cr *PerconaServerMySQL) BackupEnabled() bool {
	return cr.Spec.Backup != nil && cr.Spec.Backup.Enabled
}

// OrchestratorEnabled reports whether Orchestrator should be running for this cluster.
func (cr *PerconaServerMySQL) OrchestratorEnabled() bool {
	if cr.AppliedIsGR() {
		return false
	}

	if cr.MySQLSpec().IsGR() && meta.IsStatusConditionTrue(cr.Status.Conditions, ConditionClusterTypeSwitchInProgress) {
		return false
	}

	if cr.AppliedIsAsync() && !cr.Spec.Unsafe.Orchestrator {
		return true
	}

	return cr.Spec.Orchestrator.Enabled
}

var NonAlphaNumeric = regexp.MustCompile("[^a-zA-Z0-9_]+")

// Generates a cluster name by sanitizing the PerconaServerMySQL name.
func (cr *PerconaServerMySQL) InnoDBClusterName() string {
	return NonAlphaNumeric.ReplaceAllString(cr.Name, "")
}

func (cr *PerconaServerMySQL) PVCResizeInProgress() bool {
	_, ok := cr.Annotations[string(naming.AnnotationPVCResizeInProgress)]
	return ok
}

// Registers PerconaServerMySQL types with the SchemeBuilder.
func init() {
	SchemeBuilder.Register(&PerconaServerMySQL{}, &PerconaServerMySQLList{})
}

// SmartUpdateStatefulSetStrategyType
const SmartUpdateStatefulSetStrategyType appsv1.StatefulSetUpdateStrategyType = "SmartUpdate"

type UpgradeOptions struct {
	VersionServiceEndpoint string `json:"versionServiceEndpoint,omitempty"`
	Apply                  string `json:"apply,omitempty"`
}

const (
	UpgradeStrategyDisabled    = "disabled"
	UpgradeStrategyNever       = "never"
	UpgradeStrategyRecommended = "recommended"
)

func (s *BackupStorageSpec) Equals(other *BackupStorageSpec) bool {
	if s == nil || other == nil {
		return false
	}
	if s.Type != other.Type {
		return false
	}

	switch s.Type {
	case BackupStorageS3:
		return s.S3.equals(other.S3)
	case BackupStorageGCS:
		return s.GCS.equals(other.GCS)
	case BackupStorageAzure:
		return s.Azure.equals(other.Azure)
	default:
		return false
	}
}

func (s *BackupStorageS3Spec) equals(other *BackupStorageS3Spec) bool {
	if s == nil || other == nil {
		return s == other
	}
	if s.Bucket != other.Bucket {
		return false
	}
	if s.Prefix != other.Prefix {
		return false
	}
	if s.Region != other.Region {
		return false
	}
	if s.EndpointURL != other.EndpointURL {
		return false
	}
	if (s.CABundle == nil) != (other.CABundle == nil) {
		return false
	}
	if s.CABundle != nil && *s.CABundle != *other.CABundle {
		return false
	}
	return true
}

func (s *BackupStorageGCSSpec) equals(other *BackupStorageGCSSpec) bool {
	if s.Bucket != other.Bucket {
		return false
	}
	if s.Prefix != other.Prefix {
		return false
	}
	if s.EndpointURL != other.EndpointURL {
		return false
	}
	if s.StorageClass != other.StorageClass {
		return false
	}
	return true
}

func (s *BackupStorageAzureSpec) equals(other *BackupStorageAzureSpec) bool {
	if s.ContainerName != other.ContainerName {
		return false
	}
	if s.Prefix != other.Prefix {
		return false
	}
	if s.EndpointURL != other.EndpointURL {
		return false
	}
	if s.StorageClass != other.StorageClass {
		return false
	}
	return true
}

func (cr *PerconaServerMySQL) BootstrapMode() BootstrapMode {
	if cr.Spec.MySQL.Bootstrap.Mode == nil {
		return BootstrapModeAuto
	}
	return *cr.Spec.MySQL.Bootstrap.Mode
}

func (cr *PerconaServerMySQL) IsAwaitingExternalBootstrap() bool {
	return cr.BootstrapMode() == BootstrapModeManual && meta.IsStatusConditionTrue(cr.Status.Conditions, ConditionAwaitingExternalBootstrap)
}
