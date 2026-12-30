package xtrabackup

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	k8sutil "github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
)

func TestS3CABundleJobs(t *testing.T) {
	selector := apiv1.CABundleSecretSelector{Name: "private-ca", Key: apiv1.DefaultCABundleKey}
	checkContainer := func(t *testing.T, container corev1.Container, wrappedCommand string) {
		t.Helper()
		require.NotEmpty(t, container.Command)
		assert.Equal(t, wrappedCommand, container.Command[0])
		assert.Contains(t, container.Env, corev1.EnvVar{Name: naming.EnvSSLCertFile, Value: k8sutil.S3CAPath(selector)})
		assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: naming.S3CertsInputVolumeName, MountPath: naming.S3CertsInputMountPath, ReadOnly: true})
	}

	cluster := readDefaultCluster(t, "cluster", "ns")
	cluster.Spec.CRVersion = "1.3.0"
	storage := &apiv1.BackupStorageSpec{
		Type: apiv1.BackupStorageS3,
		S3:   &apiv1.BackupStorageS3Spec{CABundle: &selector},
	}
	backup := readDefaultBackup(t, "backup", "ns")

	t.Run("backup", func(t *testing.T) {
		job, err := Job(cluster, backup, "destination", "init-image", storage)
		require.NoError(t, err)
		checkContainer(t, job.Spec.Template.Spec.Containers[0], "/opt/percona/run-backup.sh")
		require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
	})

	t.Run("restore", func(t *testing.T) {
		restore := &apiv1.PerconaServerMySQLRestore{Name: "restore", Namespace: "ns"}
		job := RestoreJob(cluster, DestinationInfo{Base: "destination"}, restore, storage, "init-image", "pvc")
		checkContainer(t, job.Spec.Template.Spec.Containers[0], "/opt/percona/run-restore.sh")
		require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
	})

	t.Run("delete", func(t *testing.T) {
		backup.Status.Storage = storage
		backup.Status.Image = "backup-image"
		backupConfig, err := GetBackupConfig(t.Context(), nil, backup)
		require.NoError(t, err)
		assert.Equal(t, k8sutil.S3CAPath(selector), backupConfig.CACert)

		job := GetDeleteJob(new(apiv1.PerconaServerMySQL), backup, backupConfig, "init-image")
		checkContainer(t, job.Spec.Template.Spec.Containers[0], "xbcloud")
		require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
		assert.Contains(t, job.Spec.Template.Spec.Containers[0].Command, "--cacert="+k8sutil.S3CAPath(selector))
	})
}

func TestXbcloudArgsIncludeCACert(t *testing.T) {
	conf := &BackupConfig{
		Type:      apiv1.BackupStorageS3,
		VerifyTLS: true,
		CACert:    naming.S3CABundlePath,
		S3: BackupConfigS3{
			Bucket: "bucket",
		},
	}

	assert.Contains(t, conf.XbcloudPutArgs(), "--cacert="+naming.S3CABundlePath)

	assert.Contains(t, conf.XbcloudGetArgs("backup"), "--cacert="+naming.S3CABundlePath)

	assert.Contains(t, conf.XbcloudDeleteArgs(), "--cacert="+naming.S3CABundlePath)
}

func TestJob(t *testing.T) {
	const ns = "job-ns"
	const storageName = "some-storage"
	const destination = "prefix/destination"
	const initImage = "init-image"

	cr := readDefaultCluster(t, "cluster", ns)
	if err := cr.CheckNSetDefaults(t.Context(), &platform.ServerVersion{
		Platform: platform.Kubernetes,
	}); err != nil {
		t.Fatal(err)
	}
	cr.Spec.Backup.Storages = map[string]*apiv1.BackupStorageSpec{
		storageName: {
			Annotations: map[string]string{
				"storage-annotation": "test",
			},
			Type: apiv1.BackupStorageS3,
			S3: &apiv1.BackupStorageS3Spec{
				Bucket:            "bucket",
				Prefix:            "prefix",
				CredentialsSecret: "secret",
				Region:            "region",
				EndpointURL:       "endpoint",
			},
		},
	}
	backup := readDefaultBackup(t, "backup", ns)

	t.Run("object meta", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cr := backup.DeepCopy()

		j, err := Job(cluster, cr, destination, initImage, cluster.Spec.Backup.Storages[storageName])
		if err != nil {
			t.Fatal(err)
		}

		assert.NotNil(t, j)
		assert.Equal(t, "xb-backup-minio", j.Name)
		assert.Equal(t, ns, j.Namespace)
		assert.Equal(t, map[string]string{
			"app.kubernetes.io/name":       "xtrabackup",
			"app.kubernetes.io/part-of":    "percona-server-backup",
			"app.kubernetes.io/instance":   "backup",
			"app.kubernetes.io/managed-by": "percona-server-mysql-operator",
			"app.kubernetes.io/component":  "backup",
		}, j.Labels)
		assert.Equal(t, map[string]string{"storage-annotation": "test"}, j.Annotations)
	})

	t.Run("image pull secrets", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cr := backup.DeepCopy()

		j, err := Job(cluster, cr, destination, initImage, cluster.Spec.Backup.Storages[storageName])
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, []corev1.LocalObjectReference(nil), j.Spec.Template.Spec.ImagePullSecrets)

		imagePullSecrets := []corev1.LocalObjectReference{
			{
				Name: "secret-1",
			},
			{
				Name: "secret-2",
			},
		}
		cluster.Spec.Backup.ImagePullSecrets = imagePullSecrets

		j, err = Job(cluster, cr, destination, initImage, cluster.Spec.Backup.Storages[storageName])
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, imagePullSecrets, j.Spec.Template.Spec.ImagePullSecrets)
	})

	t.Run("runtime class name", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cr := backup.DeepCopy()

		j, err := Job(cluster, cr, destination, initImage, cluster.Spec.Backup.Storages[storageName])
		if err != nil {
			t.Fatal(err)
		}
		var e *string
		assert.Equal(t, e, j.Spec.Template.Spec.RuntimeClassName)

		const runtimeClassName = "runtimeClassName"
		cluster.Spec.Backup.Storages[storageName].RuntimeClassName = ptr.To(runtimeClassName)

		j, err = Job(cluster, cr, destination, initImage, cluster.Spec.Backup.Storages[storageName])
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, runtimeClassName, *j.Spec.Template.Spec.RuntimeClassName)
	})

	t.Run("global labels and annotations", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cr := backup.DeepCopy()

		cluster.Spec.Metadata = &apiv1.Metadata{
			Labels: map[string]string{
				"custom-label": "label",
			},
			Annotations: map[string]string{
				"custom-annotation": "annotation",
			},
		}

		j, err := Job(cluster, cr, destination, initImage, cluster.Spec.Backup.Storages[storageName])
		if err != nil {
			t.Fatal(err)
		}

		expectedLabels := map[string]string{
			"app.kubernetes.io/component":  "backup",
			"app.kubernetes.io/instance":   "backup",
			"app.kubernetes.io/managed-by": "percona-server-mysql-operator",
			"app.kubernetes.io/name":       "xtrabackup",
			"app.kubernetes.io/part-of":    "percona-server-backup",
			"custom-label":                 "label",
		}
		expectedAnnotations := map[string]string{
			"storage-annotation": "test",
			"custom-annotation":  "annotation",
		}
		assert.Equal(t, expectedLabels, j.Labels)
		assert.Equal(t, expectedAnnotations, j.Annotations)
	})
	t.Run("container options", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cr := backup.DeepCopy()

		storage := cluster.Spec.Backup.Storages[storageName]
		storage.ContainerOptions = &apiv1.BackupContainerOptions{
			Env: []corev1.EnvVar{
				{
					Name:  "STORAGE_ENV_VAR",
					Value: "VALUE",
				},
			},
			Args: apiv1.BackupContainerArgs{
				Xtrabackup: []string{"storage-arg-xbcloud"},
				Xbcloud:    []string{"storage-arg-xtrabackup"},
				Xbstream:   []string{"storage-arg-xbcloud"},
			},
		}

		j, err := Job(cluster, cr, destination, initImage, storage)
		require.NoError(t, err)
		getEnv := func() string {
			xbContainer := j.Spec.Template.Spec.Containers[0]
			idx := slices.IndexFunc(xbContainer.Env, func(env corev1.EnvVar) bool {
				return env.Name == "CONTAINER_OPTIONS"
			})
			require.Positive(t, idx, "missing CONTAINER_OPTIONS env var")
			return xbContainer.Env[idx].Value
		}

		assert.Equal(t, `{"env":[{"name":"STORAGE_ENV_VAR","value":"VALUE"}],"args":{"xtrabackup":["storage-arg-xbcloud"],"xbcloud":["storage-arg-xtrabackup"],"xbstream":["storage-arg-xbcloud"]}}`, getEnv())

		cr.Spec.ContainerOptions = &apiv1.BackupContainerOptions{
			Env: []corev1.EnvVar{
				{
					Name:  "BACKUP_ENV_VAR",
					Value: "VALUE",
				},
			},
			Args: apiv1.BackupContainerArgs{
				Xtrabackup: []string{"backup-arg-xbcloud"},
				Xbcloud:    []string{"backup-arg-xtrabackup"},
				Xbstream:   []string{"backup-arg-xbcloud"},
			},
		}

		j, err = Job(cluster, cr, destination, initImage, storage)
		require.NoError(t, err)

		assert.Equal(t, `{"env":[{"name":"BACKUP_ENV_VAR","value":"VALUE"}],"args":{"xtrabackup":["backup-arg-xbcloud"],"xbcloud":["backup-arg-xtrabackup"],"xbstream":["backup-arg-xbcloud"]}}`, getEnv())

		cr.Spec.ContainerOptions = &apiv1.BackupContainerOptions{
			Env:  []corev1.EnvVar{},
			Args: apiv1.BackupContainerArgs{},
		}

		j, err = Job(cluster, cr, destination, initImage, storage)
		require.NoError(t, err)

		assert.Equal(t, `{"args":{}}`, getEnv())
	})
}

func TestDeleteJob(t *testing.T) {
	ctx := t.Context()

	const ns = "delete-job-ns"
	const storageName = "some-storage"

	cr := readDefaultCluster(t, "cluster", ns)
	if err := cr.CheckNSetDefaults(t.Context(), &platform.ServerVersion{
		Platform: platform.Kubernetes,
	}); err != nil {
		t.Fatal(err)
	}
	cr.Spec.Backup.Storages = map[string]*apiv1.BackupStorageSpec{
		storageName: {
			Annotations: map[string]string{
				"storage-annotation": "test",
			},
			Type: apiv1.BackupStorageS3,
			S3: &apiv1.BackupStorageS3Spec{
				Bucket:            "bucket",
				Prefix:            "prefix",
				CredentialsSecret: "secret",
				Region:            "region",
				EndpointURL:       "endpoint",
			},
		},
	}
	backup := readDefaultBackup(t, "backup", ns)
	backup.Status.Storage = cr.Spec.Backup.Storages[storageName]
	backup.Status.Destination = "s3://bucket/prefix/ps-cluster1-0001-01-01-00:00:00-full"

	t.Run("global labels and annotations", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cr := backup.DeepCopy()

		cluster.Spec.Metadata = &apiv1.Metadata{
			Labels: map[string]string{
				"custom-label": "label",
			},
			Annotations: map[string]string{
				"custom-annotation": "annotation",
			},
		}

		cfg, err := GetBackupConfig(ctx, nil, cr)
		if err != nil {
			t.Fatal(err)
		}
		j := GetDeleteJob(cluster, cr, cfg, "")

		expectedLabels := map[string]string{
			"app.kubernetes.io/component":  "backup",
			"app.kubernetes.io/instance":   "backup",
			"app.kubernetes.io/managed-by": "percona-server-mysql-operator",
			"app.kubernetes.io/name":       "xtrabackup",
			"app.kubernetes.io/part-of":    "percona-server-backup",
			"custom-label":                 "label",
		}
		expectedAnnotations := map[string]string{
			"storage-annotation": "test",
			"custom-annotation":  "annotation",
		}
		assert.Equal(t, expectedLabels, j.Labels)
		assert.Equal(t, expectedAnnotations, j.Annotations)
	})
	t.Run("container options", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cr := backup.DeepCopy()

		storage := cr.Status.Storage
		storage.ContainerOptions = &apiv1.BackupContainerOptions{
			Env: []corev1.EnvVar{
				{
					Name:  "STORAGE_ENV_VAR",
					Value: "VALUE",
				},
			},
			Args: apiv1.BackupContainerArgs{
				Xtrabackup: []string{"storage-arg-xtrabackup"},
				Xbcloud:    []string{"storage-arg-xbcloud"},
				Xbstream:   []string{"storage-arg-xbstream"},
			},
		}

		cfg, err := GetBackupConfig(ctx, nil, cr)
		require.NoError(t, err)

		j := GetDeleteJob(cluster, cr, cfg, "")

		getEnv := func() []corev1.EnvVar {
			xbContainer := j.Spec.Template.Spec.Containers[0]
			return xbContainer.Env
		}
		getCmd := func() []string {
			xbContainer := j.Spec.Template.Spec.Containers[0]
			return xbContainer.Command
		}

		assert.Equal(t, []corev1.EnvVar{
			{
				Name:  "STORAGE_ENV_VAR",
				Value: "VALUE",
			},
			{
				Name:  "XB_EXTRA_ARGS",
				Value: "storage-arg-xtrabackup",
			},
			{
				Name:  "XBCLOUD_EXTRA_ARGS",
				Value: "storage-arg-xbcloud",
			},
			{
				Name:  "XBSTREAM_EXTRA_ARGS",
				Value: "storage-arg-xbstream",
			},
		}, getEnv())
		assert.Equal(t, []string{"xbcloud", "delete", "--parallel=10", "--curl-retriable-errors=7", "storage-arg-xbcloud", "--md5", "--storage=s3", "--s3-bucket=bucket", "--s3-region=region", "--s3-access-key=", "--s3-secret-key=", "--s3-endpoint=endpoint", "prefix/ps-cluster1-0001-01-01-00:00:00-full"}, getCmd())

		cr.Spec.ContainerOptions = &apiv1.BackupContainerOptions{
			Env: []corev1.EnvVar{
				{
					Name:  "BACKUP_ENV_VAR",
					Value: "VALUE",
				},
			},
			Args: apiv1.BackupContainerArgs{
				Xtrabackup: []string{"backup-arg-xtrabackup"},
				Xbcloud:    []string{"backup-arg-xbcloud"},
				Xbstream:   []string{"backup-arg-xbstream"},
			},
		}

		cfg, err = GetBackupConfig(ctx, nil, cr)
		require.NoError(t, err)
		j = GetDeleteJob(cluster, cr, cfg, "")

		assert.Equal(t, []corev1.EnvVar{
			{
				Name:  "BACKUP_ENV_VAR",
				Value: "VALUE",
			},
			{
				Name:  "XB_EXTRA_ARGS",
				Value: "backup-arg-xtrabackup",
			},
			{
				Name:  "XBCLOUD_EXTRA_ARGS",
				Value: "backup-arg-xbcloud",
			},
			{
				Name:  "XBSTREAM_EXTRA_ARGS",
				Value: "backup-arg-xbstream",
			},
		}, getEnv())
		assert.Equal(t, []string{"xbcloud", "delete", "--parallel=10", "--curl-retriable-errors=7", "backup-arg-xbcloud", "--md5", "--storage=s3", "--s3-bucket=bucket", "--s3-region=region", "--s3-access-key=", "--s3-secret-key=", "--s3-endpoint=endpoint", "prefix/ps-cluster1-0001-01-01-00:00:00-full"}, getCmd())

		cr.Spec.ContainerOptions = &apiv1.BackupContainerOptions{
			Env:  []corev1.EnvVar{},
			Args: apiv1.BackupContainerArgs{},
		}

		cfg, err = GetBackupConfig(ctx, nil, cr)
		require.NoError(t, err)
		j = GetDeleteJob(cluster, cr, cfg, "")

		assert.Equal(t, []corev1.EnvVar{}, getEnv())
		assert.Equal(t, []string{"xbcloud", "delete", "--parallel=10", "--curl-retriable-errors=7", "--md5", "--storage=s3", "--s3-bucket=bucket", "--s3-region=region", "--s3-access-key=", "--s3-secret-key=", "--s3-endpoint=endpoint", "prefix/ps-cluster1-0001-01-01-00:00:00-full"}, getCmd())
	})
}

func TestRestoreJob(t *testing.T) {
	const ns = "restore-job-ns"
	const storageName = "some-storage"
	const initImage = "init-image"

	destination := DestinationInfo{
		Base: "destination",
	}

	cr := readDefaultCluster(t, "cluster", ns)
	if err := cr.CheckNSetDefaults(t.Context(), &platform.ServerVersion{
		Platform: platform.Kubernetes,
	}); err != nil {
		t.Fatal(err)
	}
	cr.Spec.Backup.Storages = map[string]*apiv1.BackupStorageSpec{
		storageName: {
			Annotations: map[string]string{
				"storage-annotation": "test",
			},
			Type: apiv1.BackupStorageS3,
			S3: &apiv1.BackupStorageS3Spec{
				Bucket:            "bucket",
				Prefix:            "prefix",
				CredentialsSecret: "secret",
				Region:            "region",
				EndpointURL:       "endpoint",
			},
		},
	}
	backup := readDefaultRestore(t, "backup", ns)

	t.Run("global labels and annotations", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cr := backup.DeepCopy()

		cluster.Spec.Metadata = &apiv1.Metadata{
			Labels: map[string]string{
				"custom-label": "label",
			},
			Annotations: map[string]string{
				"custom-annotation": "annotation",
			},
		}

		j := RestoreJob(cluster, destination, cr, cluster.Spec.Backup.Storages[storageName], initImage, "pvc-name")

		expectedLabels := map[string]string{
			"app.kubernetes.io/component":  "restore",
			"app.kubernetes.io/instance":   "backup",
			"app.kubernetes.io/managed-by": "percona-server-mysql-operator",
			"app.kubernetes.io/name":       "xtrabackup",
			"app.kubernetes.io/part-of":    "percona-server-restore",
			"custom-label":                 "label",
		}
		expectedAnnotations := map[string]string{
			"storage-annotation": "test",
			"custom-annotation":  "annotation",
		}
		assert.Equal(t, expectedLabels, j.Labels)
		assert.Equal(t, expectedAnnotations, j.Annotations)
	})

	t.Run("container options", func(t *testing.T) {
		cluster := cr.DeepCopy()
		cr := backup.DeepCopy()

		storage := cluster.Spec.Backup.Storages[storageName]
		storage.ContainerOptions = &apiv1.BackupContainerOptions{
			Env: []corev1.EnvVar{
				{
					Name:  "STORAGE_ENV_VAR",
					Value: "VALUE",
				},
			},
			Args: apiv1.BackupContainerArgs{
				Xtrabackup: []string{"storage-arg-xtrabackup"},
				Xbcloud:    []string{"storage-arg-xbcloud"},
				Xbstream:   []string{"storage-arg-xbstream"},
			},
		}

		j := RestoreJob(cluster, destination, cr, storage, initImage, "pvc-name")

		getEnv := func() []corev1.EnvVar {
			xbContainer := j.Spec.Template.Spec.Containers[0]
			return xbContainer.Env
		}

		assert.Equal(t, []corev1.EnvVar{
			{
				Name:  "RESTORE_NAME",
				Value: "backup",
			},
			{
				Name:  "BACKUP_DEST",
				Value: "destination",
			},
			{
				Name:  "VERIFY_TLS",
				Value: "true",
			},
			{
				Name:  "KEYRING_VAULT_PATH",
				Value: "/etc/mysql/vault-keyring-secret/keyring_vault.cnf",
			},
			{
				Name:  "STORAGE_ENV_VAR",
				Value: "VALUE",
			},
			{
				Name:  "XB_EXTRA_ARGS",
				Value: "storage-arg-xtrabackup",
			},
			{
				Name:  "XBCLOUD_EXTRA_ARGS",
				Value: "storage-arg-xbcloud",
			},
			{
				Name:  "XBSTREAM_EXTRA_ARGS",
				Value: "storage-arg-xbstream",
			},
		}, getEnv())

		cr.Spec.ContainerOptions = &apiv1.BackupContainerOptions{
			Env: []corev1.EnvVar{
				{
					Name:  "RESTORE_ENV_VAR",
					Value: "VALUE",
				},
			},
			Args: apiv1.BackupContainerArgs{
				Xtrabackup: []string{"restore-arg-xtrabackup"},
				Xbcloud:    []string{"restore-arg-xbcloud"},
				Xbstream:   []string{"restore-arg-xbstream"},
			},
		}
		j = RestoreJob(cluster, destination, cr, storage, initImage, "pvc-name")
		assert.Equal(t, []corev1.EnvVar{
			{
				Name:  "RESTORE_NAME",
				Value: "backup",
			},
			{
				Name:  "BACKUP_DEST",
				Value: "destination",
			},
			{
				Name:  "VERIFY_TLS",
				Value: "true",
			},
			{
				Name:  "KEYRING_VAULT_PATH",
				Value: "/etc/mysql/vault-keyring-secret/keyring_vault.cnf",
			},
			{
				Name:  "RESTORE_ENV_VAR",
				Value: "VALUE",
			},
			{
				Name:  "XB_EXTRA_ARGS",
				Value: "restore-arg-xtrabackup",
			},
			{
				Name:  "XBCLOUD_EXTRA_ARGS",
				Value: "restore-arg-xbcloud",
			},
			{
				Name:  "XBSTREAM_EXTRA_ARGS",
				Value: "restore-arg-xbstream",
			},
		}, getEnv())

		cr.Spec.ContainerOptions = &apiv1.BackupContainerOptions{
			Env:  []corev1.EnvVar{},
			Args: apiv1.BackupContainerArgs{},
		}
		j = RestoreJob(cluster, destination, cr, storage, initImage, "pvc-name")
		assert.Equal(t, []corev1.EnvVar{
			{
				Name:  "RESTORE_NAME",
				Value: "backup",
			},
			{
				Name:  "BACKUP_DEST",
				Value: "destination",
			},
			{
				Name:  "VERIFY_TLS",
				Value: "true",
			},
			{
				Name:  "KEYRING_VAULT_PATH",
				Value: "/etc/mysql/vault-keyring-secret/keyring_vault.cnf",
			},
		}, getEnv())
	})
}

func TestJobNames(t *testing.T) {
	jobNames := func(crVersion, name string) map[string]string {
		cluster := &apiv1.PerconaServerMySQL{Spec: apiv1.PerconaServerMySQLSpec{CRVersion: crVersion}}
		backup := &apiv1.PerconaServerMySQLBackup{Name: name, Spec: apiv1.PerconaServerMySQLBackupSpec{StorageName: "s3-us-west"}}
		restore := &apiv1.PerconaServerMySQLRestore{Name: name}
		return map[string]string{
			"backup":  JobName(cluster, backup),
			"delete":  DeleteJobName(backup),
			"restore": RestoreJobName(cluster, restore),
			"prepare": PrepareJobName(restore),
		}
	}

	t.Run("short names are kept", func(t *testing.T) {
		for _, crVersion := range []string{"1.3.0", "1.4.0"} {
			assert.Equal(t, map[string]string{
				"backup":  "xb-backup1-s3-us-west",
				"delete":  "xb-delete-backup1",
				"restore": "xb-restore-backup1",
				"prepare": "prepare-backup1",
			}, jobNames(crVersion, "backup1"))
		}
	})

	t.Run("long names are valid and stay different", func(t *testing.T) {
		seen := make(map[string]string)
		for _, name := range []string{
			// Two schedules of one cluster that started a backup in the same second.
			"cron-ps-cluster1-prod-s3-us-west-daily-20261230000000-37218",
			"cron-ps-cluster1-prod-s3-us-west-daily-20261230000000-81904",
			strings.Repeat("a", 70) + "-1",
			strings.Repeat("a", 70) + "-2",
			strings.Repeat("a.", 40) + "b",
		} {
			for job, jobName := range jobNames("1.4.0", name) {
				assert.Empty(t, validation.IsDNS1123Subdomain(jobName), "%s job of %s", job, name)
				assert.Empty(t, validation.IsValidLabelValue(jobName), "%s job of %s", job, name)
				assert.Empty(t, seen[jobName], "%s job of %s", job, name)
				seen[jobName] = name
			}
		}
	})

	t.Run("older clusters keep the names of backup and restore jobs", func(t *testing.T) {
		names := jobNames("1.3.0", "cron-ps-cluster1-prod-s3-us-west-daily-20261230000000-37218")
		assert.Equal(t, "xb-cron-ps-cluster1-prod-s3-us-west-daily-20261230000000-37218", names["backup"])
		assert.Equal(t, "xb-restore-cron-ps-cluster1-prod-s3-us-west-daily-2026123000000", names["restore"])
	})
}

func TestGetDestination(t *testing.T) {
	ts := time.Date(2024, 6, 15, 10, 30, 0, 0, time.UTC)

	newBackup := func(clusterName string, backupType apiv1.BackupType) *apiv1.PerconaServerMySQLBackup {
		return &apiv1.PerconaServerMySQLBackup{
			CreationTimestamp: metav1.NewTime(ts),
			Spec: apiv1.PerconaServerMySQLBackupSpec{
				Type:        backupType,
				ClusterName: clusterName,
			},
		}
	}

	testCases := []struct {
		desc     string
		storage  *apiv1.BackupStorageSpec
		backup   func() *apiv1.PerconaServerMySQLBackup
		expected apiv1.BackupDestination
		wantErr  error
	}{
		{
			desc: "s3 full backup",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageS3,
				S3: &apiv1.BackupStorageS3Spec{
					Bucket: "my-bucket",
					Prefix: "backups",
				},
			},
			backup:   func() *apiv1.PerconaServerMySQLBackup { return newBackup("my-cluster", apiv1.BackupTypeFull) },
			expected: apiv1.BackupDestination("s3://my-bucket/backups/my-cluster-2024-06-15-10:30:00-full"),
		},
		{
			desc: "s3 full backup without prefix",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageS3,
				S3: &apiv1.BackupStorageS3Spec{
					Bucket: "my-bucket",
				},
			},
			backup:   func() *apiv1.PerconaServerMySQLBackup { return newBackup("my-cluster", apiv1.BackupTypeFull) },
			expected: apiv1.BackupDestination("s3://my-bucket/my-cluster-2024-06-15-10:30:00-full"),
		},
		{
			desc: "gcs full backup",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageGCS,
				GCS: &apiv1.BackupStorageGCSSpec{
					Bucket: "gcs-bucket",
					Prefix: "db-backups",
				},
			},
			backup:   func() *apiv1.PerconaServerMySQLBackup { return newBackup("cluster1", apiv1.BackupTypeFull) },
			expected: apiv1.BackupDestination("gs://gcs-bucket/db-backups/cluster1-2024-06-15-10:30:00-full"),
		},
		{
			desc: "azure full backup",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageAzure,
				Azure: &apiv1.BackupStorageAzureSpec{
					ContainerName: "my-container",
					Prefix:        "azure-backups",
				},
			},
			backup:   func() *apiv1.PerconaServerMySQLBackup { return newBackup("cluster1", apiv1.BackupTypeFull) },
			expected: apiv1.BackupDestination("my-container/azure-backups/cluster1-2024-06-15-10:30:00-full"),
		},
		{
			desc: "incremental backup with prefix",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageS3,
				S3: &apiv1.BackupStorageS3Spec{
					Bucket: "my-bucket",
					Prefix: "backups",
				},
			},
			backup: func() *apiv1.PerconaServerMySQLBackup {
				bcp := newBackup("my-cluster", apiv1.BackupTypeIncremental)
				bcp.SetAnnotations(map[string]string{
					string(naming.AnnotationBaseBackupName): "my-cluster-2024-06-14-08:00:00-full",
				})
				return bcp
			},
			expected: apiv1.BackupDestination("s3://my-bucket/backups/my-cluster-2024-06-14-08:00:00-full.incr/my-cluster-2024-06-15-10:30:00-incr"),
		},
		{
			desc: "incremental backup without prefix",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageS3,
				S3: &apiv1.BackupStorageS3Spec{
					Bucket: "my-bucket",
				},
			},
			backup: func() *apiv1.PerconaServerMySQLBackup {
				bcp := newBackup("my-cluster", apiv1.BackupTypeIncremental)
				bcp.SetAnnotations(map[string]string{
					string(naming.AnnotationBaseBackupName): "my-cluster-2024-06-14-08:00:00-full",
				})
				return bcp
			},
			expected: apiv1.BackupDestination("s3://my-bucket/my-cluster-2024-06-14-08:00:00-full.incr/my-cluster-2024-06-15-10:30:00-incr"),
		},
		{
			desc: "incremental backup missing base annotation",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageS3,
				S3: &apiv1.BackupStorageS3Spec{
					Bucket: "my-bucket",
				},
			},
			backup: func() *apiv1.PerconaServerMySQLBackup {
				return newBackup("my-cluster", apiv1.BackupTypeIncremental)
			},
			wantErr: errors.New("base backup name not known in annotations"),
		},
		{
			desc: "s3 bucket with embedded prefix",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageS3,
				S3: &apiv1.BackupStorageS3Spec{
					Bucket: "my-bucket/sub-path",
				},
			},
			backup: func() *apiv1.PerconaServerMySQLBackup {
				return newBackup("cluster1", apiv1.BackupTypeFull)
			},
			expected: apiv1.BackupDestination("s3://my-bucket/sub-path/cluster1-2024-06-15-10:30:00-full"),
		},
		{
			desc: "s3 type with nil s3 spec",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageS3,
			},
			backup: func() *apiv1.PerconaServerMySQLBackup {
				return newBackup("cluster1", apiv1.BackupTypeFull)
			},
			wantErr: errors.New("storage type is s3, but s3 configuration is not specified"),
		},
		{
			desc: "gcs type with nil gcs spec",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageGCS,
			},
			backup: func() *apiv1.PerconaServerMySQLBackup {
				return newBackup("cluster1", apiv1.BackupTypeFull)
			},
			wantErr: errors.New("storage type is gcs, but gcs configuration is not specified"),
		},
		{
			desc: "azure type with nil azure spec",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageAzure,
			},
			backup: func() *apiv1.PerconaServerMySQLBackup {
				return newBackup("cluster1", apiv1.BackupTypeFull)
			},
			wantErr: errors.New("storage type is azure, but azure configuration is not specified"),
		},
		{
			desc: "unsupported storage type",
			storage: &apiv1.BackupStorageSpec{
				Type: apiv1.BackupStorageType("unsupported"),
			},
			backup:  func() *apiv1.PerconaServerMySQLBackup { return newBackup("my-cluster", apiv1.BackupTypeFull) },
			wantErr: errors.New("storage type unsupported is not supported"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			dest, err := GetDestination(tc.storage, tc.backup(), ts)
			if tc.wantErr != nil {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr.Error())
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expected, dest)
			}
		})
	}
}

func TestBackupInfoParseFrom(t *testing.T) {
	t.Run("full checkpoint file", func(t *testing.T) {
		input := `backup_type = full-backuped
from_lsn = 0
to_lsn = 18446744073709551615
last_lsn = 18446744073709551615
flushed_lsn = 18446744073709551615
redo_memory = 0
redo_frames = 0
backup_size = 78771
`
		var info BackupInfo
		err := info.ParseFrom(strings.NewReader(input))
		require.NoError(t, err)

		assert.Equal(t, "full-backuped", info.BackupType)
		assert.Equal(t, "0", info.FromLSN)
		assert.Equal(t, "18446744073709551615", info.ToLSN)
		assert.Equal(t, "18446744073709551615", info.LastLSN)
		assert.Equal(t, "18446744073709551615", info.FlushedLSN)
		assert.Equal(t, "0", info.RedoMemory)
		assert.Equal(t, "0", info.RedoFrames)
		assert.Equal(t, int64(78771), info.BackupSize)
	})

	t.Run("incremental checkpoint file", func(t *testing.T) {
		input := `backup_type = incremental
from_lsn = 27655332
to_lsn = 27660845
last_lsn = 27660855
flushed_lsn = 27660855
redo_memory = 0
redo_frames = 0
`
		var info BackupInfo
		err := info.ParseFrom(strings.NewReader(input))
		require.NoError(t, err)

		assert.Equal(t, "incremental", info.BackupType)
		assert.Equal(t, "27655332", info.FromLSN)
		assert.Equal(t, "27660845", info.ToLSN)
		assert.Equal(t, "27660855", info.LastLSN)
		assert.Equal(t, "27660855", info.FlushedLSN)
	})

	t.Run("extra whitespace", func(t *testing.T) {
		input := "  backup_type  =  full-prepared  \n  from_lsn  =  100  \n"

		var info BackupInfo
		err := info.ParseFrom(strings.NewReader(input))
		require.NoError(t, err)

		assert.Equal(t, "full-prepared", info.BackupType)
		assert.Equal(t, "100", info.FromLSN)
	})

	t.Run("lines without equals are skipped", func(t *testing.T) {
		input := "this line has no separator\nbackup_type = full-backuped\nmalformed line\n"

		var info BackupInfo
		err := info.ParseFrom(strings.NewReader(input))
		require.NoError(t, err)

		assert.Equal(t, "full-backuped", info.BackupType)
	})

	t.Run("empty input", func(t *testing.T) {
		var info BackupInfo
		err := info.ParseFrom(strings.NewReader(""))
		require.NoError(t, err)

		assert.Equal(t, BackupInfo{}, info)
	})

	t.Run("partial fields", func(t *testing.T) {
		input := "to_lsn = 999\nredo_frames = 42\n"

		var info BackupInfo
		err := info.ParseFrom(strings.NewReader(input))
		require.NoError(t, err)

		assert.Equal(t, "", info.BackupType)
		assert.Equal(t, "", info.FromLSN)
		assert.Equal(t, "999", info.ToLSN)
		assert.Equal(t, "", info.LastLSN)
		assert.Equal(t, "42", info.RedoFrames)
		assert.Equal(t, int64(0), info.BackupSize)
	})

	t.Run("backup_size large value", func(t *testing.T) {
		input := "backup_type = full-backuped\nbackup_size = 5368709120\n"

		var info BackupInfo
		err := info.ParseFrom(strings.NewReader(input))
		require.NoError(t, err)

		assert.Equal(t, int64(5368709120), info.BackupSize)
	})

	t.Run("backup_size invalid value ignored", func(t *testing.T) {
		input := "backup_size = not-a-number\nbackup_type = full-backuped\n"

		var info BackupInfo
		err := info.ParseFrom(strings.NewReader(input))
		require.NoError(t, err)

		assert.Equal(t, int64(0), info.BackupSize)
		assert.Equal(t, "full-backuped", info.BackupType)
	})

	t.Run("uncompressed_backup_size parsed", func(t *testing.T) {
		input := "backup_size = 50000\nuncompressed_backup_size = 200000\n"

		var info BackupInfo
		err := info.ParseFrom(strings.NewReader(input))
		require.NoError(t, err)

		assert.Equal(t, int64(50000), info.BackupSize)
		assert.Equal(t, int64(200000), info.UncompressedBackupSize)
	})

	t.Run("uncompressed_backup_size absent defaults to zero", func(t *testing.T) {
		input := "backup_size = 78771\n"

		var info BackupInfo
		err := info.ParseFrom(strings.NewReader(input))
		require.NoError(t, err)

		assert.Equal(t, int64(78771), info.BackupSize)
		assert.Equal(t, int64(0), info.UncompressedBackupSize)
	})
}
