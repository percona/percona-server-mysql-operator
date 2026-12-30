package binlogserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"path"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/secret"
)

type Logger struct {
	Level string `json:"level,omitempty"`
	File  string `json:"file,omitempty"`
}

type ConnectionSSL struct {
	Mode    string `json:"mode,omitempty"`
	CA      string `json:"ca,omitempty"`
	CAPath  string `json:"capath,omitempty"`
	CRL     string `json:"crl,omitempty"`
	CRLPath string `json:"crlpath,omitempty"`
	Cert    string `json:"cert,omitempty"`
	Key     string `json:"key,omitempty"`
	Cipher  string `json:"cipher,omitempty"`
}

type ConnectionTLS struct {
	CipherSuites string `json:"ciphersuites,omitempty"`
	Version      string `json:"version,omitempty"`
}

type Connection struct {
	Host           string         `json:"host,omitempty"`
	Port           int32          `json:"port,omitempty"`
	User           string         `json:"user,omitempty"`
	Password       string         `json:"password,omitempty"`
	ConnectTimeout int32          `json:"connect_timeout,omitempty"`
	ReadTimeout    int32          `json:"read_timeout,omitempty"`
	WriteTimeout   int32          `json:"write_timeout,omitempty"`
	SSL            *ConnectionSSL `json:"ssl,omitempty"`
	TLS            *ConnectionTLS `json:"tls,omitempty"`
}

type ReplicationMode string

const (
	ReplicationModeGTID ReplicationMode = "gtid"
)

type Rewrite struct {
	BaseFileName string `json:"base_file_name,omitempty"`
	FileSize     string `json:"file_size,omitempty"`
}

type Replication struct {
	ServerID       int32           `json:"server_id,omitempty"`
	IdleTime       int32           `json:"idle_time,omitempty"`
	VerifyChecksum bool            `json:"verify_checksum,omitempty"`
	Mode           ReplicationMode `json:"mode,omitempty"`
	Rewrite        Rewrite         `json:"rewrite"`
}

// Instance is required by binlog server 0.5.0+.
type Instance struct {
	LocalSettingsPath string `json:"local_settings_path"`
}

type ReplicationSourceSSL struct {
	Cert string `json:"cert"`
	Key  string `json:"key"`
}

type ReplicationSourceAuthentication struct {
	User     string `json:"user"`
	Password string `json:"password"`
	Plugin   string `json:"plugin"`
}

// ReplicationSource is required by binlog server 0.5.0+.
type ReplicationSource struct {
	Port                   int32                           `json:"port"`
	ServerID               int32                           `json:"server_id"`
	ServerUUID             string                          `json:"server_uuid"`
	ReadTimeout            int32                           `json:"read_timeout"`
	WriteTimeout           int32                           `json:"write_timeout"`
	RequireSecureTransport bool                            `json:"require_secure_transport"`
	SSL                    *ReplicationSourceSSL           `json:"ssl,omitempty"`
	Authentication         ReplicationSourceAuthentication `json:"authentication"`
}

const ReplicationSourcePort = 3307

type Storage struct {
	Backend            string            `json:"backend,omitempty"`
	URI                string            `json:"uri,omitempty"`
	FsBufferDirectory  string            `json:"fs_buffer_directory,omitempty"`
	CheckpointSize     string            `json:"checkpoint_size,omitempty"`
	CheckpointInterval string            `json:"checkpoint_interval,omitempty"`
	Encryption         *EncryptionConfig `json:"encryption,omitempty"`
}

type Configuration struct {
	Instance          *Instance          `json:"instance,omitempty"`
	Logger            Logger             `json:"logger"`
	Connection        Connection         `json:"connection"`
	Replication       Replication        `json:"replication"`
	ReplicationSource *ReplicationSource `json:"replication_source,omitempty"`
	Keyring           *KeyringConfig     `json:"keyring,omitempty"`
	Storage           Storage            `json:"storage"`
}

// KeyringConfig is the top-level keyring section. It is needed both to encrypt
// new binlog files and to read already encrypted ones, so it is written even
// when storage encryption is disabled.
type KeyringConfig struct {
	URI string `json:"uri,omitempty"`
}

type EncryptionConfig struct {
	Format string `json:"format,omitempty"`
	KekID  string `json:"kek_id,omitempty"`
	Cipher string `json:"cipher,omitempty"`
}

var ErrNoCredentials = errors.New("no binlog server credentials")

func GetConfiguration(ctx context.Context, cl client.Client, cr *apiv1.PerconaServerMySQL, spec *apiv1.BinlogServerSpec) (Configuration, error) {
	s3 := spec.Storage.S3

	if s3 == nil || len(s3.CredentialsSecret) == 0 {
		return Configuration{}, ErrNoCredentials
	}

	s3Secret := corev1.Secret{
		Name:      spec.Storage.S3.CredentialsSecret,
		Namespace: cr.Namespace,
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(&s3Secret), &s3Secret); err != nil {
		return Configuration{}, errors.Wrap(err, "get s3 credentials secret")
	}

	accessKey := s3Secret.Data[secret.CredentialsAWSAccessKey]
	secretKey := s3Secret.Data[secret.CredentialsAWSSecretKey]

	s3Uri, err := s3URI(*s3, accessKey, secretKey)
	if err != nil {
		return Configuration{}, errors.Wrap(err, "get s3 uri")
	}

	replPass, err := k8s.UserPassword(ctx, cl, cr, apiv1.UserReplication)
	if err != nil {
		return Configuration{}, errors.Wrap(err, "get replication password")
	}
	verifyChecksum := true
	if spec.VerifyChecksum != nil {
		verifyChecksum = *spec.VerifyChecksum
	}

	keyringCfg, encryptionCfg, err := getKeyringAndEncryptionConfig(ctx, cl, cr, spec)
	if err != nil {
		return Configuration{}, errors.Wrap(err, "get keyring and encryption config")
	}

	cfg := Configuration{
		Logger: Logger{
			Level: spec.LogLevel,
			File:  "/dev/stdout",
		},
		Connection: Connection{
			Host:           fmt.Sprintf("%s.%s", mysql.PrimaryServiceName(cr), cr.Namespace),
			Port:           3306,
			User:           string(apiv1.UserReplication),
			Password:       replPass,
			ConnectTimeout: spec.ConnectTimeout,
			WriteTimeout:   spec.WriteTimeout,
			ReadTimeout:    spec.ReadTimeout,
			SSL:            binlogServerSSLConfig(spec.SSLMode),
		},
		Keyring: keyringCfg,
		Replication: Replication{
			Mode:           ReplicationModeGTID,
			ServerID:       spec.ServerID,
			IdleTime:       spec.IdleTime,
			VerifyChecksum: verifyChecksum,
			Rewrite: Rewrite{
				BaseFileName: "binlog",
				FileSize:     spec.RewriteFileSize,
			},
		},
		Storage: Storage{
			Backend:            "s3",
			URI:                s3Uri,
			CheckpointSize:     spec.CheckpointSize,
			CheckpointInterval: spec.CheckpointInterval,
			FsBufferDirectory:  BufferMountPath,
			Encryption:         encryptionCfg,
		},
	}

	if cr.CompareVersion("1.4.0") >= 0 {
		cfg.Instance = &Instance{LocalSettingsPath: BufferMountPath}
		cfg.ReplicationSource = replicationSourceConfig(cr, spec, replPass)
	}

	return cfg, nil
}

// replicationSourceConfig configures the listener binlog server 0.5.0+ always
// starts in pull mode on all interfaces. The operator doesn't use it, so its
// password is derived from the replication one and known to no client.
func replicationSourceConfig(cr *apiv1.PerconaServerMySQL, spec *apiv1.BinlogServerSpec, replPass string) *ReplicationSource {
	rs := &ReplicationSource{
		Port:         ReplicationSourcePort,
		ServerID:     spec.ServerID,
		ServerUUID:   uuid.NewSHA1(uuid.NameSpaceOID, []byte(cr.Namespace+"/"+Name(cr))).String(),
		ReadTimeout:  spec.ReadTimeout,
		WriteTimeout: spec.WriteTimeout,
		Authentication: ReplicationSourceAuthentication{
			User:     string(apiv1.UserReplication),
			Password: fmt.Sprintf("%x", sha256.Sum256([]byte("binlog-server-source:"+replPass))),
			Plugin:   "caching_sha2_password",
		},
	}
	if !sslDisabled(spec) {
		rs.RequireSecureTransport = true
		rs.SSL = &ReplicationSourceSSL{
			Cert: path.Join(TLSMountPath, "tls.crt"),
			Key:  path.Join(TLSMountPath, "tls.key"),
		}
	}
	return rs
}

func getKeyringAndEncryptionConfig(
	ctx context.Context,
	cl client.Client,
	cr *apiv1.PerconaServerMySQL,
	spec *apiv1.BinlogServerSpec,
) (*KeyringConfig, *EncryptionConfig, error) {
	sel := spec.KeyringSecret
	if sel == nil {
		if spec.Storage.Encryption != nil {
			return nil, nil, errors.New("keyring secret is required when storage encryption is configured")
		}
		return nil, nil, nil
	}

	keyring, err := getAndCheckKeyringSecret(ctx, cl, sel.Key, sel.Name, cr.Namespace)
	if err != nil {
		return nil, nil, errors.Wrap(err, "get and check keyring secret")
	}

	keyringCfg := &KeyringConfig{
		URI: fmt.Sprintf("file://%s/%s", keyringMountPath, sel.Key),
	}

	if spec.Storage.Encryption == nil {
		return keyringCfg, nil, nil
	}

	kekID := spec.Storage.Encryption.KekID
	if kekID == "" {
		kekID = keyring.Keys[0].Id
	} else if keyring.FindKey(kekID) == nil {
		return nil, nil, errors.Errorf("keyring secret %q does not contain a key with ID %q", sel.Name, kekID)
	}

	return keyringCfg, &EncryptionConfig{
		Format: "generic", // only this format is supported for now
		KekID:  kekID,
		Cipher: spec.Storage.Encryption.Cipher,
	}, nil
}

func getAndCheckKeyringSecret(
	ctx context.Context,
	cl client.Client,
	secretKey,
	secretName, namespace string,
) (*Keyring, error) {
	secret := corev1.Secret{}
	if err := cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: secretName}, &secret); err != nil {
		return nil, errors.Wrap(err, "get keyring secret")
	}

	data, ok := secret.Data[secretKey]
	if !ok {
		return nil, errors.Errorf("key %q not found in keyring secret %q", secretKey, secretName)
	}

	keyring, err := DecodeKeyring(data)
	if err != nil {
		return nil, errors.Wrap(err, "decode keyring")
	}

	return &keyring, nil
}

func decodeKeyringStrict(data []byte) (Keyring, error) {
	var keyring Keyring
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&keyring); err != nil {
		return Keyring{}, errors.Wrap(err, "unmarshal keyring")
	}
	return keyring, nil
}

func s3URI(s3 apiv1.BackupStorageS3Spec, accessKey, secretKey []byte) (string, error) {
	bucket := string(s3.Bucket)
	if len(s3.Region) > 0 {
		bucket = fmt.Sprintf("%s.%s", s3.Bucket, s3.Region)
	}
	encodedAccessKey := url.QueryEscape(string(accessKey))
	encodedSecretKey := url.QueryEscape(string(secretKey))
	uri := fmt.Sprintf("s3://%s:%s@%s", encodedAccessKey, encodedSecretKey, bucket)
	if len(s3.EndpointURL) != 0 {
		protocol, host, err := parseEndpointURL(s3.EndpointURL)
		if err != nil {
			return "", errors.Wrap(err, "parse endpoint URL")
		}
		uri = fmt.Sprintf("%s://%s:%s@%s/%s", protocol, encodedAccessKey, encodedSecretKey, host, s3.Bucket)
	}
	if len(s3.Prefix) > 0 {
		uri += fmt.Sprintf("/%s", s3.Prefix)
	}

	return uri, nil
}

// parseEndpointURL extracts the protocol and host from an endpoint URL.
// Expected formats: "s3://s3.amazonaws.com", "https://minio-service:9000"
func parseEndpointURL(endpointURL string) (protocol, host string, err error) {
	u, err := url.Parse(endpointURL)
	if err != nil {
		return "", "", fmt.Errorf("parse endpoint URL %q: %w", endpointURL, err)
	}
	if u.Host == "" {
		return "", "", fmt.Errorf("endpoint URL %q must include protocol and host (e.g. s3://... or https://...)", endpointURL)
	}
	return u.Scheme, u.Host, nil
}

func binlogServerSSLConfig(sslMode string) *ConnectionSSL {
	ssl := &ConnectionSSL{Mode: sslMode}
	if sslMode != "disabled" {
		ssl.CA = path.Join(TLSMountPath, "ca.crt")
		ssl.Cert = path.Join(TLSMountPath, "tls.crt")
		ssl.Key = path.Join(TLSMountPath, "tls.key")
	}
	return ssl
}
