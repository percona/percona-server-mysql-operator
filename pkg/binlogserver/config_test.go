package binlogserver

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/secret"
)

func newConfigTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func TestGetConfigurationEncryption(t *testing.T) {
	cr := newTestCR("cluster", "ns")
	spec := cr.Spec.Backup.PiTR.BinlogServer
	spec.Storage.S3.Bucket = "binlogs"
	spec.Storage.S3.Region = "us-east-1"
	spec.KeyringSecret = &apiv1.BinlogServerKeyringSecretSelector{
		Name: "keyring-secret",
		Key:  "keyring.json",
	}
	spec.Storage.Encryption = &apiv1.BinlogServerStorageEncryptionSpec{
		Cipher: "AES-256-CTR",
	}

	cl := newConfigTestClient(t,
		&corev1.Secret{
			Name: "s3-creds-secret", Namespace: "ns",
			Data: map[string][]byte{
				secret.CredentialsAWSAccessKey: []byte("access-key"),
				secret.CredentialsAWSSecretKey: []byte("secret-key"),
			},
		},
		&corev1.Secret{
			Name: cr.InternalSecretName(), Namespace: "ns",
			Data: map[string][]byte{
				string(apiv1.UserReplication): []byte("replication-pass"),
			},
		},
		&corev1.Secret{
			Name: "keyring-secret", Namespace: "ns",
			Data: map[string][]byte{
				"keyring.json": []byte(`{"version":1,"keys":[{"id":"alpha","cipher":"AES-256-ECB","data_hex":"0000000000000000000000000000000000000000000000000000000000000000"}]}`),
			},
		},
	)

	cfg, err := GetConfiguration(t.Context(), cl, cr, spec)
	require.NoError(t, err)
	require.NotNil(t, cfg.Keyring)
	assert.Equal(t, &KeyringConfig{
		URI: "file:///etc/binlog_server/keyring/keyring.json",
	}, cfg.Keyring)
	require.NotNil(t, cfg.Storage.Encryption)
	assert.Equal(t, &EncryptionConfig{
		Format: "generic",
		KekID:  "alpha",
		Cipher: "AES-256-CTR",
	}, cfg.Storage.Encryption)

	// disabling encryption for new files must keep the keyring, the storage may
	// still hold binlogs encrypted before it was disabled
	spec.Storage.Encryption = nil

	cfg, err = GetConfiguration(t.Context(), cl, cr, spec)
	require.NoError(t, err)
	assert.Nil(t, cfg.Storage.Encryption)
	require.NotNil(t, cfg.Keyring)
	assert.Equal(t, &KeyringConfig{
		URI: "file:///etc/binlog_server/keyring/keyring.json",
	}, cfg.Keyring)
}

func TestGetConfigurationEncryptionWithoutKeyring(t *testing.T) {
	cr := newTestCR("cluster", "ns")
	spec := cr.Spec.Backup.PiTR.BinlogServer
	spec.Storage.Encryption = &apiv1.BinlogServerStorageEncryptionSpec{
		Cipher: "AES-256-CTR",
	}

	keyringCfg, encryptionCfg, err := getKeyringAndEncryptionConfig(t.Context(), newConfigTestClient(t), cr, spec)
	require.ErrorContains(t, err, "keyring secret is required when storage encryption is configured")
	assert.Nil(t, keyringCfg)
	assert.Nil(t, encryptionCfg)
}

func TestGetConfigurationEncryptionValidation(t *testing.T) {
	cr := newTestCR("cluster", "ns")
	spec := cr.Spec.Backup.PiTR.BinlogServer
	spec.KeyringSecret = &apiv1.BinlogServerKeyringSecretSelector{
		Name: "keyring-secret",
		Key:  "keyring.json",
	}
	spec.Storage.Encryption = &apiv1.BinlogServerStorageEncryptionSpec{
		Cipher: "AES-256-CTR",
	}

	tests := map[string]struct {
		keyringData   map[string][]byte
		expectedError string
	}{
		"missing key": {
			keyringData:   map[string][]byte{"other.json": []byte(`{"version":1,"keys":[{"id":"alpha"}]}`)},
			expectedError: `key "keyring.json" not found`,
		},
		"unknown field": {
			keyringData:   map[string][]byte{"keyring.json": []byte(`{"version":1,"unknown":true,"keys":[{"id":"alpha"}]}`)},
			expectedError: "decode keyring",
		},
		"empty keyring": {
			keyringData:   map[string][]byte{"keyring.json": []byte(`{"version":1,"keys":[]}`)},
			expectedError: "keyring must contain at least one key",
		},
		"empty key ID": {
			keyringData:   map[string][]byte{"keyring.json": []byte(`{"version":1,"keys":[{"id":"","cipher":"AES-256-CBC","data_hex":"00"}]}`)},
			expectedError: "keyring contains a key with empty ID",
		},
		"empty cipher": {
			keyringData:   map[string][]byte{"keyring.json": []byte(`{"version":1,"keys":[{"id":"alpha","cipher":"","data_hex":"00"}]}`)},
			expectedError: "keyring contains a key with empty cipher",
		},
		"malformed cipher": {
			keyringData:   map[string][]byte{"keyring.json": []byte(`{"version":1,"keys":[{"id":"alpha","cipher":"AES-256","data_hex":"00"}]}`)},
			expectedError: `keyring key "alpha": unsupported cipher "AES-256", expected AES-<128|192|256>-<mode>`,
		},
		"unsupported key size": {
			keyringData:   map[string][]byte{"keyring.json": []byte(`{"version":1,"keys":[{"id":"alpha","cipher":"AES-512-CBC","data_hex":"00"}]}`)},
			expectedError: `keyring key "alpha": unsupported AES key size in cipher "AES-512-CBC"`,
		},
		"unsupported KEK cipher mode": {
			keyringData:   map[string][]byte{"keyring.json": []byte(`{"version":1,"keys":[{"id":"alpha","cipher":"AES-256-OFB","data_hex":"00"}]}`)},
			expectedError: `keyring key "alpha": unsupported KEK cipher mode "OFB", supported modes are ECB, CBC, CTR, GCM`,
		},
		"second key is invalid": {
			keyringData:   map[string][]byte{"keyring.json": []byte(`{"version":1,"keys":[{"id":"alpha","cipher":"AES-256-CBC","data_hex":"00"},{"id":"beta","cipher":"AES-256-XTS","data_hex":"00"}]}`)},
			expectedError: `keyring key "beta": unsupported KEK cipher mode "XTS"`,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cl := newConfigTestClient(t,
				&corev1.Secret{
					Name: "keyring-secret", Namespace: "ns",
					Data: tt.keyringData,
				},
			)

			keyringCfg, encryptionCfg, err := getKeyringAndEncryptionConfig(t.Context(), cl, cr, spec)
			require.ErrorContains(t, err, tt.expectedError)
			assert.Nil(t, keyringCfg)
			assert.Nil(t, encryptionCfg)
		})
	}
}

func TestGetConfigurationInstanceAndReplicationSource(t *testing.T) {
	objs := func(cr *apiv1.PerconaServerMySQL) []client.Object {
		return []client.Object{
			&corev1.Secret{
				Name: "s3-creds-secret", Namespace: "ns",
				Data: map[string][]byte{
					secret.CredentialsAWSAccessKey: []byte("access-key"),
					secret.CredentialsAWSSecretKey: []byte("secret-key"),
				},
			},
			&corev1.Secret{
				Name: cr.InternalSecretName(), Namespace: "ns",
				Data: map[string][]byte{
					string(apiv1.UserReplication): []byte("replication-pass"),
				},
			},
		}
	}

	tests := map[string]struct {
		crVersion string
		sslMode   string
		expected  *ReplicationSource
	}{
		"ssl enabled": {
			sslMode: "verify_identity",
			expected: &ReplicationSource{
				Port:                   ReplicationSourcePort,
				ServerID:               100,
				ServerUUID:             "168842d6-49c7-5eed-a19c-565130b459bd",
				ReadTimeout:            30,
				WriteTimeout:           30,
				RequireSecureTransport: true,
				SSL: &ReplicationSourceSSL{
					Cert: "/etc/mysql/mysql-tls-secret/tls.crt",
					Key:  "/etc/mysql/mysql-tls-secret/tls.key",
				},
				Authentication: ReplicationSourceAuthentication{
					User:     "replication",
					Password: "e27858cf49778532fe7fad48e84020dbd872b7f924b033235f67deb3054e5495",
					Plugin:   "caching_sha2_password",
				},
			},
		},
		"ssl disabled": {
			sslMode: "disabled",
			expected: &ReplicationSource{
				Port:         ReplicationSourcePort,
				ServerID:     100,
				ServerUUID:   "168842d6-49c7-5eed-a19c-565130b459bd",
				ReadTimeout:  30,
				WriteTimeout: 30,
				Authentication: ReplicationSourceAuthentication{
					User:     "replication",
					Password: "e27858cf49778532fe7fad48e84020dbd872b7f924b033235f67deb3054e5495",
					Plugin:   "caching_sha2_password",
				},
			},
		},
		"crVersion before 1.4.0": {
			crVersion: "1.3.0",
			sslMode:   "verify_identity",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newTestCR("cluster", "ns")
			if tt.crVersion != "" {
				cr.Spec.CRVersion = tt.crVersion
			}
			spec := cr.Spec.Backup.PiTR.BinlogServer
			spec.SSLMode = tt.sslMode
			spec.SetDefaults()

			cfg, err := GetConfiguration(t.Context(), newConfigTestClient(t, objs(cr)...), cr, spec)
			require.NoError(t, err)

			if tt.expected == nil {
				assert.Nil(t, cfg.Instance)
				assert.Nil(t, cfg.ReplicationSource)

				data, err := json.Marshal(cfg)
				require.NoError(t, err)
				assert.NotContains(t, string(data), `"instance"`)
				assert.NotContains(t, string(data), `"replication_source"`)
				return
			}

			assert.Equal(t, &Instance{LocalSettingsPath: BufferMountPath}, cfg.Instance)
			assert.Equal(t, tt.expected, cfg.ReplicationSource)
		})
	}
}
