package xtrabackup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
)

func TestJobCredentialsVolume(t *testing.T) {
	const ns = "backup-job-ns"

	cluster := readDefaultCluster(t, "cluster", ns)
	require.NoError(t, cluster.CheckNSetDefaults(t.Context(), &platform.ServerVersion{Platform: platform.Kubernetes}))
	backup := readDefaultBackup(t, "backup", ns)
	storage := &apiv1.BackupStorageSpec{Type: apiv1.BackupStorageS3}

	job, err := Job(cluster, backup, "s3://bucket/dest", "init-image", storage)
	require.NoError(t, err)

	var creds *corev1.Volume
	for i, v := range job.Spec.Template.Spec.Volumes {
		if v.Name == credsVolumeName {
			creds = &job.Spec.Template.Spec.Volumes[i]
		}
	}
	require.NotNil(t, creds)
	require.NotNil(t, creds.Secret)
	assert.Equal(t, cluster.InternalSecretName(), creds.Secret.SecretName)
	assert.Equal(t, []corev1.KeyToPath{{Key: string(apiv1.UserXtraBackup), Path: string(apiv1.UserXtraBackup)}}, creds.Secret.Items)

	container := job.Spec.Template.Spec.Containers[0]
	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: credsVolumeName, MountPath: credsMountPath, ReadOnly: true})
}
