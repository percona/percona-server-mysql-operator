package pitr

import (
	"path"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/binlogserver"
	k8sutil "github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func TestRestoreJobS3CABundle(t *testing.T) {
	cluster := &apiv1.PerconaServerMySQL{
		Name: "cluster", Namespace: "ns",
		Spec: apiv1.PerconaServerMySQLSpec{
			CRVersion:     "1.3.0",
			SecretsName:   "users",
			SSLSecretName: "tls",
			Backup: &apiv1.BackupSpec{PiTR: apiv1.PiTRSpec{BinlogServer: &apiv1.BinlogServerSpec{
				Storage: apiv1.BinlogServerStorageSpec{S3: &apiv1.BackupStorageS3Spec{
					CABundle: &apiv1.CABundleSecretSelector{Name: "cluster-ca", Key: apiv1.DefaultCABundleKey},
				}},
			}}},
		},
	}
	restore := &apiv1.PerconaServerMySQLRestore{
		Name: "restore", Namespace: "ns",
		Spec: apiv1.PerconaServerMySQLRestoreSpec{
			PITR: &apiv1.RestorePITRSpec{Type: apiv1.PITRDate, Date: "2024-01-15 10:00:00"},
		},
	}
	job, err := RestoreJob(cluster, restore, &apiv1.BackupStorageSpec{}, "init-image")
	require.NoError(t, err)

	container := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"/opt/percona/run-pitr-restore.sh"}, container.Command)
	assert.Empty(t, container.Args)
	selector := apiv1.CABundleSecretSelector{Name: "cluster-ca", Key: apiv1.DefaultCABundleKey}
	assert.Contains(t, container.Env, corev1.EnvVar{Name: naming.EnvSSLCertFile, Value: k8sutil.S3CAPath(selector)})
	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: naming.S3CertsInputVolumeName, MountPath: naming.S3CertsInputMountPath, ReadOnly: true})
	initContainers := job.Spec.Template.Spec.InitContainers
	assert.Len(t, initContainers, 2)
	assert.Contains(t, initContainers[0].VolumeMounts, corev1.VolumeMount{Name: naming.S3CertsInputVolumeName, MountPath: naming.S3CertsInputMountPath, ReadOnly: true})
	assert.Contains(t, initContainers[0].VolumeMounts, corev1.VolumeMount{Name: naming.S3CertsVolumeName, MountPath: naming.S3CertsMountPath})
	assert.Equal(t, binlogserver.SearchContainerName, initContainers[1].Name)
	assert.Contains(t, initContainers[1].VolumeMounts, corev1.VolumeMount{Name: naming.S3CertsVolumeName, MountPath: naming.SystemCABundlePath, SubPath: "ca-bundle.crt", ReadOnly: true})
}

func TestRestoreJob(t *testing.T) {
	tests := map[string]struct {
		cluster     *apiv1.PerconaServerMySQL
		restore     *apiv1.PerconaServerMySQLRestore
		storage     *apiv1.BackupStorageSpec
		initImage   string
		expectError string
		verify      func(t *testing.T, job *batchv1.Job)
	}{
		"basic job metadata": {
			cluster: &apiv1.PerconaServerMySQL{
				Name:      "my-cluster",
				Namespace: "test-ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "my-cluster-secrets",
					SSLSecretName: "my-cluster-ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name:      "my-restore",
				Namespace: "test-ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				assert.Equal(t, "pitr-restore-my-restore", job.Name)
				assert.Equal(t, "test-ns", job.Namespace)
				assert.Equal(t, "batch/v1", job.APIVersion)
				assert.Equal(t, "Job", job.Kind)
			},
		},
		"job spec parallelism and completions": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "cluster-secrets",
					SSLSecretName: "cluster-ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				assert.Equal(t, new(int32(1)), job.Spec.Parallelism)
				assert.Equal(t, new(int32(1)), job.Spec.Completions)
				assert.Equal(t, corev1.RestartPolicyNever, job.Spec.Template.Spec.RestartPolicy)
			},
		},
		"backoff limit from cluster spec": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "cluster-secrets",
					SSLSecretName: "cluster-ssl",
					Backup: &apiv1.BackupSpec{
						BackoffLimit: new(int32(5)),
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				assert.Equal(t, new(int32(5)), job.Spec.BackoffLimit)
			},
		},
		"pvc name uses cluster name": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "mycluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "mycluster-secrets",
					SSLSecretName: "mycluster-ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				volumes := job.Spec.Template.Spec.Volumes
				expectedPVCName := mysql.DataVolumeName + "-mycluster-mysql-0"
				var found bool
				for _, v := range volumes {
					if v.Name == dataVolumeName && v.PersistentVolumeClaim != nil {
						assert.Equal(t, expectedPVCName, v.PersistentVolumeClaim.ClaimName)
						found = true
					}
				}
				assert.True(t, found, "datadir volume with expected PVC not found")
			},
		},
		"volumes include all expected volumes": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "my-secrets",
					SSLSecretName: "my-ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "my-restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				volumeNames := map[string]bool{}
				for _, v := range job.Spec.Template.Spec.Volumes {
					volumeNames[v.Name] = true
				}
				assert.True(t, volumeNames[apiv1.BinVolumeName], "missing bin volume")
				assert.True(t, volumeNames[dataVolumeName], "missing datadir volume")
				assert.True(t, volumeNames[credsVolumeName], "missing creds volume")
				assert.True(t, volumeNames[tlsVolumeName], "missing tls volume")
			},
		},
		"secrets volume uses cluster secrets name": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "custom-secrets",
					SSLSecretName: "custom-ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				for _, v := range job.Spec.Template.Spec.Volumes {
					switch v.Name {
					case credsVolumeName:
						assert.Equal(t, "custom-secrets", v.Secret.SecretName)
					case tlsVolumeName:
						assert.Equal(t, "custom-ssl", v.Secret.SecretName)
					}
				}
			},
		},
		"binlogs file is shared by the search and restore containers": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{
								Image: "binlog-server:latest",
							},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "my-restore", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLRestoreSpec{
					PITR: &apiv1.RestorePITRSpec{
						Type: apiv1.PITRDate,
						Date: "2024-01-01 10:00:00",
					},
				},
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				initContainers := job.Spec.Template.Spec.InitContainers
				assert.Len(t, initContainers, 2)

				search := initContainers[1]
				assert.Equal(t, binlogserver.SearchContainerName, search.Name)
				assert.Equal(t, "binlog-server:latest", search.Image)

				require.Len(t, search.Args, 7)
				assert.Equal(t, []string{
					"binlog-search", "/var/lib/pitr-binlogs/binlogs.json", binlogserver.BinlogServerBinary,
					binlogserver.SearchByTimestampCommand, path.Join(binlogserver.ConfigMountPath, binlogserver.ConfigKey),
					"2024-01-01T10:00:00",
				}, search.Args[1:])
				assert.Contains(t, search.Args[0], `"$output_path"`)

				mountPath := func(c corev1.Container, name string) string {
					for _, m := range c.VolumeMounts {
						if m.Name == name {
							return m.MountPath
						}
					}
					return ""
				}
				assert.Equal(t, binlogsMountPath, mountPath(search, binlogsVolumeName))
				assert.Equal(t, binlogserver.ConfigMountPath, mountPath(search, binlogserver.ConfigVolumeName))
				assert.Equal(t, binlogserver.BufferMountPath, mountPath(search, "binlog-server-buffer"))

				restoreC := job.Spec.Template.Spec.Containers[0]
				assert.Equal(t, binlogsMountPath, mountPath(restoreC, binlogsVolumeName))
				assert.Equal(t, "/var/lib/pitr-binlogs/binlogs.json", envToMap(restoreC.Env)["BINLOGS_PATH"])

				volumeNames := map[string]bool{}
				for _, v := range job.Spec.Template.Spec.Volumes {
					volumeNames[v.Name] = true
				}
				assert.True(t, volumeNames[binlogsVolumeName], "missing binlogs volume")
				assert.True(t, volumeNames["binlog-server-buffer"], "missing buffer volume")
				assert.True(t, volumeNames[binlogserver.ConfigVolumeName], "missing config volume")
			},
		},
		"binlogs path is handed to the restore container": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "my-restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				envMap := envToMap(job.Spec.Template.Spec.Containers[0].Env)
				assert.Equal(t, "/var/lib/pitr-binlogs/binlogs.json", envMap["BINLOGS_PATH"])
			},
		},
		"search target is independent of binlog server env": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{
								Image: "binlog-server:latest",
								Env: []corev1.EnvVar{
									{Name: "SEARCH_SUBCOMMAND", Value: binlogserver.SearchByGTIDCommand},
									{Name: "SEARCH_ARG", Value: "wrong-target"},
									{Name: "HTTP_PROXY", Value: "http://proxy.example"},
								},
							},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLRestoreSpec{
					PITR: &apiv1.RestorePITRSpec{Type: apiv1.PITRDate, Date: "2024-01-01 10:00:00"},
				},
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				search := job.Spec.Template.Spec.InitContainers[1]
				env := envToMap(search.Env)
				assert.Equal(t, binlogserver.SearchByGTIDCommand, env["SEARCH_SUBCOMMAND"])
				assert.Equal(t, "wrong-target", env["SEARCH_ARG"])
				assert.Equal(t, "http://proxy.example", env["HTTP_PROXY"])
				require.Len(t, search.Args, 7)
				assert.Equal(t, binlogserver.SearchByTimestampCommand, search.Args[4])
				assert.Equal(t, "2024-01-01T10:00:00", search.Args[6])
				assert.NotContains(t, search.Args[0], "2024-01-01T10:00:00")
			},
		},
		"storage scheduling fields propagated to pod spec": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage: &apiv1.BackupStorageSpec{
				NodeSelector:      map[string]string{"disktype": "ssd"},
				SchedulerName:     "my-scheduler",
				PriorityClassName: "high-priority",
				Tolerations: []corev1.Toleration{
					{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "mysql", Effect: corev1.TaintEffectNoSchedule},
				},
			},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				spec := job.Spec.Template.Spec
				assert.Equal(t, map[string]string{"disktype": "ssd"}, spec.NodeSelector)
				assert.Equal(t, "my-scheduler", spec.SchedulerName)
				assert.Equal(t, "high-priority", spec.PriorityClassName)
				assert.Len(t, spec.Tolerations, 1)
				assert.Equal(t, "dedicated", spec.Tolerations[0].Key)
			},
		},
		"image pull secrets from backup spec": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry-secret"}},
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				assert.Equal(t, []corev1.LocalObjectReference{{Name: "registry-secret"}}, job.Spec.Template.Spec.ImagePullSecrets)
			},
		},
		"sleep forever annotation sets SLEEP_FOREVER env var": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name:        "my-restore",
				Namespace:   "ns",
				Annotations: map[string]string{"percona.com/pitr-sleep-forever": "true"},
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				container := job.Spec.Template.Spec.Containers[0]
				envMap := envToMap(container.Env)
				assert.Equal(t, "true", envMap["SLEEP_FOREVER"])
			},
		},
		"no sleep forever annotation omits SLEEP_FOREVER env var": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "my-restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				container := job.Spec.Template.Spec.Containers[0]
				envMap := envToMap(container.Env)
				assert.NotContains(t, envMap, "SLEEP_FOREVER")
			},
		},
		"missing pitr spec is rejected": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "my-restore", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLRestoreSpec{},
			},
			storage:     &apiv1.BackupStorageSpec{},
			initImage:   "init:latest",
			expectError: "pitr spec is not set",
		},
		"restore container has pitr date env vars": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "my-restore", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLRestoreSpec{
					PITR: &apiv1.RestorePITRSpec{
						Type: apiv1.PITRDate,
						Date: "2024-01-15T12:00:00+02:00",
					},
				},
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				container := job.Spec.Template.Spec.Containers[0]
				envMap := envToMap(container.Env)
				assert.Equal(t, "date", envMap["PITR_TYPE"])
				assert.Equal(t, "2024-01-15T10:00:00", envMap["PITR_DATE"])
				assert.NotContains(t, envMap, "PITR_GTID")
			},
		},
		"restore container has pitr gtid env vars": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "my-restore", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLRestoreSpec{
					PITR: &apiv1.RestorePITRSpec{
						Type: apiv1.PITRGtid,
						GTID: "3E11FA47-71CA-11E1-9E33-C80AA9429562:1-100",
					},
				},
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				container := job.Spec.Template.Spec.Containers[0]
				envMap := envToMap(container.Env)
				assert.Equal(t, "gtid", envMap["PITR_TYPE"])
				assert.Equal(t, "3E11FA47-71CA-11E1-9E33-C80AA9429562:1-100", envMap["PITR_GTID"])
				assert.NotContains(t, envMap, "PITR_DATE")
				assert.NotContains(t, envMap, "PITR_FORCE")
			},
		},
		"restore container has PITR_FORCE env var when force is true": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "my-restore", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLRestoreSpec{
					PITR: &apiv1.RestorePITRSpec{
						Type:  apiv1.PITRDate,
						Date:  "2024-01-15 10:00:00",
						Force: true,
					},
				},
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				container := job.Spec.Template.Spec.Containers[0]
				envMap := envToMap(container.Env)
				assert.Equal(t, "true", envMap["PITR_FORCE"])
			},
		},
		"restore container omits PITR_FORCE env var when force is false": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "my-restore", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLRestoreSpec{
					PITR: &apiv1.RestorePITRSpec{
						Type: apiv1.PITRGtid,
						GTID: "3E11FA47-71CA-11E1-9E33-C80AA9429562:1-100",
					},
				},
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				container := job.Spec.Template.Spec.Containers[0]
				envMap := envToMap(container.Env)
				assert.NotContains(t, envMap, "PITR_FORCE")
			},
		},
		"restore container has s3 env vars when binlog server has s3 storage": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{
								Storage: apiv1.BinlogServerStorageSpec{
									S3: &apiv1.BackupStorageS3Spec{
										Bucket:            "my-bucket",
										CredentialsSecret: "s3-creds",
										Region:            "us-east-1",
										EndpointURL:       "https://s3.example.com",
									},
								},
							},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				container := job.Spec.Template.Spec.Containers[0]
				envMap := envToMap(container.Env)
				assert.Equal(t, "s3", envMap["STORAGE_TYPE"])
				assert.Equal(t, "my-bucket", envMap["S3_BUCKET"])
				assert.Equal(t, "us-east-1", envMap["AWS_DEFAULT_REGION"])
				assert.Equal(t, "https://s3.example.com", envMap["AWS_ENDPOINT"])

				envByName := envByNameMap(container.Env)
				accessKey := envByName["AWS_ACCESS_KEY_ID"]
				assert.NotNil(t, accessKey.ValueFrom)
				assert.Equal(t, "s3-creds", accessKey.ValueFrom.SecretKeyRef.Name)
				assert.Equal(t, "AWS_ACCESS_KEY_ID", accessKey.ValueFrom.SecretKeyRef.Key)

				secretKey := envByName["AWS_SECRET_ACCESS_KEY"]
				assert.NotNil(t, secretKey.ValueFrom)
				assert.Equal(t, "s3-creds", secretKey.ValueFrom.SecretKeyRef.Name)
				assert.Equal(t, "AWS_SECRET_ACCESS_KEY", secretKey.ValueFrom.SecretKeyRef.Key)
			},
		},
		"restore container command and volume mounts": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
					MySQL: apiv1.MySQLSpec{},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				assert.Len(t, job.Spec.Template.Spec.Containers, 1)
				container := job.Spec.Template.Spec.Containers[0]
				assert.Equal(t, appName, container.Name)
				assert.Equal(t, []string{"/opt/percona/run-pitr-restore.sh"}, container.Command)

				mountNames := map[string]bool{}
				for _, m := range container.VolumeMounts {
					mountNames[m.Name] = true
				}
				assert.True(t, mountNames[apiv1.BinVolumeName])
				assert.True(t, mountNames[dataVolumeName])
				assert.True(t, mountNames[credsVolumeName])
				assert.True(t, mountNames[tlsVolumeName])
			},
		},
		"keyring secret from cluster is mounted": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{
								KeyringSecret: &apiv1.BinlogServerKeyringSecretSelector{
									Name: "cluster-keyring",
									Key:  "cluster-keyring.json",
								},
							},
						},
					},
					MySQL: apiv1.MySQLSpec{},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				var foundVolume bool
				for _, v := range job.Spec.Template.Spec.Volumes {
					if v.Name == keyringVolumeName {
						foundVolume = true
						assert.Equal(t, "cluster-keyring", v.Secret.SecretName)
						break
					}
				}
				assert.True(t, foundVolume, "keyring volume not found")

				container := job.Spec.Template.Spec.Containers[0]
				mountNames := map[string]string{}
				for _, m := range container.VolumeMounts {
					mountNames[m.Name] = m.MountPath
				}
				assert.Equal(t, keyringMountPath, mountNames[keyringVolumeName])

				envMap := envToMap(container.Env)
				assert.Equal(t, keyringMountPath+"/cluster-keyring.json", envMap["KEYRING_PATH"])
			},
		},
		"restore keyring secret overrides cluster keyring": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{
								KeyringSecret: &apiv1.BinlogServerKeyringSecretSelector{
									Name: "cluster-keyring",
									Key:  "cluster-keyring.json",
								},
							},
						},
					},
					MySQL: apiv1.MySQLSpec{},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLRestoreSpec{
					PITR: &apiv1.RestorePITRSpec{
						KeyringSecret: &apiv1.BinlogServerKeyringSecretSelector{
							Name: "restore-keyring",
							Key:  "restore-keyring.json",
						},
					},
				},
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				var foundVolume bool
				for _, v := range job.Spec.Template.Spec.Volumes {
					if v.Name == keyringVolumeName {
						foundVolume = true
						assert.Equal(t, "restore-keyring", v.Secret.SecretName)
						break
					}
				}
				assert.True(t, foundVolume, "keyring volume not found")

				container := job.Spec.Template.Spec.Containers[0]
				envMap := envToMap(container.Env)
				assert.Equal(t, keyringMountPath+"/restore-keyring.json", envMap["KEYRING_PATH"])
			},
		},
		"init containers run in order": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "percona/init:1.0",
			verify: func(t *testing.T, job *batchv1.Job) {
				initContainers := job.Spec.Template.Spec.InitContainers
				assert.Len(t, initContainers, 2)
				assert.Equal(t, "percona/init:1.0", initContainers[0].Image)
				assert.Equal(t, binlogserver.SearchContainerName, initContainers[1].Name)
			},
		},
		"vault secret is mounted when data at rest encryption is configured": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
					MySQL: apiv1.MySQLSpec{
						VaultSecretName: "cluster-vault",
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				var foundVolume bool
				for _, v := range job.Spec.Template.Spec.Volumes {
					if v.Name == vaultSecretVolumeName {
						foundVolume = true
						assert.Equal(t, "cluster-vault", v.Secret.SecretName)
						assert.NotNil(t, v.Secret.Optional)
						assert.True(t, *v.Secret.Optional)
						break
					}
				}
				assert.True(t, foundVolume, "vault secret volume not found")

				container := job.Spec.Template.Spec.Containers[0]
				mountPaths := map[string]string{}
				for _, m := range container.VolumeMounts {
					mountPaths[m.Name] = m.MountPath
				}
				assert.Equal(t, vaultSecretMountPath, mountPaths[vaultSecretVolumeName])

				envMap := envToMap(container.Env)
				assert.Equal(t, vaultSecretMountPath+"/keyring_vault.cnf", envMap["KEYRING_VAULT_PATH"])
			},
		},
		"vault secret is not mounted when unset": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
					MySQL: apiv1.MySQLSpec{},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				for _, v := range job.Spec.Template.Spec.Volumes {
					assert.NotEqual(t, vaultSecretVolumeName, v.Name)
				}

				container := job.Spec.Template.Spec.Containers[0]
				for _, m := range container.VolumeMounts {
					assert.NotEqual(t, vaultSecretVolumeName, m.Name)
				}
				assert.NotContains(t, envToMap(container.Env), "KEYRING_VAULT_PATH")
			},
		},
		"drops cluster metadata in auto bootstrap mode": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				assert.Equal(t, "true", envToMap(job.Spec.Template.Spec.Containers[0].Env)["DROP_CLUSTER_METADATA"])
			},
		},
		"keeps cluster metadata in manual bootstrap mode": {
			cluster: &apiv1.PerconaServerMySQL{
				Name: "cluster", Namespace: "ns",
				Spec: apiv1.PerconaServerMySQLSpec{
					SecretsName:   "secrets",
					SSLSecretName: "ssl",
					Backup: &apiv1.BackupSpec{
						PiTR: apiv1.PiTRSpec{
							BinlogServer: &apiv1.BinlogServerSpec{},
						},
					},
					MySQL: apiv1.MySQLSpec{
						Bootstrap: apiv1.BootstrapConfig{Mode: new(apiv1.BootstrapModeManual)},
					},
				},
			},
			restore: &apiv1.PerconaServerMySQLRestore{
				Name: "restore", Namespace: "ns",
			},
			storage:   &apiv1.BackupStorageSpec{},
			initImage: "init:latest",
			verify: func(t *testing.T, job *batchv1.Job) {
				assert.Equal(t, "false", envToMap(job.Spec.Template.Spec.Containers[0].Env)["DROP_CLUSTER_METADATA"])
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if tt.restore.Spec.PITR == nil && tt.expectError == "" {
				tt.restore.Spec.PITR = &apiv1.RestorePITRSpec{Type: apiv1.PITRDate, Date: "2024-01-15 10:00:00"}
			} else if tt.restore.Spec.PITR != nil && tt.restore.Spec.PITR.Type == "" {
				tt.restore.Spec.PITR.Type = apiv1.PITRDate
				tt.restore.Spec.PITR.Date = "2024-01-15 10:00:00"
			}
			job, err := RestoreJob(tt.cluster, tt.restore, tt.storage, tt.initImage)
			if tt.expectError != "" {
				require.ErrorContains(t, err, tt.expectError)
				assert.Nil(t, job)
				return
			}
			require.NoError(t, err)
			tt.verify(t, job)
		})
	}
}

func envToMap(envs []corev1.EnvVar) map[string]string {
	m := make(map[string]string, len(envs))
	for _, e := range envs {
		m[e.Name] = e.Value
	}
	return m
}

func envByNameMap(envs []corev1.EnvVar) map[string]corev1.EnvVar {
	m := make(map[string]corev1.EnvVar, len(envs))
	for _, e := range envs {
		m[e.Name] = e
	}
	return m
}

func TestJobName(t *testing.T) {
	tests := map[string]struct {
		restoreName string
		expected    string
	}{
		"simple name":       {restoreName: "my-restore", expected: "pitr-restore-my-restore"},
		"name with numbers": {restoreName: "restore-123", expected: "pitr-restore-restore-123"},
		"single word name":  {restoreName: "restore", expected: "pitr-restore-restore"},
		"name with dots":    {restoreName: "restore.v1", expected: "pitr-restore-restore.v1"},
		"long name": {
			restoreName: "restore-cron-ps-cluster1-s3-us-west-20261230000000-372f8",
			expected:    "pitr-restore-restore-cron-ps-cluster1-s3-us-west-20261-796752e0",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			restore := &apiv1.PerconaServerMySQLRestore{
				Name: tt.restoreName,
			}
			assert.Equal(t, tt.expected, JobName(restore))
		})
	}
}
