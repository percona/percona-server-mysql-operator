package xtrabackup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
)

func TestPrepareJob(t *testing.T) {
	const ns = "prepare-job-ns"
	const initImage = "init-image"

	cr := readDefaultCluster(t, "cluster", ns)
	require.NoError(t, cr.CheckNSetDefaults(t.Context(), &platform.ServerVersion{
		Platform: platform.Kubernetes,
	}))
	storage := &apiv1.BackupStorageSpec{
		Type:        apiv1.BackupStorageS3,
		Annotations: map[string]string{"storage-annotation": "test"},
		Labels:      map[string]string{"storage-label": "test"},
	}
	restore := readDefaultRestore(t, "restore", ns)

	envValue := func(t *testing.T, c corev1.Container, name string) string {
		t.Helper()
		for _, e := range c.Env {
			if e.Name == name {
				return e.Value
			}
		}
		t.Fatalf("env var %s not found in container %s", name, c.Name)
		return ""
	}

	t.Run("job spec", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cluster.Spec.MySQL.VaultSecretName = ""

		j := PrepareJob(cluster, restore.DeepCopy(), storage, initImage)

		assert.Equal(t, "prepare-restore", j.Name)
		assert.Equal(t, ns, j.Namespace)
		assert.Equal(t, map[string]string{
			"app.kubernetes.io/component":  "prepare",
			"app.kubernetes.io/instance":   "restore",
			"app.kubernetes.io/managed-by": "percona-server-mysql-operator",
			"app.kubernetes.io/name":       "xtrabackup",
			"app.kubernetes.io/part-of":    "percona-server-restore",
			"storage-label":                "test",
		}, j.Labels)
		assert.Equal(t, j.Labels, j.Spec.Template.Labels)
		assert.Equal(t, map[string]string{"storage-annotation": "test"}, j.Annotations)
		assert.Equal(t, corev1.RestartPolicyNever, j.Spec.Template.Spec.RestartPolicy)

		podSpec := j.Spec.Template.Spec
		require.Len(t, podSpec.InitContainers, 1)
		assert.Equal(t, initImage, podSpec.InitContainers[0].Image)

		require.Len(t, podSpec.Containers, 1)
		c := podSpec.Containers[0]
		assert.Equal(t, "prepare", c.Name)
		assert.Equal(t, cluster.Spec.MySQL.Image, c.Image)
		assert.Equal(t, []string{"/opt/percona/run-prepare-restore.sh"}, c.Command)
		assert.Equal(t, "/etc/mysql/vault-keyring-secret/keyring_vault.cnf", envValue(t, c, "KEYRING_VAULT_PATH"))
		assert.Equal(t, []corev1.VolumeMount{
			{Name: apiv1.BinVolumeName, MountPath: apiv1.BinVolumePath},
			{Name: dataVolumeName, MountPath: dataMountPath},
			{Name: credsVolumeName, MountPath: credsMountPath},
			{Name: tlsVolumeName, MountPath: tlsMountPath},
		}, c.VolumeMounts)

		require.Len(t, podSpec.Volumes, 4)
		assert.Equal(t, "datadir-cluster-mysql-0", podSpec.Volumes[1].PersistentVolumeClaim.ClaimName)
		assert.Equal(t, cluster.Spec.SecretsName, podSpec.Volumes[2].Secret.SecretName)
		assert.Equal(t, cluster.Spec.SSLSecretName, podSpec.Volumes[3].Secret.SecretName)
	})

	t.Run("vault secret", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cluster.Spec.MySQL.VaultSecretName = "vault-secret"

		j := PrepareJob(cluster, restore.DeepCopy(), storage, initImage)

		podSpec := j.Spec.Template.Spec
		require.Len(t, podSpec.Volumes, 5)
		vaultVolume := podSpec.Volumes[4]
		assert.Equal(t, vaultSecretVolumeName, vaultVolume.Name)
		assert.Equal(t, "vault-secret", vaultVolume.Secret.SecretName)
		require.NotNil(t, vaultVolume.Secret.Optional)
		assert.True(t, *vaultVolume.Secret.Optional)
		assert.Contains(t, podSpec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      vaultSecretVolumeName,
			MountPath: vaultSecretMountPath,
		})
	})

	t.Run("DROP_CLUSTER_METADATA", func(t *testing.T) {
		tests := map[string]struct {
			bootstrapMode *apiv1.BootstrapMode
			pitr          *apiv1.RestorePITRSpec
			expected      string
		}{
			"bootstrap mode unset, no pitr": {
				bootstrapMode: nil,
				expected:      "true",
			},
			"auto bootstrap, no pitr": {
				bootstrapMode: new(apiv1.BootstrapModeAuto),
				expected:      "true",
			},
			"auto bootstrap, pitr": {
				bootstrapMode: new(apiv1.BootstrapModeAuto),
				pitr:          &apiv1.RestorePITRSpec{Type: apiv1.PITRGtid, GTID: "gtid"},
				expected:      "false",
			},
			"manual bootstrap, no pitr": {
				bootstrapMode: new(apiv1.BootstrapModeManual),
				expected:      "false",
			},
			"manual bootstrap, pitr": {
				bootstrapMode: new(apiv1.BootstrapModeManual),
				pitr:          &apiv1.RestorePITRSpec{Type: apiv1.PITRGtid, GTID: "gtid"},
				expected:      "false",
			},
		}

		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				cluster := cr.DeepCopy()
				cluster.Spec.MySQL.Bootstrap.Mode = tt.bootstrapMode
				r := restore.DeepCopy()
				r.Spec.PITR = tt.pitr

				j := PrepareJob(cluster, r, storage, initImage)

				require.Len(t, j.Spec.Template.Spec.Containers, 1)
				assert.Equal(t, tt.expected, envValue(t, j.Spec.Template.Spec.Containers[0], "DROP_CLUSTER_METADATA"))
			})
		}
	})
}
