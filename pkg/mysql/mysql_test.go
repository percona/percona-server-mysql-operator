package mysql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/logcollector"
	"github.com/percona/percona-server-mysql-operator/pkg/logcollector/logrotate"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
	"github.com/percona/percona-server-mysql-operator/pkg/version"
)

func TestBackupSidecarS3CABundle(t *testing.T) {
	cr := readDefaultCluster(t, "cluster", "ns")
	cr.Spec.CRVersion = "1.3.0"
	cr.Spec.Backup.Storages = map[string]*apiv1.BackupStorageSpec{
		"z-last": {
			Type: apiv1.BackupStorageS3,
			S3:   &apiv1.BackupStorageS3Spec{CABundle: &apiv1.CABundleSecretSelector{Name: "shared", Key: "second.crt"}},
		},
		"a-default": {
			Type: apiv1.BackupStorageS3,
			S3:   &apiv1.BackupStorageS3Spec{CABundle: &apiv1.CABundleSecretSelector{Name: "private-ca", Key: apiv1.DefaultCABundleKey}},
		},
		"b-duplicate": {
			Type: apiv1.BackupStorageS3,
			S3:   &apiv1.BackupStorageS3Spec{CABundle: &apiv1.CABundleSecretSelector{Name: "private-ca", Key: apiv1.DefaultCABundleKey}},
		},
		"c-shared-first": {
			Type: apiv1.BackupStorageS3,
			S3:   &apiv1.BackupStorageS3Spec{CABundle: &apiv1.CABundleSecretSelector{Name: "shared", Key: "first.crt"}},
		},
		"ignored-gcs": {Type: apiv1.BackupStorageGCS},
	}
	sts := StatefulSet(cr, "init-image", "", "", "", &corev1.Secret{})

	var sidecar corev1.Container
	for _, container := range sts.Spec.Template.Spec.Containers {
		if container.Name == "xtrabackup" {
			sidecar = container
		}
	}
	assert.Equal(t, []string{"/opt/percona/sidecar"}, sidecar.Command)
	assert.Empty(t, sidecar.Args)
	for _, env := range sidecar.Env {
		assert.NotEqual(t, naming.EnvSSLCertFile, env.Name)
	}
	assert.Contains(t, sidecar.VolumeMounts, corev1.VolumeMount{Name: naming.S3CertsInputVolumeName, MountPath: naming.S3CertsInputMountPath, ReadOnly: true})
	assert.Len(t, sts.Spec.Template.Spec.InitContainers, 1)
	caVolumes := s3CABundleVolumes(sts.Spec.Template.Spec.Volumes)
	require.Len(t, caVolumes, 1)
	require.NotNil(t, caVolumes[0].Projected)
	require.Len(t, caVolumes[0].Projected.Sources, 3)
	assert.Equal(t, "private-ca", caVolumes[0].Projected.Sources[0].Secret.Name)
	assert.Equal(t, apiv1.DefaultCABundleKey, caVolumes[0].Projected.Sources[0].Secret.Items[0].Key)
	assert.Equal(t, "first.crt", caVolumes[0].Projected.Sources[1].Secret.Items[0].Key)
	assert.Equal(t, "second.crt", caVolumes[0].Projected.Sources[2].Secret.Items[0].Key)
}

func s3CABundleVolumes(volumes []corev1.Volume) []corev1.Volume {
	result := make([]corev1.Volume, 0, 2)
	for _, volume := range volumes {
		if volume.Name == naming.S3CertsInputVolumeName || volume.Name == naming.S3CertsVolumeName {
			result = append(result, volume)
		}
	}
	return result
}

func TestStatefulSet(t *testing.T) {
	const ns = "mysql-ns"

	const initImage = "init-image"
	const configHash = "config-hash"
	const tlsHash = "config-hash"

	secret := &corev1.Secret{
		Name:       "some-secret",
		Namespace:  ns,
		StringData: map[string]string{},
	}

	cr := readDefaultCluster(t, "cluster", ns)
	cr.Spec.CRVersion = version.Version()
	if err := cr.CheckNSetDefaults(t.Context(), &platform.ServerVersion{
		Platform: platform.Kubernetes,
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("object meta", func(t *testing.T) {
		cluster := cr.DeepCopy()

		sts := StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)

		assert.NotNil(t, sts)
		assert.Equal(t, "cluster-mysql", sts.Name)
		assert.Equal(t, "mysql-ns", sts.Namespace)
		labels := map[string]string{
			"app.kubernetes.io/name":       "mysql",
			"app.kubernetes.io/part-of":    "percona-server",
			"app.kubernetes.io/instance":   "cluster",
			"app.kubernetes.io/managed-by": "percona-server-mysql-operator",
			"app.kubernetes.io/component":  "database",
		}
		assert.Equal(t, labels, sts.Labels)
	})

	t.Run("defaults", func(t *testing.T) {
		cluster := cr.DeepCopy()

		sts := StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)

		assert.Equal(t, int32(3), *sts.Spec.Replicas)
		initContainers := sts.Spec.Template.Spec.InitContainers
		assert.Len(t, initContainers, 1)
		assert.Equal(t, initImage, initContainers[0].Image)

		assert.Equal(t, map[string]string{
			"percona.com/last-applied-tls":   tlsHash,
			"percona.com/configuration-hash": configHash,
		}, sts.Spec.Template.Annotations)
	})

	t.Run("termination grace period seconds", func(t *testing.T) {
		cluster := cr.DeepCopy()

		cluster.Spec.MySQL.TerminationGracePeriodSeconds = nil
		sts := StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Equal(t, int64(600), *sts.Spec.Template.Spec.TerminationGracePeriodSeconds)

		cluster.Spec.MySQL.TerminationGracePeriodSeconds = new(int64(30))

		sts = StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Equal(t, int64(30), *sts.Spec.Template.Spec.TerminationGracePeriodSeconds)
	})

	t.Run("image pull secrets", func(t *testing.T) {
		cluster := cr.DeepCopy()

		sts := StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Equal(t, []corev1.LocalObjectReference(nil), sts.Spec.Template.Spec.ImagePullSecrets)

		imagePullSecrets := []corev1.LocalObjectReference{
			{
				Name: "secret-1",
			},
			{
				Name: "secret-2",
			},
		}
		cluster.Spec.MySQL.ImagePullSecrets = imagePullSecrets

		sts = StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Equal(t, imagePullSecrets, sts.Spec.Template.Spec.ImagePullSecrets)
	})

	t.Run("runtime class name", func(t *testing.T) {
		cluster := cr.DeepCopy()
		sts := StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Empty(t, sts.Spec.Template.Spec.RuntimeClassName)

		const runtimeClassName = "runtimeClassName"
		cluster.Spec.MySQL.RuntimeClassName = ptr.To(runtimeClassName)

		sts = StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Equal(t, runtimeClassName, *sts.Spec.Template.Spec.RuntimeClassName)
	})

	t.Run("service account name", func(t *testing.T) {
		cluster := cr.DeepCopy()
		sts := StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Empty(t, sts.Spec.Template.Spec.ServiceAccountName)

		const serviceAccountName = "service"
		cluster.Spec.MySQL.ServiceAccountName = serviceAccountName

		sts = StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Equal(t, serviceAccountName, sts.Spec.Template.Spec.ServiceAccountName)
	})

	t.Run("tolerations", func(t *testing.T) {
		cluster := cr.DeepCopy()
		sts := StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Equal(t, []corev1.Toleration(nil), sts.Spec.Template.Spec.Tolerations)

		tolerations := []corev1.Toleration{
			{
				Key:               "node.alpha.kubernetes.io/unreachable",
				Operator:          "Exists",
				Value:             "value",
				Effect:            "NoExecute",
				TolerationSeconds: new(int64(1001)),
			},
		}
		cluster.Spec.MySQL.Tolerations = tolerations

		sts = StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Equal(t, tolerations, sts.Spec.Template.Spec.Tolerations)
	})

	t.Run("annotations", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cluster.Spec.MySQL.Annotations = map[string]string{
			"mysql-annotation": "mysql-annotation",
		}
		sts := StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		assert.Equal(t, "mysql-annotation", sts.Annotations["mysql-annotation"])
		assert.Equal(t, "mysql-annotation", sts.Spec.Template.Annotations["mysql-annotation"])
	})

	t.Run("env variables", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cluster.Spec.Backup = &apiv1.BackupSpec{
			Enabled: true,
		}
		sts := StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)

		envs := sts.Spec.Template.Spec.Containers[0].Env
		assert.Contains(t, envs, corev1.EnvVar{
			Name:  naming.EnvBackupsEnabled,
			Value: "true",
		})

		// backups disabled
		cluster.Spec.Backup.Enabled = false
		sts = StatefulSet(cluster, initImage, configHash, tlsHash, "", secret)
		envs = sts.Spec.Template.Spec.Containers[0].Env
		assert.Contains(t, envs, corev1.EnvVar{
			Name:  naming.EnvBackupsEnabled,
			Value: "false",
		})
	})
}

func TestHeartbeatCloneTimeoutEnvGate(t *testing.T) {
	// Before 1.3.0 the sidecar honored CLONE_TIMEOUT_SECONDS; from 1.3.0 it waits
	// without a timeout and the env is dropped. Older clusters must keep it so an
	// operator-only upgrade does not change their pod template.
	find := func(c corev1.Container, name string) (string, bool) {
		for _, e := range c.Env {
			if e.Name == name {
				return e.Value, true
			}
		}
		return "", false
	}

	t.Run("present before 1.3.0", func(t *testing.T) {
		cr := &apiv1.PerconaServerMySQL{}
		cr.Spec.CRVersion = "1.2.0"
		cr.Spec.Toolkit = &apiv1.ToolkitSpec{}
		v, ok := find(heartbeatContainer(cr), "CLONE_TIMEOUT_SECONDS")
		assert.True(t, ok, "CLONE_TIMEOUT_SECONDS must stay for crVersion < 1.3.0")
		assert.Equal(t, "3600", v)
	})

	t.Run("dropped from 1.3.0", func(t *testing.T) {
		cr := &apiv1.PerconaServerMySQL{}
		cr.Spec.CRVersion = "1.3.0"
		cr.Spec.Toolkit = &apiv1.ToolkitSpec{}
		_, ok := find(heartbeatContainer(cr), "CLONE_TIMEOUT_SECONDS")
		assert.False(t, ok, "CLONE_TIMEOUT_SECONDS must be dropped for crVersion >= 1.3.0")
	})
}

func TestCloneStallWatchdogGate(t *testing.T) {
	const ns = "mysql-ns"
	secret := &corev1.Secret{
		Name: "some-secret", Namespace: ns,
		StringData: map[string]string{},
	}

	// A defaulted cluster (defaults run at the current crVersion), then override
	// crVersion to exercise the gate.
	defaulted := func(t *testing.T, crVersion string) *apiv1.PerconaServerMySQL {
		t.Helper()
		cr := readDefaultCluster(t, "cluster", ns)
		cr.Spec.CRVersion = crVersion
		if err := cr.CheckNSetDefaults(t.Context(), &platform.ServerVersion{
			Platform: platform.Kubernetes,
		}); err != nil {
			t.Fatal(err)
		}
		return cr
	}

	// all values set for name in the mysql container env; more than one means a
	// duplicate env entry was emitted
	mysqldEnv := func(t *testing.T, cr *apiv1.PerconaServerMySQL, name string) []string {
		t.Helper()
		sts := StatefulSet(cr, "init-image", "cfg", "tls", "", secret)
		for _, c := range sts.Spec.Template.Spec.Containers {
			if c.Name != AppName {
				continue
			}
			var vals []string
			for _, e := range c.Env {
				if e.Name == name {
					vals = append(vals, e.Value)
				}
			}
			return vals
		}
		t.Fatal("mysql container not found")
		return nil
	}

	t.Run("clone stall env set once (=900) from 1.3.0", func(t *testing.T) {
		assert.Equal(t, []string{"900"}, mysqldEnv(t, defaulted(t, "1.3.0"), naming.EnvBootstrapCloneStallTimeout))
	})

	t.Run("clone stall env absent before 1.3.0", func(t *testing.T) {
		assert.Empty(t, mysqldEnv(t, defaulted(t, "1.2.0"), naming.EnvBootstrapCloneStallTimeout))
	})

	t.Run("user override wins without duplication", func(t *testing.T) {
		cr := defaulted(t, "1.3.0")
		cr.Spec.MySQL.Env = append(cr.Spec.MySQL.Env, corev1.EnvVar{
			Name:  naming.EnvBootstrapCloneStallTimeout,
			Value: "300",
		})
		assert.Equal(t, []string{"300"}, mysqldEnv(t, cr, naming.EnvBootstrapCloneStallTimeout))
	})

	t.Run("startup probe backstop raised from 1.3.0", func(t *testing.T) {
		assert.Equal(t, int32(7*24*60*60), defaulted(t, "1.3.0").Spec.MySQL.StartupProbe.TimeoutSeconds)
	})

	t.Run("startup probe backstop stays 12h before 1.3.0", func(t *testing.T) {
		assert.Equal(t, int32(12*60*60), defaulted(t, "1.2.0").Spec.MySQL.StartupProbe.TimeoutSeconds)
	})
}

func TestStatefulsetVolumes(t *testing.T) {
	configHash := "123abc"
	tlsHash := "123abc"
	initImage := "percona/init:latest"

	expectedAnnotations := map[string]string{
		string(naming.AnnotationTLSHash):    tlsHash,
		string(naming.AnnotationConfigHash): configHash,
	}

	expectedPVCs := []corev1.PersistentVolumeClaim{
		{
			Name: "datadir",
			Spec: corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						"storage": resource.MustParse("1Gi"),
					},
				},
			},
		},
	}

	tests := map[string]struct {
		mysqlSpec           apiv1.MySQLSpec
		expectedStatefulSet appsv1.StatefulSet
	}{
		"pvc configured": {
			mysqlSpec: apiv1.MySQLSpec{
				VolumeSpec: &apiv1.VolumeSpec{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
						Resources: corev1.VolumeResourceRequirements{
							Requests: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceStorage: resource.MustParse("1Gi"),
							},
						},
					},
				},
				PodSpec: apiv1.PodSpec{
					Size:                          3,
					TerminationGracePeriodSeconds: new(int64(30)),
				},
			},
			expectedStatefulSet: appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ps-cluster1-mysql",
					Namespace: "test-ns",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(3)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: expectedAnnotations,
						},
						Spec: corev1.PodSpec{
							InitContainers: []corev1.Container{
								{
									Image: initImage,
								},
							},
							TerminationGracePeriodSeconds: new(int64(30)),
							Volumes:                       expectedVolumes(),
						},
					},
					VolumeClaimTemplates: expectedPVCs,
					ServiceName:          "ps-cluster1-mysql",
				},
			},
		},
		"host path configured": {
			mysqlSpec: apiv1.MySQLSpec{
				VolumeSpec: &apiv1.VolumeSpec{
					HostPath: &corev1.HostPathVolumeSource{},
				},
				PodSpec: apiv1.PodSpec{
					Size:                          3,
					TerminationGracePeriodSeconds: new(int64(30)),
				},
			},
			expectedStatefulSet: appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ps-cluster1-mysql",
					Namespace: "test-ns",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(3)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: expectedAnnotations,
						},
						Spec: corev1.PodSpec{
							InitContainers: []corev1.Container{
								{
									Image: initImage,
								},
							},
							TerminationGracePeriodSeconds: new(int64(30)),
							Volumes: append(expectedVolumes(),
								corev1.Volume{
									Name:     "datadir",
									HostPath: &corev1.HostPathVolumeSource{},
								},
							),
						},
					},
					ServiceName: "ps-cluster1-mysql",
				},
			},
		},
		"empty dir configured": {
			mysqlSpec: apiv1.MySQLSpec{
				VolumeSpec: &apiv1.VolumeSpec{
					EmptyDir: &corev1.EmptyDirVolumeSource{},
				},
				PodSpec: apiv1.PodSpec{
					Size:                          3,
					TerminationGracePeriodSeconds: new(int64(30)),
				},
			},
			expectedStatefulSet: appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ps-cluster1-mysql",
					Namespace: "test-ns",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(3)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: expectedAnnotations,
						},
						Spec: corev1.PodSpec{
							InitContainers: []corev1.Container{
								{
									Image: initImage,
								},
							},
							TerminationGracePeriodSeconds: new(int64(30)),
							Volumes: append(expectedVolumes(),
								corev1.Volume{
									Name:     "datadir",
									EmptyDir: &corev1.EmptyDirVolumeSource{},
								},
							),
						},
					},
					ServiceName: "ps-cluster1-mysql",
				},
			},
		},
		"both entry dir and host path provided - only host path is actually configured due to higher priority": {
			mysqlSpec: apiv1.MySQLSpec{
				VolumeSpec: &apiv1.VolumeSpec{
					EmptyDir: &corev1.EmptyDirVolumeSource{},
					HostPath: &corev1.HostPathVolumeSource{},
				},
				PodSpec: apiv1.PodSpec{
					Size:                          3,
					TerminationGracePeriodSeconds: new(int64(30)),
				},
			},
			expectedStatefulSet: appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ps-cluster1-mysql",
					Namespace: "test-ns",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(3)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: expectedAnnotations,
						},
						Spec: corev1.PodSpec{
							InitContainers: []corev1.Container{
								{
									Image: initImage,
								},
							},
							TerminationGracePeriodSeconds: new(int64(30)),
							Volumes: append(expectedVolumes(),
								corev1.Volume{
									Name:     "datadir",
									HostPath: &corev1.HostPathVolumeSource{},
								},
							),
						},
					},
					ServiceName: "ps-cluster1-mysql",
				},
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &apiv1.PerconaServerMySQL{
				Name:      "ps-cluster1",
				Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					CRVersion: version.Version(),
					MySQL:     tt.mysqlSpec,
				},
			}

			sts := StatefulSet(cr, initImage, configHash, tlsHash, "", nil)

			assert.NotNil(t, sts)
			assert.Equal(t, tt.expectedStatefulSet.Name, sts.Name)
			assert.Equal(t, tt.expectedStatefulSet.Namespace, sts.Namespace)
			assert.Equal(t, tt.expectedStatefulSet.Spec.Replicas, sts.Spec.Replicas)

			assert.Equal(t, tt.expectedStatefulSet.Spec.Template.Annotations, sts.Spec.Template.Annotations)

			assert.Equal(t, tt.expectedStatefulSet.Spec.ServiceName, sts.Spec.ServiceName)

			assert.Equal(t, tt.expectedStatefulSet.Spec.Template.Spec.Volumes, sts.Spec.Template.Spec.Volumes)

			initContainers := sts.Spec.Template.Spec.InitContainers
			assert.Len(t, initContainers, 1)
			assert.Equal(t, initImage, initContainers[0].Image)

			assert.Equal(t, tt.expectedStatefulSet.Spec.Template.Spec.TerminationGracePeriodSeconds, sts.Spec.Template.Spec.TerminationGracePeriodSeconds)

			assert.Equal(t, tt.expectedStatefulSet.Spec.VolumeClaimTemplates, sts.Spec.VolumeClaimTemplates)
		})
	}
}

func expectedVolumes() []corev1.Volume {
	return []corev1.Volume{
		{
			Name:     "bin",
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
		{
			Name:     "mysqlsh",
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
		{
			Name: "users",
			Secret: &corev1.SecretVolumeSource{
				SecretName: "internal-ps-cluster1",
			},
		},
		{
			Name: "tls",
			Secret: &corev1.SecretVolumeSource{
				SecretName: "",
			},
		},
		{
			Name: "config",
			Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{
					{
						ConfigMap: &corev1.ConfigMapProjection{
							Name: "ps-cluster1-mysql",
							Items: []corev1.KeyToPath{
								{
									Key:  "my.cnf",
									Path: "my-config.cnf",
								},
							},
							Optional: new(true),
						},
					},
					{
						ConfigMap: &corev1.ConfigMapProjection{
							Name: "auto-ps-cluster1-mysql",
							Items: []corev1.KeyToPath{
								{
									Key:  "my.cnf",
									Path: "auto-config.cnf",
								},
							},
							Optional: new(true),
						},
					},
					{
						Secret: &corev1.SecretProjection{
							Name: "ps-cluster1-mysql",
							Items: []corev1.KeyToPath{
								{
									Key:  "my.cnf",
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
			Name:     "backup-logs",
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
		{
			Name:     backupTmpVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
		{
			Name: "vault-keyring-secret",
			Secret: &corev1.SecretVolumeSource{
				SecretName: "",
				Optional:   new(true),
			},
		},
		{
			Name: "backup-encryption-keys",
			Secret: &corev1.SecretVolumeSource{
				SecretName: "internal-encryption-keys-ps-cluster1",
				Optional:   new(true),
			},
		},
	}
}

func TestPrimaryService_GroupReplication(t *testing.T) {
	cr := &apiv1.PerconaServerMySQL{
		Name:      "test-cluster",
		Namespace: "test-namespace",
		Spec: apiv1.PerconaServerMySQLSpec{
			CRVersion: version.Version(),
			MySQL: apiv1.MySQLSpec{
				ClusterType: apiv1.ClusterTypeGR,
				ExposePrimary: apiv1.ServiceExposeTogglable{
					Enabled: true,
					ServiceExpose: apiv1.ServiceExpose{
						Type: corev1.ServiceTypeLoadBalancer,
						Labels: map[string]string{
							"custom-label": "custom-value",
						},
						Annotations: map[string]string{
							"custom-annotation": "custom-annotation-value",
						},
						LoadBalancerSourceRanges:      []string{"10.0.0.0/8"},
						AllocateLoadBalancerNodePorts: new(false),
					},
				},
			},
		},
	}

	tests := map[string]struct {
		serviceType                 corev1.ServiceType
		expectLoadBalancer          bool
		expectExternalTrafficPolicy bool
	}{
		"LoadBalancer service for GR": {
			serviceType:                 corev1.ServiceTypeLoadBalancer,
			expectLoadBalancer:          true,
			expectExternalTrafficPolicy: true,
		},
		"NodePort service for GR": {
			serviceType:                 corev1.ServiceTypeNodePort,
			expectLoadBalancer:          false,
			expectExternalTrafficPolicy: true,
		},
		"ClusterIP service for GR": {
			serviceType:                 corev1.ServiceTypeClusterIP,
			expectLoadBalancer:          false,
			expectExternalTrafficPolicy: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr.Spec.MySQL.ExposePrimary.Type = tt.serviceType

			service := PrimaryService(cr)

			assert.Equal(t, "v1", service.APIVersion)
			assert.Equal(t, "Service", service.Kind)
			assert.Equal(t, "test-cluster-mysql-primary", service.Name)
			assert.Equal(t, "test-namespace", service.Namespace)

			assert.Equal(t, tt.serviceType, service.Spec.Type)

			expectedLabels := MatchLabels(cr)
			expectedLabels["custom-label"] = "custom-value"
			assert.Equal(t, expectedLabels, service.Labels)

			expectedSelector := MatchLabels(cr)
			expectedSelector[naming.LabelMySQLPrimary] = "true"
			assert.Equal(t, expectedSelector, service.Spec.Selector)

			assert.Equal(t, cr.Spec.MySQL.ExposePrimary.Annotations, service.Annotations)

			if tt.expectLoadBalancer {
				assert.Equal(t, cr.Spec.MySQL.ExposePrimary.LoadBalancerSourceRanges, service.Spec.LoadBalancerSourceRanges)
				assert.Equal(t, cr.Spec.MySQL.ExposePrimary.AllocateLoadBalancerNodePorts, service.Spec.AllocateLoadBalancerNodePorts)
			} else {
				assert.Empty(t, service.Spec.LoadBalancerSourceRanges)
				assert.Nil(t, service.Spec.AllocateLoadBalancerNodePorts)
			}

			if tt.expectExternalTrafficPolicy {
				assert.Equal(t, cr.Spec.MySQL.ExposePrimary.ExternalTrafficPolicy, service.Spec.ExternalTrafficPolicy)
			} else {
				assert.Empty(t, service.Spec.ExternalTrafficPolicy)
			}

			assert.Equal(t, cr.Spec.MySQL.ExposePrimary.InternalTrafficPolicy, service.Spec.InternalTrafficPolicy)
		})
	}
}

func TestPodService(t *testing.T) {
	podName := "test-pod"

	cr := &apiv1.PerconaServerMySQL{
		Name:      "test-cluster",
		Namespace: "test-namespace",
		Spec: apiv1.PerconaServerMySQLSpec{
			CRVersion: version.Version(),
			MySQL: apiv1.MySQLSpec{
				ClusterType: apiv1.ClusterTypeGR,
				Expose: apiv1.MySQLExpose{
					ServiceExposeTogglable: apiv1.ServiceExposeTogglable{
						Enabled: true,
						ServiceExpose: apiv1.ServiceExpose{
							Type: corev1.ServiceTypeLoadBalancer,
							Labels: map[string]string{
								"custom-label": "custom-value",
							},
							Annotations: map[string]string{
								"custom-annotation": "custom-annotation-value",
							},
							LoadBalancerSourceRanges:      []string{"10.0.0.0/8"},
							AllocateLoadBalancerNodePorts: new(false),
						},
					},
				},
			},
		},
	}

	tests := map[string]struct {
		serviceType                 corev1.ServiceType
		advertiseExternalAddress    bool
		expectLoadBalancer          bool
		expectExternalTrafficPolicy bool
		expectPublishNotReady       bool
	}{
		"LoadBalancer service for GR": {
			serviceType:                 corev1.ServiceTypeLoadBalancer,
			expectLoadBalancer:          true,
			expectExternalTrafficPolicy: true,
		},
		// The Service address is the member's report_host, which MySQL Shell
		// connects to while the pod is still bootstrapping (not ready).
		"LoadBalancer service for GR advertising its external address": {
			serviceType:                 corev1.ServiceTypeLoadBalancer,
			advertiseExternalAddress:    true,
			expectLoadBalancer:          true,
			expectExternalTrafficPolicy: true,
			expectPublishNotReady:       true,
		},
		"NodePort service for GR": {
			serviceType:                 corev1.ServiceTypeNodePort,
			expectLoadBalancer:          false,
			expectExternalTrafficPolicy: true,
		},
		"ClusterIP service for GR": {
			serviceType:                 corev1.ServiceTypeClusterIP,
			expectLoadBalancer:          false,
			expectExternalTrafficPolicy: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr.Spec.MySQL.Expose.Type = tt.serviceType
			cr.Spec.MySQL.Expose.AdvertiseExternalAddress = tt.advertiseExternalAddress

			service := PodService(cr, tt.serviceType, podName)

			assert.Equal(t, "v1", service.APIVersion)
			assert.Equal(t, "Service", service.Kind)
			assert.Equal(t, podName, service.Name)
			assert.Equal(t, "test-namespace", service.Namespace)

			assert.Equal(t, tt.serviceType, service.Spec.Type)

			expectedLabels := MatchLabels(cr)
			expectedLabels["custom-label"] = "custom-value"
			expectedLabels[naming.LabelExposed] = "true"
			assert.Equal(t, expectedLabels, service.Labels)

			expectedSelector := MatchLabels(cr)
			expectedSelector["statefulset.kubernetes.io/pod-name"] = podName
			assert.Equal(t, expectedSelector, service.Spec.Selector)

			assert.Equal(t, cr.Spec.MySQL.Expose.Annotations, service.Annotations)

			if tt.expectLoadBalancer {
				assert.Equal(t, cr.Spec.MySQL.Expose.LoadBalancerSourceRanges, service.Spec.LoadBalancerSourceRanges)
				assert.Equal(t, cr.Spec.MySQL.Expose.AllocateLoadBalancerNodePorts, service.Spec.AllocateLoadBalancerNodePorts)
			} else {
				assert.Empty(t, service.Spec.LoadBalancerSourceRanges)
				assert.Nil(t, service.Spec.AllocateLoadBalancerNodePorts)
			}

			if tt.expectExternalTrafficPolicy {
				assert.Equal(t, cr.Spec.MySQL.Expose.ExternalTrafficPolicy, service.Spec.ExternalTrafficPolicy)
			} else {
				assert.Empty(t, service.Spec.ExternalTrafficPolicy)
			}

			assert.Equal(t, cr.Spec.MySQL.Expose.InternalTrafficPolicy, service.Spec.InternalTrafficPolicy)
			assert.Equal(t, tt.expectPublishNotReady, service.Spec.PublishNotReadyAddresses)
		})
	}
}

func TestPrimaryServiceName(t *testing.T) {
	cr := &apiv1.PerconaServerMySQL{
		Name: "my-cluster",
	}
	serviceName := PrimaryServiceName(cr)
	assert.Equal(t, "my-cluster-mysql-primary", serviceName)
}

func TestInternalPrimaryService(t *testing.T) {
	for _, clusterType := range []apiv1.ClusterType{apiv1.ClusterTypeAsync, apiv1.ClusterTypeGR} {
		t.Run(string(clusterType), func(t *testing.T) {
			cr := &apiv1.PerconaServerMySQL{
				Name:      "my-cluster",
				Namespace: "test-namespace",
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{ClusterType: clusterType},
				},
			}

			svc := InternalPrimaryService(cr)
			assert.Equal(t, "my-cluster-primary-internal", svc.Name)
			assert.Equal(t, "None", svc.Spec.ClusterIP)
			assert.True(t, svc.Spec.PublishNotReadyAddresses)
			assert.Equal(t, "true", svc.Spec.Selector[naming.LabelMySQLPrimary])
		})
	}
}

func TestBackupVolumeMounts(t *testing.T) {
	cr := &apiv1.PerconaServerMySQL{
		Name:      "ps-cluster1",
		Namespace: "test-ns",
		Spec: apiv1.PerconaServerMySQLSpec{
			CRVersion: version.Version(),
		},
	}

	expected := []corev1.VolumeMount{
		{Name: apiv1.BinVolumeName, MountPath: apiv1.BinVolumePath},
		{Name: DataVolumeName, MountPath: DataMountPath},
		{Name: credsVolumeName, MountPath: naming.CredsMountPath},
		{Name: "backup-logs", MountPath: BackupLogDir},
		{Name: backupTmpVolumeName, MountPath: backupTmpMountPath},
		{Name: vaultSecretVolumeName, MountPath: vaultSecretMountPath},
		{Name: configVolumeName, MountPath: configMountPath},
		{Name: "backup-encryption-keys", MountPath: "/etc/mysql/encryption-keys"},
	}

	mounts := backupVolumeMounts(cr)

	assert.Equal(t, expected, mounts)
}

func TestStatefulSetLogCollector(t *testing.T) {
	newCR := func(t *testing.T, update ...func(cr *apiv1.PerconaServerMySQL)) *apiv1.PerconaServerMySQL {
		t.Helper()

		cr := readDefaultCluster(t, "cluster", "ns")
		cr.Spec.CRVersion = "1.3.0"
		cr.Spec.LogCollector = &apiv1.LogCollectorSpec{
			Enabled: new(true),
			Image:   "percona/fluentbit:test",
		}
		for _, f := range update {
			f(cr)
		}
		return cr
	}

	containerNames := func(sts *appsv1.StatefulSet) []string {
		names := make([]string, 0, len(sts.Spec.Template.Spec.Containers))
		for _, c := range sts.Spec.Template.Spec.Containers {
			names = append(names, c.Name)
		}
		return names
	}

	t.Run("sidecars are added when enabled", func(t *testing.T) {
		sts := StatefulSet(newCR(t), "init", "", "", "", nil)

		names := containerNames(sts)
		assert.Contains(t, names, logcollector.ContainerName)
		assert.Contains(t, names, logrotate.ContainerName)
	})

	t.Run("no sidecars when disabled", func(t *testing.T) {
		sts := StatefulSet(newCR(t, func(cr *apiv1.PerconaServerMySQL) {
			cr.Spec.LogCollector.Enabled = new(false)
		}), "init", "", "", "", nil)

		names := containerNames(sts)
		assert.NotContains(t, names, logcollector.ContainerName)
		assert.NotContains(t, names, logrotate.ContainerName)
	})

	t.Run("no sidecars below cr version 1.3.0", func(t *testing.T) {
		sts := StatefulSet(newCR(t, func(cr *apiv1.PerconaServerMySQL) {
			cr.Spec.CRVersion = "1.2.0"
		}), "init", "", "", "", nil)

		assert.NotContains(t, containerNames(sts), logcollector.ContainerName)
	})

	t.Run("mysqld is told to write its error log to a file", func(t *testing.T) {
		sts := StatefulSet(newCR(t), "init", "", "", "", nil)

		var mysqld *corev1.Container
		for i := range sts.Spec.Template.Spec.Containers {
			if sts.Spec.Template.Spec.Containers[i].Name == AppName {
				mysqld = &sts.Spec.Template.Spec.Containers[i]
			}
		}
		require.NotNil(t, mysqld)

		env := make(map[string]string, len(mysqld.Env))
		for _, e := range mysqld.Env {
			env[e.Name] = e.Value
		}

		assert.Equal(t, "true", env[logcollector.EnabledEnvVar])
		assert.Equal(t, logcollector.LogDir(DataMountPath), env[logcollector.LogDirEnvVar])
	})

	t.Run("mysqld keeps stderr logging when disabled", func(t *testing.T) {
		sts := StatefulSet(newCR(t, func(cr *apiv1.PerconaServerMySQL) {
			cr.Spec.LogCollector.Enabled = new(false)
		}), "init", "", "", "", nil)

		for _, c := range sts.Spec.Template.Spec.Containers {
			for _, e := range c.Env {
				assert.NotEqual(t, logcollector.EnabledEnvVar, e.Name)
			}
		}
	})

	t.Run("sidecars are appended after the user sidecars", func(t *testing.T) {
		sts := StatefulSet(newCR(t, func(cr *apiv1.PerconaServerMySQL) {
			cr.Spec.MySQL.Sidecars = []corev1.Container{{Name: "user-sidecar"}}
		}), "init", "", "", "", nil)

		names := containerNames(sts)
		require.Len(t, names, 5)
		assert.Equal(t,
			[]string{"user-sidecar", logcollector.ContainerName, logrotate.ContainerName},
			names[len(names)-3:],
		)
	})

	t.Run("config hash is stamped on the pod template", func(t *testing.T) {
		sts := StatefulSet(newCR(t), "init", "", "", "collector-hash", nil)

		assert.Equal(t, "collector-hash",
			sts.Spec.Template.Annotations[string(naming.AnnotationLogCollectorConfigHash)])
	})

	t.Run("no config hash annotation when the hash is empty", func(t *testing.T) {
		sts := StatefulSet(newCR(t), "init", "", "", "", nil)

		assert.NotContains(t, sts.Spec.Template.Annotations,
			string(naming.AnnotationLogCollectorConfigHash))
	})

	t.Run("a colliding user sidecar does not duplicate a container name", func(t *testing.T) {
		sts := StatefulSet(newCR(t, func(cr *apiv1.PerconaServerMySQL) {
			cr.Spec.MySQL.Sidecars = []corev1.Container{
				{Name: logcollector.ContainerName},
				{Name: logrotate.ContainerName},
			}
		}), "init", "", "", "", nil)

		names := containerNames(sts)
		seen := make(map[string]int, len(names))
		for _, name := range names {
			seen[name]++
		}
		assert.Equal(t, 1, seen[logcollector.ContainerName])
		assert.Equal(t, 1, seen[logrotate.ContainerName])
	})

	t.Run("init container is told log collection is on", func(t *testing.T) {
		sts := StatefulSet(newCR(t), "init", "", "", "", nil)

		require.Len(t, sts.Spec.Template.Spec.InitContainers, 1)
		assert.Contains(t, sts.Spec.Template.Spec.InitContainers[0].Env,
			corev1.EnvVar{Name: logcollector.EnabledEnvVar, Value: "true"})
	})

	t.Run("init container has no log collector env when disabled", func(t *testing.T) {
		sts := StatefulSet(newCR(t, func(cr *apiv1.PerconaServerMySQL) {
			cr.Spec.LogCollector.Enabled = new(false)
		}), "init", "", "", "", nil)

		require.Len(t, sts.Spec.Template.Spec.InitContainers, 1)
		assert.Empty(t, sts.Spec.Template.Spec.InitContainers[0].Env)
	})

	t.Run("custom configuration adds the config volume", func(t *testing.T) {
		sts := StatefulSet(newCR(t, func(cr *apiv1.PerconaServerMySQL) {
			cr.Spec.LogCollector.Configuration = "pipeline: {}"
		}), "init", "", "", "", nil)

		var found bool
		for _, v := range sts.Spec.Template.Spec.Volumes {
			if v.Name == "log-collector-volume" {
				found = true
			}
		}
		assert.True(t, found, "log collector config volume missing")
	})
}

func TestHeadlessServicePublishesNotReadyAddresses(t *testing.T) {
	for _, clusterType := range []apiv1.ClusterType{apiv1.ClusterTypeAsync, apiv1.ClusterTypeGR} {
		t.Run(string(clusterType), func(t *testing.T) {
			cr := &apiv1.PerconaServerMySQL{
				Name:      "test-cluster",
				Namespace: "test-namespace",
				Spec: apiv1.PerconaServerMySQLSpec{
					MySQL: apiv1.MySQLSpec{ClusterType: clusterType},
				},
			}

			assert.True(t, HeadlessService(cr).Spec.PublishNotReadyAddresses)
		})
	}
}

func TestStatefulSetAdvertisedAddresses(t *testing.T) {
	const ns = "mysql-ns"

	newCR := func(t *testing.T, advertise bool) *apiv1.PerconaServerMySQL {
		t.Helper()
		cr := readDefaultCluster(t, "cluster", ns)
		cr.Spec.CRVersion = version.Version()
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
		cr.Spec.MySQL.Expose.Enabled = true
		cr.Spec.MySQL.Expose.Type = corev1.ServiceTypeLoadBalancer
		cr.Spec.MySQL.Expose.AdvertiseExternalAddress = advertise
		require.NoError(t, cr.CheckNSetDefaults(t.Context(), &platform.ServerVersion{Platform: platform.Kubernetes}))
		return cr
	}

	findVolume := func(sts *appsv1.StatefulSet) *corev1.Volume {
		for i, v := range sts.Spec.Template.Spec.Volumes {
			if v.Name == "advertised-addresses" {
				return &sts.Spec.Template.Spec.Volumes[i]
			}
		}
		return nil
	}

	mysqlContainer := func(t *testing.T, sts *appsv1.StatefulSet) corev1.Container {
		t.Helper()
		for _, c := range sts.Spec.Template.Spec.Containers {
			if c.Name == AppName {
				return c
			}
		}
		t.Fatal("mysql container not found")
		return corev1.Container{}
	}

	findMount := func(c corev1.Container) *corev1.VolumeMount {
		for i, m := range c.VolumeMounts {
			if m.Name == "advertised-addresses" {
				return &c.VolumeMounts[i]
			}
		}
		return nil
	}

	findEnv := func(c corev1.Container) *corev1.EnvVar {
		for i, e := range c.Env {
			if e.Name == "ADVERTISED_ADDRESS_DIR" {
				return &c.Env[i]
			}
		}
		return nil
	}

	t.Run("flag on", func(t *testing.T) {
		sts := StatefulSet(newCR(t, true), "init-image", "", "", "", &corev1.Secret{})

		vol := findVolume(sts)
		require.NotNil(t, vol)
		require.NotNil(t, vol.ConfigMap)
		assert.Equal(t, "cluster-mysql-advertised-addresses", vol.ConfigMap.Name)
		assert.Equal(t, new(true), vol.ConfigMap.Optional)

		c := mysqlContainer(t, sts)
		mount := findMount(c)
		require.NotNil(t, mount)
		assert.Equal(t, "/etc/mysql/advertised-addresses", mount.MountPath)
		assert.True(t, mount.ReadOnly)

		env := findEnv(c)
		require.NotNil(t, env)
		assert.Equal(t, "/etc/mysql/advertised-addresses", env.Value)
	})

	t.Run("flag off", func(t *testing.T) {
		sts := StatefulSet(newCR(t, false), "init-image", "", "", "", &corev1.Secret{})

		assert.Nil(t, findVolume(sts))
		c := mysqlContainer(t, sts)
		assert.Nil(t, findMount(c))
		assert.Nil(t, findEnv(c))
	})
}

func TestExposedServicePorts(t *testing.T) {
	hasSidecarPort := func(svc *corev1.Service) bool {
		for _, p := range svc.Spec.Ports {
			if p.Port == SidecarHTTPPort {
				return true
			}
		}
		return false
	}

	for _, crVersion := range []string{"1.3.0", "1.3.1", "1.4.0"} {
		for _, st := range []corev1.ServiceType{corev1.ServiceTypeClusterIP, corev1.ServiceTypeNodePort, corev1.ServiceTypeLoadBalancer} {
			t.Run(crVersion+"/"+string(st), func(t *testing.T) {
				cr := &apiv1.PerconaServerMySQL{
					Name:      "test-cluster",
					Namespace: "test-namespace",
					Spec: apiv1.PerconaServerMySQLSpec{
						CRVersion: crVersion,
						MySQL: apiv1.MySQLSpec{
							ClusterType: apiv1.ClusterTypeGR,
							ExposePrimary: apiv1.ServiceExposeTogglable{
								Enabled:       true,
								ServiceExpose: apiv1.ServiceExpose{Type: st},
							},
						},
					},
				}
				wantSidecarPort := crVersion == "1.3.0"

				assert.Equal(t, wantSidecarPort, hasSidecarPort(PodService(cr, st, "test-pod")), "pod service")
				assert.Equal(t, wantSidecarPort, hasSidecarPort(PrimaryService(cr)), "primary service")
				assert.True(t, hasSidecarPort(HeadlessService(cr)), "headless service")
			})
		}
	}
}
