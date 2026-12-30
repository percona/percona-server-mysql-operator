package v1

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func TestPerconaServerMySQLBackup_GetSourceRole(t *testing.T) {
	tests := map[string]struct {
		backupRole  BackupSourceRole
		clusterRole BackupSourceRole
		crVersion   string
		clusterType ClusterType
		noCluster   bool
		expected    BackupSourceRole
	}{
		"async defaults to primary for current version": {
			crVersion:   "1.4.0",
			clusterType: ClusterTypeAsync,
			expected:    BackupSourceRolePrimary,
		},
		"async defaults to primary for empty crVersion": {
			clusterType: ClusterTypeAsync,
			expected:    BackupSourceRolePrimary,
		},
		"async defaults to replica for older crVersion": {
			crVersion:   "1.3.0",
			clusterType: ClusterTypeAsync,
			expected:    BackupSourceRoleReplica,
		},
		"group replication defaults to primary for current version": {
			crVersion:   "1.4.0",
			clusterType: ClusterTypeGR,
			expected:    BackupSourceRolePrimary,
		},
		"group replication defaults to primary for empty crVersion": {
			clusterType: ClusterTypeGR,
			expected:    BackupSourceRolePrimary,
		},
		"group replication defaults to replica for older crVersion": {
			crVersion:   "1.3.0",
			clusterType: ClusterTypeGR,
			expected:    BackupSourceRoleReplica,
		},
		"cluster role overrides async default": {
			crVersion:   "1.4.0",
			clusterType: ClusterTypeAsync,
			clusterRole: BackupSourceRoleReplica,
			expected:    BackupSourceRoleReplica,
		},
		"cluster role overrides group replication default": {
			crVersion:   "1.4.0",
			clusterType: ClusterTypeGR,
			clusterRole: BackupSourceRoleReplica,
			expected:    BackupSourceRoleReplica,
		},
		"cluster role applies for older crVersion": {
			crVersion:   "1.3.0",
			clusterType: ClusterTypeAsync,
			clusterRole: BackupSourceRolePrimary,
			expected:    BackupSourceRolePrimary,
		},
		"backup role overrides cluster role": {
			crVersion:   "1.4.0",
			clusterType: ClusterTypeAsync,
			clusterRole: BackupSourceRolePrimary,
			backupRole:  BackupSourceRoleReplica,
			expected:    BackupSourceRoleReplica,
		},
		"nil cluster defaults to primary": {
			noCluster: true,
			expected:  BackupSourceRolePrimary,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			bcp := &PerconaServerMySQLBackup{Spec: PerconaServerMySQLBackupSpec{SourceRole: tt.backupRole}}
			var cluster *PerconaServerMySQL
			if !tt.noCluster {
				cluster = &PerconaServerMySQL{
					Spec: PerconaServerMySQLSpec{
						CRVersion: tt.crVersion,
						MySQL:     MySQLSpec{ClusterType: tt.clusterType},
						Backup:    &BackupSpec{SourceRole: tt.clusterRole},
					},
				}
			}
			assert.Equal(t, tt.expected, bcp.GetSourceRole(cluster))
		})
	}
}

func TestPerconaServerMySQLBackup_IsStartingDeadlineExceeded(t *testing.T) {
	now := time.Now()
	tests := map[string]struct {
		state           BackupState
		clusterDeadline *int64
		backupDeadline  *int64
		expected        bool
	}{
		"deadline is not configured": {
			expected: false,
		},
		"zero cluster deadline disables deadline": {
			clusterDeadline: new(int64(0)),
			expected:        false,
		},
		"zero backup deadline disables cluster deadline": {
			clusterDeadline: new(int64(30)),
			backupDeadline:  new(int64(0)),
			expected:        false,
		},
		"cluster deadline is exceeded": {
			clusterDeadline: new(int64(30)),
			expected:        true,
		},
		"backup deadline is not exceeded": {
			clusterDeadline: new(int64(30)),
			backupDeadline:  new(int64(120)),
			expected:        false,
		},
		"backup deadline overrides cluster deadline": {
			clusterDeadline: new(int64(120)),
			backupDeadline:  new(int64(30)),
			expected:        true,
		},
		"starting backup deadline is exceeded": {
			state:           BackupStarting,
			clusterDeadline: new(int64(30)),
			expected:        true,
		},
		"running backup ignores deadline": {
			state:           BackupRunning,
			clusterDeadline: new(int64(30)),
			expected:        false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			backup := &PerconaServerMySQLBackup{
				CreationTimestamp: metav1.NewTime(now.Add(-time.Minute)),
				Spec:              PerconaServerMySQLBackupSpec{StartingDeadlineSeconds: tt.backupDeadline},
				Status:            PerconaServerMySQLBackupStatus{State: tt.state},
			}
			cluster := &PerconaServerMySQL{Spec: PerconaServerMySQLSpec{
				Backup: &BackupSpec{StartingDeadlineSeconds: tt.clusterDeadline},
			}}

			assert.Equal(t, tt.expected, backup.IsStartingDeadlineExceeded(cluster, now))
		})
	}
}

func TestPerconaServerMySQLBackup_IsSuspendedDeadlineExceeded(t *testing.T) {
	now := time.Now()
	tests := map[string]struct {
		clusterDeadline *int64
		backupDeadline  *int64
		suspend         *bool
		withCondition   bool
		expected        bool
	}{
		"deadline is not configured": {
			suspend:       new(true),
			withCondition: true,
			expected:      false,
		},
		"zero cluster deadline disables deadline": {
			clusterDeadline: new(int64(0)),
			suspend:         new(true),
			withCondition:   true,
			expected:        false,
		},
		"zero backup deadline disables cluster deadline": {
			clusterDeadline: new(int64(30)),
			backupDeadline:  new(int64(0)),
			suspend:         new(true),
			withCondition:   true,
			expected:        false,
		},
		"cluster deadline is exceeded": {
			clusterDeadline: new(int64(30)),
			suspend:         new(true),
			withCondition:   true,
			expected:        true,
		},
		"backup deadline is not exceeded": {
			clusterDeadline: new(int64(30)),
			backupDeadline:  new(int64(120)),
			suspend:         new(true),
			withCondition:   true,
			expected:        false,
		},
		"backup deadline overrides cluster deadline": {
			clusterDeadline: new(int64(120)),
			backupDeadline:  new(int64(30)),
			suspend:         new(true),
			withCondition:   true,
			expected:        true,
		},
		"resumed job ignores stale suspended condition": {
			clusterDeadline: new(int64(30)),
			suspend:         new(false),
			withCondition:   true,
			expected:        false,
		},
		"job without suspend setting": {
			clusterDeadline: new(int64(30)),
			withCondition:   true,
			expected:        false,
		},
		"job without suspended condition": {
			clusterDeadline: new(int64(30)),
			suspend:         new(true),
			expected:        false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			backup := &PerconaServerMySQLBackup{Spec: PerconaServerMySQLBackupSpec{
				SuspendedDeadlineSeconds: tt.backupDeadline,
			}}
			cluster := &PerconaServerMySQL{Spec: PerconaServerMySQLSpec{
				Backup: &BackupSpec{SuspendedDeadlineSeconds: tt.clusterDeadline},
			}}
			job := &batchv1.Job{Spec: batchv1.JobSpec{Suspend: tt.suspend}}
			if tt.withCondition {
				job.Status.Conditions = []batchv1.JobCondition{{
					Type:               batchv1.JobSuspended,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(now.Add(-time.Minute)),
				}}
			}

			assert.Equal(t, tt.expected, backup.IsSuspendedDeadlineExceeded(cluster, job, now))
		})
	}
}

func TestPerconaServerMySQLBackup_GetContainerOptions(t *testing.T) {
	tests := map[string]struct {
		backup   *PerconaServerMySQLBackup
		storage  *BackupStorageSpec
		expected *BackupContainerOptions
	}{
		"both backup and storage have container options": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: &BackupContainerOptions{
						Env: []corev1.EnvVar{
							{Name: "BACKUP_ENV", Value: "test"},
						},
					},
				},
			},
			storage: &BackupStorageSpec{
				ContainerOptions: &BackupContainerOptions{
					Env: []corev1.EnvVar{
						{Name: "STORAGE_ENV", Value: "ignored"},
					},
					Args: BackupContainerArgs{
						Xtrabackup: []string{"xtrabackup-arg"},
					},
				},
			},
			expected: &BackupContainerOptions{
				Env: []corev1.EnvVar{
					{Name: "BACKUP_ENV", Value: "test"},
				},
			},
		},
		"backup has no container options, storage has container options": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: nil,
				},
			},
			storage: &BackupStorageSpec{
				ContainerOptions: &BackupContainerOptions{
					Env: []corev1.EnvVar{
						{Name: "STORAGE_ENV", Value: "test"},
					},
				},
			},
			expected: &BackupContainerOptions{
				Env: []corev1.EnvVar{
					{Name: "STORAGE_ENV", Value: "test"},
				},
			},
		},
		"backup has container options, storage is nil": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: &BackupContainerOptions{
						Env: []corev1.EnvVar{
							{Name: "BACKUP_ENV", Value: "test"},
						},
					},
				},
			},
			storage: nil,
			expected: &BackupContainerOptions{
				Env: []corev1.EnvVar{
					{Name: "BACKUP_ENV", Value: "test"},
				},
			},
		},
		"backup has container options, storage doesn't": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: &BackupContainerOptions{
						Env: []corev1.EnvVar{
							{Name: "BACKUP_ENV", Value: "test"},
						},
					},
				},
			},
			storage: &BackupStorageSpec{
				ContainerOptions: nil,
			},
			expected: &BackupContainerOptions{
				Env: []corev1.EnvVar{
					{Name: "BACKUP_ENV", Value: "test"},
				},
			},
		},
		"backup has no container options, storage is nil": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: nil,
				},
			},
			storage:  nil,
			expected: nil,
		},
		"both backup and storage have nil container options": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: nil,
				},
			},
			storage: &BackupStorageSpec{
				ContainerOptions: nil,
			},
			expected: nil,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result := tt.backup.GetContainerOptions(tt.storage)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestDestination_IsIncremental(t *testing.T) {
	tests := map[string]struct {
		dest     BackupDestination
		expected bool
	}{
		"full s3 backup": {
			dest:     BackupDestination("s3://bucket/prefix/cluster-2026-03-23-08:40:16-full"),
			expected: false,
		},
		"incremental s3 backup": {
			dest:     BackupDestination("s3://bucket/prefix/cluster-2026-03-23-08:40:16-full.incr/cluster-2026-03-23-09:09:47-incr"),
			expected: true,
		},
		"full gcs backup": {
			dest:     BackupDestination("gs://bucket/prefix/cluster-2026-03-23-08:40:16-full"),
			expected: false,
		},
		"incremental gcs backup": {
			dest:     BackupDestination("gs://bucket/prefix/cluster-2026-03-23-08:40:16-full.incr/cluster-2026-03-23-09:09:47-incr"),
			expected: true,
		},
		"full azure backup": {
			dest:     BackupDestination("container/prefix/cluster-2026-03-23-08:40:16-full"),
			expected: false,
		},
		"incremental azure backup": {
			dest:     BackupDestination("container/prefix/cluster-2026-03-23-08:40:16-full.incr/cluster-2026-03-23-09:09:47-incr"),
			expected: true,
		},
		"empty destination": {
			dest:     BackupDestination(""),
			expected: false,
		},
		".incr in bucket name": {
			dest:     BackupDestination("s3://my-bucket.incr/prefix/cluster-full"),
			expected: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result := tt.dest.IsIncremental()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestDestination_IncrementalBaseDestination(t *testing.T) {
	tests := map[string]struct {
		dest     BackupDestination
		expected BackupDestination
	}{
		"incremental s3 backup": {
			dest:     BackupDestination("s3://bucket/prefix/weekly-full-1.incr/2026-03-17T000000"),
			expected: BackupDestination("s3://bucket/prefix/weekly-full-1"),
		},
		"incremental gcs backup": {
			dest:     BackupDestination("gs://bucket/prefix/weekly-full-1.incr/2026-03-17T000000"),
			expected: BackupDestination("gs://bucket/prefix/weekly-full-1"),
		},
		"incremental azure backup": {
			dest:     BackupDestination("container/prefix/weekly-full-1.incr/2026-03-17T000000"),
			expected: BackupDestination("container/prefix/weekly-full-1"),
		},
		"full s3 backup returns unchanged": {
			dest:     BackupDestination("s3://bucket/prefix/cluster-2026-03-23-08:40:16-full"),
			expected: BackupDestination("s3://bucket/prefix/cluster-2026-03-23-08:40:16-full"),
		},
		"full gcs backup returns unchanged": {
			dest:     BackupDestination("gs://bucket/prefix/cluster-2026-03-23-08:40:16-full"),
			expected: BackupDestination("gs://bucket/prefix/cluster-2026-03-23-08:40:16-full"),
		},
		"empty destination": {
			dest:     BackupDestination(""),
			expected: BackupDestination(""),
		},
		"multiple .incr segments uses first occurrence": {
			dest:     BackupDestination("s3://bucket/prefix/base.incr/sub.incr/timestamp"),
			expected: BackupDestination("s3://bucket/prefix/base"),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result := tt.dest.IncrementalBaseDestination()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestDestination_IncrementalsDir(t *testing.T) {
	tests := map[string]struct {
		dest     BackupDestination
		expected string
	}{
		"incremental s3 backup": {
			dest:     BackupDestination("s3://bucket/prefix/weekly-full-1.incr/2026-03-17T000000"),
			expected: "s3://bucket/prefix/weekly-full-1.incr/",
		},
		"incremental gcs backup": {
			dest:     BackupDestination("gs://bucket/prefix/weekly-full-1.incr/2026-03-17T000000"),
			expected: "gs://bucket/prefix/weekly-full-1.incr/",
		},
		"incremental azure backup": {
			dest:     BackupDestination("container/prefix/weekly-full-1.incr/2026-03-17T000000"),
			expected: "container/prefix/weekly-full-1.incr/",
		},
		"full backup returns empty": {
			dest:     BackupDestination("s3://bucket/prefix/cluster-2026-03-23-08:40:16-full"),
			expected: "",
		},
		"empty destination": {
			dest:     BackupDestination(""),
			expected: "",
		},
		"multiple .incr segments uses first occurrence": {
			dest:     BackupDestination("s3://bucket/prefix/base.incr/sub.incr/timestamp"),
			expected: "s3://bucket/prefix/base.incr/",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result := tt.dest.IncrementalsDir()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestDestination_BackupName(t *testing.T) {
	tests := map[string]struct {
		dest     BackupDestination
		expected string
	}{
		"s3": {
			dest:     BackupDestination("s3://bucket/prefix/cluster-2026-03-23-08:40:16-full"),
			expected: "cluster-2026-03-23-08:40:16-full",
		},
		"s3 incremental": {
			dest:     BackupDestination("s3://bucket/prefix/cluster-2026-03-23-08:40:16-full.incr/cluster-2026-03-23-09:09:47-incr"),
			expected: "cluster-2026-03-23-09:09:47-incr",
		},
		"gcs": {
			dest:     BackupDestination("gs://bucket/prefix/cluster-2026-03-23-08:40:16-full"),
			expected: "cluster-2026-03-23-08:40:16-full",
		},
		"azure": {
			dest:     BackupDestination("container/prefix/cluster-2026-03-23-08:40:16-full"),
			expected: "cluster-2026-03-23-08:40:16-full",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result := tt.dest.BackupName()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestDestination_BucketAndPrefix(t *testing.T) {
	tests := map[string]struct {
		dest           BackupDestination
		expectedBucket string
		expectedPrefix string
	}{
		"s3": {
			dest:           BackupDestination("s3://bucket/prefix/cluster-2026-03-23-08:40:16-full"),
			expectedBucket: "bucket",
			expectedPrefix: "prefix/",
		},
		"s3 incremental": {
			dest:           BackupDestination("s3://bucket/prefix/cluster-2026-03-23-08:40:16-full.incr/cluster-2026-03-23-09:09:47-incr"),
			expectedBucket: "bucket",
			expectedPrefix: "prefix/cluster-2026-03-23-08:40:16-full.incr/",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			bucket, prefix := tt.dest.BucketAndPrefix()
			assert.Equal(t, tt.expectedBucket, bucket)
			assert.Equal(t, tt.expectedPrefix, prefix)
		})
	}
}

func TestPerconaServerMySQLBackupStatus_Equals(t *testing.T) {
	base := PerconaServerMySQLBackupStatus{
		Type:         BackupTypeFull,
		State:        BackupSucceeded,
		StateDesc:    "completed successfully",
		Destination:  BackupDestination("s3://bucket/prefix/backup-1"),
		Image:        "percona/xtrabackup:8.0",
		BackupSource: "cluster-mysql-0",
	}

	tests := map[string]struct {
		a        PerconaServerMySQLBackupStatus
		b        PerconaServerMySQLBackupStatus
		expected bool
	}{
		"all fields equal": {
			a:        base,
			b:        base,
			expected: true,
		},
		"both zero value": {
			a:        PerconaServerMySQLBackupStatus{},
			b:        PerconaServerMySQLBackupStatus{},
			expected: true,
		},
		"different Type": {
			a: base,
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.Type = BackupTypeIncremental
				return s
			}(),
			expected: false,
		},
		"different State": {
			a: base,
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.State = BackupRunning
				return s
			}(),
			expected: false,
		},
		"different StateDesc": {
			a: base,
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.StateDesc = "something else"
				return s
			}(),
			expected: false,
		},
		"different Destination": {
			a: base,
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.Destination = BackupDestination("gs://other-bucket/backup-2")
				return s
			}(),
			expected: false,
		},
		"different Image": {
			a: base,
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.Image = "percona/xtrabackup:8.4"
				return s
			}(),
			expected: false,
		},
		"different BackupSource": {
			a: base,
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.BackupSource = "cluster-mysql-1"
				return s
			}(),
			expected: false,
		},
		"different Conditions (missing ConditionBackupLeaseAcquired)": {
			a: base,
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.Conditions = []metav1.Condition{{Type: ConditionBackupLeaseAcquired, Status: metav1.ConditionTrue}}
				return s
			}(),
			expected: false,
		},
		"different Conditions (ConditionBackupLeaseAcquired different status)": {
			a: func() PerconaServerMySQLBackupStatus {
				s := base
				s.Conditions = []metav1.Condition{{Type: ConditionBackupLeaseAcquired, Status: metav1.ConditionFalse}}
				return s
			}(),
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.Conditions = []metav1.Condition{{Type: ConditionBackupLeaseAcquired, Status: metav1.ConditionTrue}}
				return s
			}(),
			expected: false,
		},
		"different Conditions (length different)": {
			a: func() PerconaServerMySQLBackupStatus {
				s := base
				s.Conditions = []metav1.Condition{
					{Type: ConditionBackupLeaseAcquired, Status: metav1.ConditionFalse},
					{Type: "SomeCondition", Status: metav1.ConditionFalse},
				}
				return s
			}(),
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.Conditions = []metav1.Condition{{Type: ConditionBackupLeaseAcquired, Status: metav1.ConditionTrue}}
				return s
			}(),
			expected: false,
		},
		"ignored fields differ (Storage and CompletedAt)": {
			a: base,
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.Storage = &BackupStorageSpec{}
				now := metav1.Now()
				s.CompletedAt = &now
				return s
			}(),
			expected: true,
		},
		"different Compressed": {
			a: base,
			b: func() PerconaServerMySQLBackupStatus {
				s := base
				s.Compressed = true
				return s
			}(),
			expected: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result := tt.a.Equals(&tt.b)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestPerconaServerMySQLBackup_IsCompressed(t *testing.T) {
	tests := map[string]struct {
		backup   *PerconaServerMySQLBackup
		storage  *BackupStorageSpec
		cluster  *PerconaServerMySQL
		expected bool
	}{
		"compress flag in backup spec args": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: &BackupContainerOptions{
						Args: BackupContainerArgs{
							Xtrabackup: []string{"--compress", "--compress-threads=4"},
						},
					},
				},
			},
			cluster:  &PerconaServerMySQL{},
			expected: true,
		},
		"compress flag with algorithm value": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: &BackupContainerOptions{
						Args: BackupContainerArgs{
							Xtrabackup: []string{"--compress=lz4"},
						},
					},
				},
			},
			cluster:  &PerconaServerMySQL{},
			expected: true,
		},
		"compress flag in storage args": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: nil,
				},
			},
			storage: &BackupStorageSpec{
				ContainerOptions: &BackupContainerOptions{
					Args: BackupContainerArgs{
						Xtrabackup: []string{"--compress"},
					},
				},
			},
			cluster:  &PerconaServerMySQL{},
			expected: true,
		},
		"spec args take precedence, no compress there": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: &BackupContainerOptions{
						Args: BackupContainerArgs{
							Xtrabackup: []string{"--some-other-flag"},
						},
					},
				},
			},
			storage: &BackupStorageSpec{
				ContainerOptions: &BackupContainerOptions{
					Args: BackupContainerArgs{
						Xtrabackup: []string{"--compress"},
					},
				},
			},
			cluster:  &PerconaServerMySQL{},
			expected: false,
		},
		"compress-threads alone does not count": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: &BackupContainerOptions{
						Args: BackupContainerArgs{
							Xtrabackup: []string{"--compress-threads=4"},
						},
					},
				},
			},
			cluster:  &PerconaServerMySQL{},
			expected: false,
		},
		"no container options": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{},
			},
			storage:  nil,
			cluster:  &PerconaServerMySQL{},
			expected: false,
		},
		"compress in mysql configuration xtrabackup section": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{},
			},
			cluster: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					MySQL: MySQLSpec{
						PodSpec: PodSpec{Configuration: "[mysqld]\nsome=val\n[xtrabackup]\ncompress=zstd\n"},
					},
				},
			},
			expected: true,
		},
		"compress in mysql configuration xtrabackup section with spaces": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{},
			},
			cluster: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					MySQL: MySQLSpec{
						PodSpec: PodSpec{Configuration: "[xtrabackup]\ncompress = lz4\n"},
					},
				},
			},
			expected: true,
		},
		"compress in mysql configuration with spaces inside section brackets": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{},
			},
			cluster: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					MySQL: MySQLSpec{
						PodSpec: PodSpec{Configuration: "[ xtrabackup ]\ncompress=zstd\n"},
					},
				},
			},
			expected: false,
		},
		"compress key without value in mysql configuration": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{},
			},
			cluster: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					MySQL: MySQLSpec{
						PodSpec: PodSpec{Configuration: "[xtrabackup]\ncompress=\n"},
					},
				},
			},
			expected: false,
		},
		"compress-threads alone in mysql configuration does not count": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{},
			},
			cluster: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					MySQL: MySQLSpec{
						PodSpec: PodSpec{Configuration: "[xtrabackup]\ncompress-threads=4\n"},
					},
				},
			},
			expected: false,
		},
		"compress in wrong section of mysql configuration": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{},
			},
			cluster: &PerconaServerMySQL{
				Spec: PerconaServerMySQLSpec{
					MySQL: MySQLSpec{
						PodSpec: PodSpec{Configuration: "[mysqld]\ncompress=zstd\n"},
					},
				},
			},
			expected: false,
		},
		"args take precedence over mysql configuration": {
			backup: &PerconaServerMySQLBackup{
				Spec: PerconaServerMySQLBackupSpec{
					ContainerOptions: &BackupContainerOptions{
						Args: BackupContainerArgs{
							Xtrabackup: []string{"--compress"},
						},
					},
				},
			},
			cluster:  &PerconaServerMySQL{},
			expected: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var status PerconaServerMySQLBackupStatus
			status.Compressed = tt.backup.IsCompressed(tt.storage, tt.cluster.Spec.MySQL.Configuration)
			assert.Equal(t, tt.expected, status.Compressed)
		})
	}
}

func TestLongNameLabels(t *testing.T) {
	name := strings.Repeat("a", 70)
	instance := strings.Repeat("a", 54) + "-0f5c6c4e"

	backup := &PerconaServerMySQLBackup{Name: name}
	restore := &PerconaServerMySQLRestore{Name: name}
	assert.Equal(t, instance, backup.Labels("xtrabackup", "backup")[naming.LabelInstance])
	assert.Equal(t, instance, restore.Labels("xtrabackup", "restore")[naming.LabelInstance])

	backup.Name, restore.Name = "backup1", "restore1"
	assert.Equal(t, "backup1", backup.Labels("xtrabackup", "backup")[naming.LabelInstance])
	assert.Equal(t, "restore1", restore.Labels("xtrabackup", "restore")[naming.LabelInstance])
}
