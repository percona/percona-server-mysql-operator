package v1

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func TestCheckNSetDefaults(t *testing.T) {
	t.Run("with invalid cluster type", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.MySQL.ClusterType = "invalid"

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.EqualError(t, err, "invalid is not a valid clusterType, valid options are group-replication and async")
	})
	t.Run("empty cr with backups enabled", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.Backup = &BackupSpec{
			Enabled: true,
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.EqualError(t, err, "backup.image can't be empty")
	})
	t.Run("with backup image", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.Backup = &BackupSpec{
			Enabled: true,
			Image:   "backup-image",
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.EqualError(t, err, "reconcile mysql volumeSpec: volumeSpec provided is nil")
	})
	t.Run("scheduled backups should have different names", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.Backup = &BackupSpec{
			Enabled: true,
			Image:   "backup-image",
			Schedule: []BackupSchedule{
				{
					Name:        "backup-schedule-1",
					StorageName: "name",
					Schedule:    "* * * * *",
				},
				{
					Name:        "backup-schedule-1",
					StorageName: "name",
					Schedule:    "* * * * *",
				},
			},
		}
		cr.Spec.Backup.Storages = map[string]*BackupStorageSpec{
			"name": {},
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.EqualError(t, err, "scheduled backups should have different names: backup-schedule-1 name is used by multiple schedules")
	})
	t.Run("with backup image and volume spec", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.Backup = &BackupSpec{
			Enabled: true,
			Image:   "backup-image",
		}
		cr.Spec.MySQL.VolumeSpec = &VolumeSpec{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1G"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1G"),
					},
				},
			},
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.NoError(t, err)
	})
	t.Run("invalid async source retry count", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.Backup = &BackupSpec{
			Image: "backup-image",
		}
		cr.Spec.MySQL.ClusterType = ClusterTypeAsync
		cr.Spec.MySQL.Env = []corev1.EnvVar{{
			Name:  naming.EnvAsyncSourceRetryCount,
			Value: "-1",
		}}
		cr.Spec.MySQL.VolumeSpec = &VolumeSpec{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1G"),
					},
				},
			},
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.EqualError(t, err, "ASYNC_SOURCE_RETRY_COUNT should be a positive value")
	})
	t.Run("invalid async source connect retry", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.Backup = &BackupSpec{
			Image: "backup-image",
		}
		cr.Spec.MySQL.ClusterType = ClusterTypeAsync
		cr.Spec.MySQL.Env = []corev1.EnvVar{{
			Name:  naming.EnvAsyncSourceConnectRetry,
			Value: "-1",
		}}
		cr.Spec.MySQL.VolumeSpec = &VolumeSpec{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1G"),
					},
				},
			},
		}
		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.EqualError(t, err, "ASYNC_SOURCE_CONNECT_RETRY should be a positive value")
	})
	t.Run("backups disabled without image should succeed", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.Backup = &BackupSpec{
			Enabled: false,
		}
		cr.Spec.MySQL.VolumeSpec = &VolumeSpec{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1G"),
					},
				},
			},
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.NoError(t, err)
	})
	t.Run("S3 CA bundle keys are defaulted", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.MySQL.VolumeSpec = &VolumeSpec{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1G")},
				},
			},
		}
		cr.Spec.Backup = &BackupSpec{
			Storages: map[string]*BackupStorageSpec{
				"default": {
					S3: &BackupStorageS3Spec{CABundle: &CABundleSecretSelector{Name: "default-ca"}},
				},
				"explicit": {
					S3: &BackupStorageS3Spec{CABundle: &CABundleSecretSelector{Name: "explicit-ca", Key: "root.pem"}},
				},
			},
			PiTR: PiTRSpec{BinlogServer: &BinlogServerSpec{
				Storage: BinlogServerStorageSpec{S3: &BackupStorageS3Spec{
					CABundle: &CABundleSecretSelector{Name: "binlog-ca"},
				}},
			}},
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.NoError(t, err)
		assert.Equal(t, DefaultCABundleKey, cr.Spec.Backup.Storages["default"].S3.CABundle.Key)
		assert.Equal(t, "root.pem", cr.Spec.Backup.Storages["explicit"].S3.CABundle.Key)
		assert.Equal(t, DefaultCABundleKey, cr.Spec.Backup.PiTR.BinlogServer.Storage.S3.CABundle.Key)
	})
	t.Run("without backup image, with volume spec", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.MySQL.VolumeSpec = &VolumeSpec{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1G"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1G"),
					},
				},
			},
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.NoError(t, err)
	})
	t.Run("binlog server defaults are set when binlogServer is configured", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.MySQL.VolumeSpec = &VolumeSpec{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1G"),
					},
				},
			},
		}
		cr.Spec.Backup = &BackupSpec{
			PiTR: PiTRSpec{
				BinlogServer: &BinlogServerSpec{},
			},
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.NoError(t, err)

		bls := cr.Spec.Backup.PiTR.BinlogServer
		assert.Equal(t, "verify_identity", bls.SSLMode)
		assert.NotNil(t, bls.VerifyChecksum)
		assert.True(t, *bls.VerifyChecksum)
		assert.Equal(t, "128M", bls.RewriteFileSize)
		assert.Equal(t, "16M", bls.CheckpointSize)
		assert.Equal(t, "30s", bls.CheckpointInterval)
		assert.Equal(t, int32(30), bls.ConnectTimeout)
		assert.Equal(t, int32(30), bls.ReadTimeout)
		assert.Equal(t, int32(30), bls.WriteTimeout)
		assert.Equal(t, int32(30), bls.IdleTime)
		assert.Equal(t, "info", bls.LogLevel)
		assert.Equal(t, int32(100), bls.ServerID)
	})
	t.Run("binlog server encryption defaults are set", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.MySQL.VolumeSpec = &VolumeSpec{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1G"),
					},
				},
			},
		}
		cr.Spec.Backup = &BackupSpec{
			PiTR: PiTRSpec{
				BinlogServer: &BinlogServerSpec{
					KeyringSecret: &BinlogServerKeyringSecretSelector{
						Name: "keyring-secret",
					},
					Storage: BinlogServerStorageSpec{
						Encryption: &BinlogServerStorageEncryptionSpec{},
					},
				},
			},
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.NoError(t, err)

		binlogServer := cr.Spec.Backup.PiTR.BinlogServer
		assert.Equal(t, "keyring.json", binlogServer.KeyringSecret.Key)
		assert.Equal(t, "AES-256-CTR", binlogServer.Storage.Encryption.Cipher)
	})
	t.Run("binlog server explicit values are not overridden by defaults", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.MySQL.VolumeSpec = &VolumeSpec{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1G"),
					},
				},
			},
		}
		f := false
		cr.Spec.Backup = &BackupSpec{
			PiTR: PiTRSpec{
				BinlogServer: &BinlogServerSpec{
					SSLMode:            "required",
					VerifyChecksum:     &f,
					RewriteFileSize:    "256M",
					CheckpointSize:     "4M",
					CheckpointInterval: "60s",
					ConnectTimeout:     10,
					ReadTimeout:        10,
					WriteTimeout:       10,
					IdleTime:           10,
					LogLevel:           "debug",
					ServerID:           200,
				},
			},
		}

		err := cr.CheckNSetDefaults(t.Context(), nil)
		assert.NoError(t, err)

		bls := cr.Spec.Backup.PiTR.BinlogServer
		assert.Equal(t, "required", bls.SSLMode)
		assert.NotNil(t, bls.VerifyChecksum)
		assert.False(t, *bls.VerifyChecksum)
		assert.Equal(t, "256M", bls.RewriteFileSize)
		assert.Equal(t, "4M", bls.CheckpointSize)
		assert.Equal(t, "60s", bls.CheckpointInterval)
		assert.Equal(t, int32(10), bls.ConnectTimeout)
		assert.Equal(t, int32(10), bls.ReadTimeout)
		assert.Equal(t, int32(10), bls.WriteTimeout)
		assert.Equal(t, int32(10), bls.IdleTime)
		assert.Equal(t, "debug", bls.LogLevel)
		assert.Equal(t, int32(200), bls.ServerID)
	})
}

func TestCanBackup(t *testing.T) {
	tests := map[string]struct {
		cr          *PerconaServerMySQL
		expectedErr string
	}{
		"ready cluster": {
			cr: &PerconaServerMySQL{
				Status: PerconaServerMySQLStatus{
					State: StateReady,
				},
			},
		},
		"unready cluster without unsafe flag": {
			cr: &PerconaServerMySQL{
				Status: PerconaServerMySQLStatus{
					State: StateInitializing,
				},
			},
			expectedErr: "unsafeFlags.backupNonReadyCluster must be true to run backup on cluster with status Initializing",
		},
		"unready cluster with unsafe flag and no ready mysql nodes": {
			cr: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					Unsafe: UnsafeFlags{
						BackupNonReadyCluster: true,
					},
				},
				Status: PerconaServerMySQLStatus{
					State: StateInitializing,
					MySQL: StatefulAppStatus{
						Ready: 0,
					},
				},
			},
			expectedErr: "there are no ready MySQL nodes",
		},
		"unready cluster with unsafe flag and ready mysql nodes": {
			cr: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					Unsafe: UnsafeFlags{
						BackupNonReadyCluster: true,
					},
				},
				Status: PerconaServerMySQLStatus{
					State: StateInitializing,
					MySQL: StatefulAppStatus{
						Ready: 1,
					},
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := tc.cr.CanBackup()

			if tc.expectedErr != "" {
				assert.EqualError(t, err, tc.expectedErr)
				return
			}

			assert.NoError(t, err)
		})
	}
}

func TestValidateVolume(t *testing.T) {
	tests := map[string]struct {
		input       *VolumeSpec
		expected    *VolumeSpec
		expectedErr string
	}{
		"nil volume": {
			expectedErr: "volumeSpec provided is nil",
		},
		"empty volume": {
			input:       &VolumeSpec{},
			expectedErr: "volumeSpec must specify at least one volume source",
		},
		"multiple volumes provided": {
			input: &VolumeSpec{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
				HostPath: &corev1.HostPathVolumeSource{},
			},
			expectedErr: "volumeSpec must specify at most one volume source — multiple sources set",
		},
		"valid emptyDir volume": {
			input:    &VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			expected: &VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
		"valid hostpath volume": {
			input:    &VolumeSpec{HostPath: &corev1.HostPathVolumeSource{}},
			expected: &VolumeSpec{HostPath: &corev1.HostPathVolumeSource{}},
		},
		"invalid pvc - no limits or requests specified": {
			input: &VolumeSpec{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				},
			},
			expectedErr: "pvc's resources.limits[storage] or resources.requests[storage] should be specified",
		},
		"valid pvc": {
			input: &VolumeSpec{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						},
					},
				},
			},
			expected: &VolumeSpec{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						},
					},
				},
			},
		},
		"valid pvc without access mode defined": {
			input: &VolumeSpec{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						},
					},
				},
			},
			expected: &VolumeSpec{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						},
					},
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := tc.input.validateVolume()

			if tc.expectedErr != "" {
				assert.EqualError(t, err, tc.expectedErr)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expected, got)
			}
		})
	}
}

func TestGetTerminationGracePeriodSeconds(t *testing.T) {
	tests := map[string]struct {
		input    *int64
		expected int64
	}{
		"custom grace period": {
			input:    new(int64(20)),
			expected: 20,
		},
		"nil grace period (default used)": {
			input:    nil,
			expected: 600,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			spec := PodSpec{
				TerminationGracePeriodSeconds: tc.input,
			}
			result := spec.GetTerminationGracePeriodSeconds()
			assert.Equal(t, tc.expected, *result)
		})
	}
}

func TestGlobalLabels(t *testing.T) {
	tests := map[string]struct {
		cr       *PerconaServerMySQL
		expected map[string]string
	}{
		"nil metadata": {
			cr: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					Metadata: nil,
				},
			},
			expected: nil,
		},
		"nil labels": {
			cr: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					Metadata: &Metadata{
						Labels: nil,
					},
				},
			},
			expected: nil,
		},
		"empty labels": {
			cr: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					Metadata: &Metadata{
						Labels: map[string]string{},
					},
				},
			},
			expected: map[string]string{},
		},
		"with labels": {
			cr: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					Metadata: &Metadata{
						Labels: map[string]string{
							"app":         "myapp",
							"environment": "production",
							"team":        "platform",
						},
					},
				},
			},
			expected: map[string]string{
				"app":         "myapp",
				"environment": "production",
				"team":        "platform",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			result := tc.cr.GlobalLabels()
			assert.Equal(t, tc.expected, result)

			// Verify that the returned map is a copy, not the original
			if result != nil && tc.cr.Spec.Metadata != nil && tc.cr.Spec.Metadata.Labels != nil {
				result["new-key"] = "new-value"
				_, exists := tc.cr.Spec.Metadata.Labels["new-key"]
				assert.False(t, exists)
			}
		})
	}
}

func TestGlobalAnnotations(t *testing.T) {
	tests := map[string]struct {
		cr       *PerconaServerMySQL
		expected map[string]string
	}{
		"nil metadata": {
			cr: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					Metadata: nil,
				},
			},
			expected: nil,
		},
		"nil annotations": {
			cr: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					Metadata: &Metadata{
						Annotations: nil,
					},
				},
			},
			expected: nil,
		},
		"empty annotations": {
			cr: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					Metadata: &Metadata{
						Annotations: map[string]string{},
					},
				},
			},
			expected: map[string]string{},
		},
		"with annotations": {
			cr: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					Metadata: &Metadata{
						Annotations: map[string]string{
							"app":         "myapp",
							"environment": "production",
							"team":        "platform",
						},
					},
				},
			},
			expected: map[string]string{
				"app":         "myapp",
				"environment": "production",
				"team":        "platform",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			result := tc.cr.GlobalAnnotations()
			assert.Equal(t, tc.expected, result)

			// Verify that the returned map is a copy, not the original
			if result != nil && tc.cr.Spec.Metadata != nil && tc.cr.Spec.Metadata.Annotations != nil {
				result["new-key"] = "new-value"
				_, exists := tc.cr.Spec.Metadata.Annotations["new-key"]
				assert.False(t, exists)
			}
		})
	}
}

func TestBackupStorageSpecEquals(t *testing.T) {
	baseS3 := &BackupStorageSpec{
		Type: BackupStorageS3,
		S3: &BackupStorageS3Spec{
			Bucket:            "my-bucket/pfx",
			Prefix:            "backups",
			CredentialsSecret: "s3-creds",
			Region:            "us-east-1",
			EndpointURL:       "https://s3.example.com",
		},
	}
	baseGCS := &BackupStorageSpec{
		Type: BackupStorageGCS,
		GCS: &BackupStorageGCSSpec{
			Bucket:            "gcs-bucket/path",
			Prefix:            "data",
			CredentialsSecret: "gcs-creds",
			EndpointURL:       "https://storage.googleapis.com",
			StorageClass:      "STANDARD",
		},
	}
	baseAzure := &BackupStorageSpec{
		Type: BackupStorageAzure,
		Azure: &BackupStorageAzureSpec{
			ContainerName:     "container/sub",
			Prefix:            "azure-pfx",
			CredentialsSecret: "azure-creds",
			EndpointURL:       "https://blob.core.windows.net",
			StorageClass:      "Hot",
		},
	}

	tests := map[string]struct {
		a, b      *BackupStorageSpec
		wantEqual bool
	}{
		"S3 identical": {
			a: baseS3,
			b: &BackupStorageSpec{
				Type: BackupStorageS3,
				S3: &BackupStorageS3Spec{
					Bucket:            baseS3.S3.Bucket,
					Prefix:            baseS3.S3.Prefix,
					CredentialsSecret: baseS3.S3.CredentialsSecret,
					Region:            baseS3.S3.Region,
					EndpointURL:       baseS3.S3.EndpointURL,
				},
			},
			wantEqual: true,
		},
		"S3 different credentialsSecret": {
			a: baseS3,
			b: &BackupStorageSpec{
				Type: BackupStorageS3,
				S3: &BackupStorageS3Spec{
					Bucket:            baseS3.S3.Bucket,
					Prefix:            baseS3.S3.Prefix,
					CredentialsSecret: "other-secret",
					Region:            baseS3.S3.Region,
					EndpointURL:       baseS3.S3.EndpointURL,
				},
			},
			wantEqual: true,
		},
		"S3 different bucket": {
			a: baseS3,
			b: &BackupStorageSpec{
				Type: BackupStorageS3,
				S3: &BackupStorageS3Spec{
					Bucket:            "other-bucket",
					Prefix:            baseS3.S3.Prefix,
					CredentialsSecret: baseS3.S3.CredentialsSecret,
					Region:            baseS3.S3.Region,
					EndpointURL:       baseS3.S3.EndpointURL,
				},
			},
			wantEqual: false,
		},
		"S3 vs GCS type mismatch": {
			a:         baseS3,
			b:         baseGCS,
			wantEqual: false,
		},
		"GCS identical": {
			a: baseGCS,
			b: &BackupStorageSpec{
				Type: BackupStorageGCS,
				GCS: &BackupStorageGCSSpec{
					Bucket:            baseGCS.GCS.Bucket,
					Prefix:            baseGCS.GCS.Prefix,
					CredentialsSecret: baseGCS.GCS.CredentialsSecret,
					EndpointURL:       baseGCS.GCS.EndpointURL,
					StorageClass:      baseGCS.GCS.StorageClass,
				},
			},
			wantEqual: true,
		},
		"GCS different endpoint": {
			a: baseGCS,
			b: &BackupStorageSpec{
				Type: BackupStorageGCS,
				GCS: &BackupStorageGCSSpec{
					Bucket:            baseGCS.GCS.Bucket,
					Prefix:            baseGCS.GCS.Prefix,
					CredentialsSecret: baseGCS.GCS.CredentialsSecret,
					EndpointURL:       "https://other.example.com",
					StorageClass:      baseGCS.GCS.StorageClass,
				},
			},
			wantEqual: false,
		},
		"GCS different storageClass": {
			a: baseGCS,
			b: &BackupStorageSpec{
				Type: BackupStorageGCS,
				GCS: &BackupStorageGCSSpec{
					Bucket:            baseGCS.GCS.Bucket,
					Prefix:            baseGCS.GCS.Prefix,
					CredentialsSecret: baseGCS.GCS.CredentialsSecret,
					EndpointURL:       baseGCS.GCS.EndpointURL,
					StorageClass:      "NEARLINE",
				},
			},
			wantEqual: false,
		},
		"Azure identical": {
			a: baseAzure,
			b: &BackupStorageSpec{
				Type: BackupStorageAzure,
				Azure: &BackupStorageAzureSpec{
					ContainerName:     baseAzure.Azure.ContainerName,
					Prefix:            baseAzure.Azure.Prefix,
					CredentialsSecret: baseAzure.Azure.CredentialsSecret,
					EndpointURL:       baseAzure.Azure.EndpointURL,
					StorageClass:      baseAzure.Azure.StorageClass,
				},
			},
			wantEqual: true,
		},
		"Azure different storageClass": {
			a: baseAzure,
			b: &BackupStorageSpec{
				Type: BackupStorageAzure,
				Azure: &BackupStorageAzureSpec{
					ContainerName:     baseAzure.Azure.ContainerName,
					Prefix:            baseAzure.Azure.Prefix,
					CredentialsSecret: baseAzure.Azure.CredentialsSecret,
					EndpointURL:       baseAzure.Azure.EndpointURL,
					StorageClass:      "Cool",
				},
			},
			wantEqual: false,
		},
		"unknown storage type": {
			a:         &BackupStorageSpec{Type: "unknown", S3: &BackupStorageS3Spec{Bucket: "b"}},
			b:         &BackupStorageSpec{Type: "unknown", S3: &BackupStorageS3Spec{Bucket: "b"}},
			wantEqual: false,
		},

		"self is nil": {
			a: nil,
			b: baseS3,
		},
		"other is nil": {
			a: baseS3,
			b: nil,
		},
		"both are nil": {
			a: nil,
			b: nil,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.wantEqual, tc.a.Equals(tc.b))
		})
	}
}

func TestGetXtrabackupFlagValue(t *testing.T) {
	testCases := []struct {
		containerOptions BackupContainerOptions
		flag             string
		want             string
	}{
		{
			containerOptions: BackupContainerOptions{
				Args: BackupContainerArgs{
					Xtrabackup: []string{"--compress=lz4"},
				},
			},
			flag: "--compress",
			want: "lz4",
		},
		{
			containerOptions: BackupContainerOptions{
				Args: BackupContainerArgs{
					Xtrabackup: []string{"--encrypt=AES256"},
				},
			},
			flag: "--encrypt",
			want: "AES256",
		},
		{
			containerOptions: BackupContainerOptions{
				Args: BackupContainerArgs{
					Xtrabackup: []string{"--encrypt=AES256", "--encrypt-key-file=encryption-key"},
				},
			},
			flag: "--encrypt",
			want: "AES256",
		},
		{
			containerOptions: BackupContainerOptions{
				Args: BackupContainerArgs{
					Xtrabackup: []string{"--encrypt=AES256", "--encrypt-key-file=encryption-key"},
				},
			},
			flag: "--encrypt-key-file",
			want: "encryption-key",
		},
		{
			containerOptions: BackupContainerOptions{},
			flag:             "--encrypt",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.flag, func(t *testing.T) {
			got := tc.containerOptions.GetArgs().GetXtrabackupFlagValue(tc.flag)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestPiTREnabled(t *testing.T) {
	testCases := []struct {
		name   string
		backup *BackupSpec
		want   bool
	}{
		{
			name:   "nil backup",
			backup: nil,
			want:   false,
		},
		{
			name:   "empty backup",
			backup: &BackupSpec{},
			want:   false,
		},
		{
			name:   "PiTR disabled",
			backup: &BackupSpec{PiTR: PiTRSpec{Enabled: false, BinlogServer: &BinlogServerSpec{}}},
			want:   false,
		},
		{
			name:   "PiTR enabled without binlog server",
			backup: &BackupSpec{PiTR: PiTRSpec{Enabled: true, BinlogServer: nil}},
			want:   false,
		},
		{
			name:   "PiTR enabled with binlog server",
			backup: &BackupSpec{PiTR: PiTRSpec{Enabled: true, BinlogServer: &BinlogServerSpec{}}},
			want:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cr := &PerconaServerMySQL{Spec: PerconaServerMySQLSpec{Backup: tc.backup}}
			assert.Equal(t, tc.want, cr.PiTREnabled())
		})
	}
}

func TestDefaultCustomUserSecretName(t *testing.T) {
	cr := &PerconaServerMySQL{Name: "cluster1"}

	t.Run("valid DNS-1123 user name is kept as-is", func(t *testing.T) {
		got := cr.DefaultCustomUserSecretName(User{Name: "app-user"})
		assert.Equal(t, "cluster1-user-app-user", got)
	})

	t.Run("user names with invalid characters are sanitized and deduplicated", func(t *testing.T) {
		first := cr.DefaultCustomUserSecretName(User{Name: "App_User"})
		second := cr.DefaultCustomUserSecretName(User{Name: "app-user"})
		third := cr.DefaultCustomUserSecretName(User{Name: "app.user"})

		for _, errs := range [][]string{
			validation.IsDNS1123Subdomain(first),
			validation.IsDNS1123Subdomain(second),
			validation.IsDNS1123Subdomain(third),
		} {
			assert.Empty(t, errs)
		}

		assert.NotEqual(t, first, second, "different user names must not collide on the same secret name")
		assert.NotEqual(t, first, third, "different user names must not collide on the same secret name")

		// Sanitization is deterministic.
		assert.Equal(t, first, cr.DefaultCustomUserSecretName(User{Name: "App_User"}))
	})
}

func TestAppliedClusterType(t *testing.T) {
	t.Run("falls back to spec when status is empty", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.MySQL.ClusterType = ClusterTypeGR

		assert.Equal(t, ClusterTypeGR, cr.AppliedClusterType())
	})

	t.Run("prefers status while a switch is pending", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.MySQL.ClusterType = ClusterTypeGR
		cr.Status.ClusterType = ClusterTypeAsync

		assert.Equal(t, ClusterTypeAsync, cr.AppliedClusterType())
	})
}

func TestOrchestratorEnabled(t *testing.T) {
	tests := map[string]struct {
		specType      ClusterType
		statusType    ClusterType
		unsafe        bool
		enabled       bool
		switchRunning bool
		expect        bool
	}{
		"async cluster": {
			specType: ClusterTypeAsync,
			expect:   true,
		},
		"async cluster with unsafe opt-out and orchestrator disabled": {
			specType: ClusterTypeAsync,
			unsafe:   true,
			expect:   false,
		},
		"async cluster with unsafe opt-out and orchestrator enabled": {
			specType: ClusterTypeAsync,
			unsafe:   true,
			enabled:  true,
			expect:   true,
		},
		"GR cluster": {
			specType: ClusterTypeGR,
			expect:   false,
		},
		"cluster type not set yet falls back to the spec": {
			enabled: true,
			expect:  true,
		},
		"settled async cluster": {
			specType:   ClusterTypeAsync,
			statusType: ClusterTypeAsync,
			enabled:    true,
			expect:     true,
		},
		// The switch has been requested but not carried out: the pods still run
		// GR, so Orchestrator must not be deployed or pointed at them yet.
		"GR cluster with a pending switch to async": {
			specType:   ClusterTypeAsync,
			statusType: ClusterTypeGR,
			enabled:    true,
			expect:     false,
		},
		// The reverse switch requires orchestrator.enabled=false up front, but the
		// pods still run async and need Orchestrator to promote a primary, or the
		// cluster never reaches Ready and the switch never runs.
		"async cluster with a pending switch to GR": {
			specType:   ClusterTypeGR,
			statusType: ClusterTypeAsync,
			enabled:    false,
			expect:     true,
		},
		// Once the teardown has started, Orchestrator must not come back.
		"async cluster with the switch to GR in progress": {
			specType:      ClusterTypeGR,
			statusType:    ClusterTypeAsync,
			enabled:       false,
			switchRunning: true,
			expect:        false,
		},
		"GR cluster with the switch to async in progress": {
			specType:      ClusterTypeAsync,
			statusType:    ClusterTypeGR,
			enabled:       true,
			switchRunning: true,
			expect:        false,
		},
		"async cluster reverting a failed switch to GR": {
			specType:      ClusterTypeAsync,
			statusType:    ClusterTypeAsync,
			enabled:       true,
			switchRunning: true,
			expect:        true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := new(PerconaServerMySQL)
			cr.Spec.MySQL.ClusterType = tt.specType
			cr.Status.ClusterType = tt.statusType
			cr.Spec.Unsafe.Orchestrator = tt.unsafe
			cr.Spec.Orchestrator.Enabled = tt.enabled
			if tt.switchRunning {
				meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
					Type:   ConditionClusterTypeSwitchInProgress,
					Status: metav1.ConditionTrue,
					Reason: "TeardownStarted",
				})
			}

			assert.Equal(t, tt.expect, cr.OrchestratorEnabled())
		})
	}
}

func TestFailoverSpecDefaults(t *testing.T) {
	t.Run("an unset block gets the safe defaults", func(t *testing.T) {
		cr := new(PerconaServerMySQL)

		spec := cr.FailoverSpec()

		assert.Equal(t, time.Hour, spec.TimeoutDuration())
		// Losing committed transactions is never the default.
		assert.Equal(t, FailoverPolicyAbort, spec.OnTimeout)
	})

	t.Run("a partially set block keeps what the user wrote", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.Orchestrator.Failover = &FailoverSpec{OnTimeout: FailoverPolicyForce}

		spec := cr.FailoverSpec()

		assert.Equal(t, FailoverPolicyForce, spec.OnTimeout)
		assert.Equal(t, time.Hour, spec.TimeoutDuration())
	})

	t.Run("the accessor does not mutate the cr", func(t *testing.T) {
		cr := new(PerconaServerMySQL)
		cr.Spec.Orchestrator.Failover = &FailoverSpec{}

		cr.FailoverSpec()

		assert.Empty(t, cr.Spec.Orchestrator.Failover.Timeout)
	})

	t.Run("an unparsable duration falls back rather than returning zero", func(t *testing.T) {
		// CheckNSetDefaults rejects these, so this only covers an object that
		// never went through it. A zero timeout would mean "no limit" downstream.
		spec := &FailoverSpec{Timeout: "soon"}

		assert.Equal(t, time.Hour, spec.TimeoutDuration())
	})
}

func TestCheckNSetDefaultsFailover(t *testing.T) {
	newCR := func(failover *FailoverSpec) *PerconaServerMySQL {
		cr := new(PerconaServerMySQL)
		cr.Spec.MySQL.ClusterType = ClusterTypeAsync
		cr.Spec.Orchestrator.Failover = failover
		return cr
	}

	t.Run("defaults are filled in", func(t *testing.T) {
		cr := newCR(&FailoverSpec{})

		err := cr.CheckNSetDefaults(t.Context(), nil)

		assert.EqualError(t, err, "reconcile mysql volumeSpec: volumeSpec provided is nil")
		assert.Equal(t, "1h0m0s", cr.Spec.Orchestrator.Failover.Timeout)
		assert.Equal(t, FailoverPolicyAbort, cr.Spec.Orchestrator.Failover.OnTimeout)
	})

	t.Run("an unparsable timeout is rejected", func(t *testing.T) {
		cr := newCR(&FailoverSpec{Timeout: "soon"})

		err := cr.CheckNSetDefaults(t.Context(), nil)

		assert.ErrorContains(t, err, "failed to parse orchestrator.failover.timeout")
	})

	t.Run("a timeout under a second is rejected", func(t *testing.T) {
		for _, timeout := range []string{"0s", "-1h", "500ms"} {
			cr := newCR(&FailoverSpec{Timeout: timeout})

			err := cr.CheckNSetDefaults(t.Context(), nil)

			assert.EqualError(t, err, "orchestrator.failover.timeout should be at least 1s")
		}
	})

	t.Run("an unknown policy is rejected", func(t *testing.T) {
		cr := newCR(&FailoverSpec{OnTimeout: "Force"})

		err := cr.CheckNSetDefaults(t.Context(), nil)

		assert.EqualError(t, err, "orchestrator.failover.onTimeout should be one of Abort, ForceWithPossibleDataLoss")
	})

	t.Run("group replication has no failover to configure", func(t *testing.T) {
		cr := newCR(&FailoverSpec{})
		cr.Spec.MySQL.ClusterType = ClusterTypeGR

		err := cr.CheckNSetDefaults(t.Context(), nil)

		assert.EqualError(t, err, "orchestrator.failover only applies to async clusters")
	})
}

func newAdvertiseCR(clusterType ClusterType, enabled bool, svcType corev1.ServiceType, advertise bool) *PerconaServerMySQL {
	cr := new(PerconaServerMySQL)
	cr.Spec.MySQL.ClusterType = clusterType
	cr.Spec.MySQL.Expose.Enabled = enabled
	cr.Spec.MySQL.Expose.Type = svcType
	cr.Spec.MySQL.Expose.AdvertiseExternalAddress = advertise
	return cr
}

func TestAdvertisesExternalAddress(t *testing.T) {
	tests := map[string]struct {
		cr       *PerconaServerMySQL
		expected bool
	}{
		"gr, enabled, loadbalancer, flag on": {
			cr:       newAdvertiseCR(ClusterTypeGR, true, corev1.ServiceTypeLoadBalancer, true),
			expected: true,
		},
		"gr, enabled, loadbalancer, flag off": {
			cr:       newAdvertiseCR(ClusterTypeGR, true, corev1.ServiceTypeLoadBalancer, false),
			expected: false,
		},
		"async, enabled, loadbalancer, flag on": {
			cr:       newAdvertiseCR(ClusterTypeAsync, true, corev1.ServiceTypeLoadBalancer, true),
			expected: false,
		},
		"gr, enabled, clusterip, flag on": {
			cr:       newAdvertiseCR(ClusterTypeGR, true, corev1.ServiceTypeClusterIP, true),
			expected: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.cr.AdvertisesExternalAddress())
		})
	}
}

func TestCheckNSetDefaultsAdvertiseExternalAddress(t *testing.T) {
	invalid := map[string]*PerconaServerMySQL{
		"expose disabled":  newAdvertiseCR(ClusterTypeGR, false, corev1.ServiceTypeLoadBalancer, true),
		"expose clusterip": newAdvertiseCR(ClusterTypeGR, true, corev1.ServiceTypeClusterIP, true),
		"async cluster":    newAdvertiseCR(ClusterTypeAsync, true, corev1.ServiceTypeLoadBalancer, true),
	}
	for name, cr := range invalid {
		t.Run(name, func(t *testing.T) {
			err := cr.CheckNSetDefaults(t.Context(), nil)
			assert.ErrorContains(t, err, "advertiseExternalAddress")
		})
	}

	t.Run("valid configuration", func(t *testing.T) {
		cr := newAdvertiseCR(ClusterTypeGR, true, corev1.ServiceTypeLoadBalancer, true)
		err := cr.CheckNSetDefaults(t.Context(), nil)
		if err != nil {
			assert.NotContains(t, err.Error(), "advertiseExternalAddress")
		}
	})
}
