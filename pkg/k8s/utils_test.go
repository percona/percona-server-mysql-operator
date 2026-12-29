package k8s

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/testutil"
	"github.com/percona/percona-server-mysql-operator/pkg/version"
)

func TestEnsureService(t *testing.T) {
	scheme := runtime.NewScheme()
	err := corev1.AddToScheme(scheme)
	require.NoError(t, err)
	err = apiv1.AddToScheme(scheme)
	require.NoError(t, err)

	tests := map[string]struct {
		cr          *apiv1.PerconaServerMySQL
		svc         *corev1.Service
		existingSvc *corev1.Service
		saveOldMeta bool
		expectError bool
		validate    func(t *testing.T, cl client.Client, svc *corev1.Service)
	}{
		"no ignore annotations or labels, saveOldMeta false": {
			cr: &apiv1.PerconaServerMySQL{
				Name:      "test-cr",
				Namespace: "default",
				UID:       types.UID("test-uid"),
				Spec:      apiv1.PerconaServerMySQLSpec{},
			},
			svc: &corev1.Service{
				Name:      "test-service",
				Namespace: "default",
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 3306, Name: "mysql"},
					},
				},
			},
			saveOldMeta: false,
			expectError: false,
			validate: func(t *testing.T, cl client.Client, svc *corev1.Service) {
				result := &corev1.Service{}
				err := cl.Get(context.Background(), types.NamespacedName{
					Name: svc.Name, Namespace: svc.Namespace,
				}, result)
				assert.NoError(t, err)
				assert.Equal(t, "test-service", result.Name)
				assert.Equal(t, "default", result.Namespace)
				assert.NotEmpty(t, result.GetAnnotations()["percona.com/last-config-hash"])
			},
		},
		"service doesn't exist - creates new service": {
			cr: &apiv1.PerconaServerMySQL{
				Name:      "test-cr",
				Namespace: "default",
				UID:       types.UID("test-uid"),
				Spec: apiv1.PerconaServerMySQLSpec{
					IgnoreAnnotations: []string{"ignore.me"},
				},
			},
			svc: &corev1.Service{
				Name:      "new-service",
				Namespace: "default",
				Annotations: map[string]string{
					"new": "annotation",
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 3306, Name: "mysql"},
					},
				},
			},
			saveOldMeta: true,
			expectError: false,
			validate: func(t *testing.T, cl client.Client, svc *corev1.Service) {
				result := &corev1.Service{}
				err := cl.Get(context.Background(), types.NamespacedName{
					Name: svc.Name, Namespace: svc.Namespace,
				}, result)
				assert.NoError(t, err)
				assert.Equal(t, "new-service", result.Name)
				assert.Contains(t, result.GetAnnotations(), "new")
			},
		},
		"service exists - preserves old metadata when saveOldMeta is true": {
			cr: &apiv1.PerconaServerMySQL{
				Name:      "test-cr",
				Namespace: "default",
				UID:       types.UID("test-uid"),
				Spec:      apiv1.PerconaServerMySQLSpec{},
			},
			svc: &corev1.Service{
				Name:      "existing-service",
				Namespace: "default",
				Annotations: map[string]string{
					"new": "annotation",
				},
				Labels: map[string]string{
					"new": "label",
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 3306, Name: "mysql"},
					},
				},
			},
			existingSvc: &corev1.Service{
				Name:      "existing-service",
				Namespace: "default",
				Annotations: map[string]string{
					"old": "annotation",
				},
				Labels: map[string]string{
					"old": "label",
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 80, Name: "http"},
					},
				},
			},
			saveOldMeta: true,
			expectError: false,
			validate: func(t *testing.T, cl client.Client, svc *corev1.Service) {
				result := &corev1.Service{}
				err := cl.Get(context.Background(), types.NamespacedName{
					Name: svc.Name, Namespace: svc.Namespace,
				}, result)
				assert.NoError(t, err)
				assert.Contains(t, result.GetAnnotations(), "old")
				assert.Contains(t, result.GetAnnotations(), "new")
				assert.Contains(t, result.GetLabels(), "old")
				assert.Contains(t, result.GetLabels(), "new")
			},
		},
		"service exists - dont preserve old metadata when saveOldMeta is true": {
			cr: &apiv1.PerconaServerMySQL{
				Name:      "test-cr",
				Namespace: "default",
				UID:       types.UID("test-uid"),
				Spec:      apiv1.PerconaServerMySQLSpec{},
			},
			svc: &corev1.Service{
				Name:      "existing-service",
				Namespace: "default",
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 3306, Name: "mysql"},
					},
				},
			},
			existingSvc: &corev1.Service{
				Name:      "existing-service",
				Namespace: "default",
				Annotations: map[string]string{
					"old": "annotation",
				},
				Labels: map[string]string{
					"old": "label",
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 80, Name: "http"},
					},
				},
			},
			saveOldMeta: false,
			expectError: false,
			validate: func(t *testing.T, cl client.Client, svc *corev1.Service) {
				result := &corev1.Service{}
				err := cl.Get(context.Background(), types.NamespacedName{
					Name: svc.Name, Namespace: svc.Namespace,
				}, result)
				assert.NoError(t, err)
				assert.NotContains(t, result.GetAnnotations(), "old")
				assert.NotContains(t, result.GetLabels(), "old")
			},
		},
		"service exists - handles ignored annotations": {
			cr: &apiv1.PerconaServerMySQL{
				Name:      "test-cr",
				Namespace: "default",
				UID:       types.UID("test-uid"),
				Spec: apiv1.PerconaServerMySQLSpec{
					IgnoreAnnotations: []string{"ignore.annotation"},
				},
			},
			svc: &corev1.Service{
				Name:      "service-with-ignored",
				Namespace: "default",
				Annotations: map[string]string{
					"keep": "this",
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 3306, Name: "mysql"},
					},
				},
			},
			existingSvc: &corev1.Service{
				Name:      "service-with-ignored",
				Namespace: "default",
				Annotations: map[string]string{
					"ignore.annotation": "should-be-kept",
					"remove":            "this",
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 80, Name: "http"},
					},
				},
			},
			saveOldMeta: false,
			expectError: false,
			validate: func(t *testing.T, cl client.Client, svc *corev1.Service) {
				result := &corev1.Service{}
				err := cl.Get(context.Background(), types.NamespacedName{
					Name: svc.Name, Namespace: svc.Namespace,
				}, result)
				assert.NoError(t, err)
				assert.Contains(t, result.GetAnnotations(), "ignore.annotation")
				assert.Contains(t, result.GetAnnotations(), "keep")
				assert.NotContains(t, result.GetAnnotations(), "remove")
			},
		},
		"service exists - handles ignored labels": {
			cr: &apiv1.PerconaServerMySQL{
				Name:      "test-cr",
				Namespace: "default",
				UID:       types.UID("test-uid"),
				Spec: apiv1.PerconaServerMySQLSpec{
					IgnoreLabels: []string{"ignore.label"},
				},
			},
			svc: &corev1.Service{
				Name:      "service-with-ignored-labels",
				Namespace: "default",
				Labels: map[string]string{
					"keep": "this",
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 3306, Name: "mysql"},
					},
				},
			},
			existingSvc: &corev1.Service{
				Name:      "service-with-ignored-labels",
				Namespace: "default",
				Labels: map[string]string{
					"ignore.label": "should-be-kept",
					"remove":       "this",
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 80, Name: "http"},
					},
				},
			},
			saveOldMeta: false,
			expectError: false,
			validate: func(t *testing.T, cl client.Client, svc *corev1.Service) {
				result := &corev1.Service{}
				err := cl.Get(context.Background(), types.NamespacedName{
					Name: svc.Name, Namespace: svc.Namespace,
				}, result)
				assert.NoError(t, err)
				assert.Contains(t, result.GetLabels(), "ignore.label")
				assert.Contains(t, result.GetLabels(), "keep")
				assert.NotContains(t, result.GetLabels(), "remove")
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var objects []client.Object
			if tt.existingSvc != nil {
				objects = append(objects, tt.existingSvc)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			err := EnsureService(context.Background(), fakeClient, tt.cr, tt.svc, scheme, tt.saveOldMeta)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				if tt.validate != nil {
					tt.validate(t, fakeClient, tt.svc)
				}
			}
		})
	}
}

func TestEqualMetadata(t *testing.T) {
	tests := []struct {
		name   string
		input  []metav1.ObjectMeta
		output bool
	}{
		{
			name:   "empty input",
			output: true,
		},
		{
			name: "single input",
			input: []metav1.ObjectMeta{
				{Name: "meta"},
			},
			output: true,
		},
		{
			name: "equal",
			input: []metav1.ObjectMeta{
				{
					Name:                       "equal-meta1",
					GenerateName:               "equal-",
					Namespace:                  "test",
					DeletionGracePeriodSeconds: new(int64),
					Labels: map[string]string{
						"test-label": "test-value",
					},
					Annotations: map[string]string{
						"test-annotation": "test-value",
					},
					Finalizers: []string{
						"test-fin-1",
					},
				},
				{
					Name:                       "equal-meta1",
					GenerateName:               "equal-",
					Namespace:                  "test",
					DeletionGracePeriodSeconds: new(int64),
					Labels: map[string]string{
						"test-label": "test-value",
					},
					Annotations: map[string]string{
						"test-annotation":                        "test-value",
						naming.AnnotationLastConfigHash.String(): "true",
					},
					Finalizers: []string{
						"test-fin-1",
					},

					UID:             "uid1",
					ResourceVersion: "resourceVer1",
					Generation:      1,
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-time.Second),
					},
					DeletionTimestamp: &metav1.Time{
						Time: time.Now().Add(time.Second),
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "apiVersion1",
						},
					},
					ManagedFields: []metav1.ManagedFieldsEntry{
						{
							APIVersion: "apiVersion1",
						},
					},
				},
				{
					Name:                       "equal-meta1",
					GenerateName:               "equal-",
					Namespace:                  "test",
					DeletionGracePeriodSeconds: new(int64),
					Labels: map[string]string{
						"test-label": "test-value",
					},
					Annotations: map[string]string{
						"test-annotation":                        "test-value",
						naming.AnnotationLastConfigHash.String(): "false",
					},
					Finalizers: []string{
						"test-fin-1",
					},

					UID:             "uid2",
					ResourceVersion: "resourceVer2",
					Generation:      2,
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(time.Second),
					},
					DeletionTimestamp: &metav1.Time{
						Time: time.Now().Add(-time.Second),
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "apiVersion2",
						},
					},
					ManagedFields: []metav1.ManagedFieldsEntry{
						{
							APIVersion: "apiVersion2",
						},
					},
				},
			},
			output: true,
		},
		{
			name: "different names",
			input: []metav1.ObjectMeta{
				{Name: "equal-meta1"},
				{Name: "equal-meta2"},
			},
		},
		{
			name: "different generateName",
			input: []metav1.ObjectMeta{
				{GenerateName: "equal-"},
				{GenerateName: "equal2-"},
			},
		},
		{
			name: "different namespaces",
			input: []metav1.ObjectMeta{
				{Namespace: "ns"},
				{Namespace: "ns2"},
			},
		},
		{
			name: "different deletionGracePeriodSeconds",
			input: []metav1.ObjectMeta{
				{},
				{DeletionGracePeriodSeconds: new(int64)},
			},
		},
		{
			name: "different labels",
			input: []metav1.ObjectMeta{
				{Labels: map[string]string{"test-label": "test-value"}},
				{Labels: map[string]string{"test-label": "test-value2"}},
			},
		},
		{
			name: "different annotations",
			input: []metav1.ObjectMeta{
				{Annotations: map[string]string{"test-annotation": "test-value"}},
				{Annotations: map[string]string{"test-annotation": "test-value2"}},
			},
		},
		{
			name: "different finalizers",
			input: []metav1.ObjectMeta{
				{Finalizers: []string{"test-fin-1"}},
				{Finalizers: []string{"test-fin-2"}},
			},
		},
		{
			name: "nil and empty annotations",
			input: []metav1.ObjectMeta{
				{Annotations: nil},
				{Annotations: map[string]string{}},
			},
			output: true,
		},
		{
			name: "nil and empty labels",
			input: []metav1.ObjectMeta{
				{Labels: nil},
				{Labels: map[string]string{}},
			},
			output: true,
		},
	}

	for _, tt := range tests {
		t.Run(t.Name(), func(t *testing.T) {
			result := EqualMetadata(tt.input...)
			if result != tt.output {
				t.Errorf("Expected %v, got %v", tt.output, result)
			}
		})
	}
}

func TestSetCRVersion(t *testing.T) {
	ctx := context.Background()

	t.Run("CRVersion is already set", func(t *testing.T) {
		cr := &apiv1.PerconaServerMySQL{
			Name:      "cr-version-1",
			Namespace: "default",
			Spec: apiv1.PerconaServerMySQLSpec{
				CRVersion: version.Version(),
			},
		}

		cl := testutil.BuildFakeClient(cr)

		err := setCRVersion(ctx, cl, cr)
		require.NoError(t, err)

		assert.Equal(t, version.Version(), cr.Spec.CRVersion)
	})

	t.Run("CRVersion is empty and gets patched", func(t *testing.T) {
		cr := &apiv1.PerconaServerMySQL{
			Name:      "cr-version-2",
			Namespace: "default",
			Spec: apiv1.PerconaServerMySQLSpec{
				CRVersion: "",
			},
		}

		cl := testutil.BuildFakeClient(cr)

		err := setCRVersion(ctx, cl, cr)
		require.NoError(t, err)

		var updated apiv1.PerconaServerMySQL
		err = cl.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, &updated)
		require.NoError(t, err)
		assert.Equal(t, version.Version(), updated.Spec.CRVersion)
	})

	t.Run("Patch fails because object does not exist", func(t *testing.T) {
		cr := &apiv1.PerconaServerMySQL{
			Name:      "cr-version-3",
			Namespace: "default",
			Spec: apiv1.PerconaServerMySQLSpec{
				CRVersion: "",
			},
		}

		cl := testutil.BuildFakeClient()

		err := setCRVersion(ctx, cl, cr)
		assert.Error(t, err)
		assert.Equal(t, "patch CR version: perconaservermysqls.ps.percona.com \"cr-version-3\" not found", err.Error())
	})
}

func TestEnsureObjectWithHash(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	cr := &apiv1.PerconaServerMySQL{
		Name:      "test-cr",
		Namespace: "default",
		UID:       types.UID("test-uid"),
		Spec: apiv1.PerconaServerMySQLSpec{
			CRVersion: version.Version(),
		},
	}

	t.Run("creates object when it does not exist", func(t *testing.T) {
		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(cr).
			Build()

		secret := &corev1.Secret{
			APIVersion: "v1",
			Kind:       "Secret",
			Name:       "test-secret",
			Namespace:  "default",
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"key": []byte("value")},
		}

		err := EnsureObjectWithHash(context.Background(), cl, cr, secret, scheme)
		require.NoError(t, err)

		// Verify the secret was created
		got := &corev1.Secret{}
		err = cl.Get(context.Background(), types.NamespacedName{Name: "test-secret", Namespace: "default"}, got)
		require.NoError(t, err)
		assert.Equal(t, []byte("value"), got.Data["key"])
		// Verify hash annotation was set
		assert.NotEmpty(t, got.Annotations[naming.AnnotationLastConfigHash.String()])
	})

	t.Run("skips update when nothing changed", func(t *testing.T) {
		// First, compute the hash for the secret data
		secret := &corev1.Secret{
			Name:      "test-secret",
			Namespace: "default",
			Type:      corev1.SecretTypeOpaque,
			Data:      map[string][]byte{"key": []byte("value")},
		}
		hash, err := ObjectHash(secret)
		require.NoError(t, err)

		existingSecret := &corev1.Secret{
			Name:      "test-secret",
			Namespace: "default",
			Annotations: map[string]string{
				naming.AnnotationLastConfigHash.String(): hash,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "ps.percona.com/v1",
					Kind:               "PerconaServerMySQL",
					Name:               "test-cr",
					UID:                types.UID("test-uid"),
					Controller:         new(true),
					BlockOwnerDeletion: new(true),
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{"key": []byte("value")},
		}

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(cr, existingSecret).
			Build()

		desired := &corev1.Secret{
			Name:      "test-secret",
			Namespace: "default",
			Type:      corev1.SecretTypeOpaque,
			Data:      map[string][]byte{"key": []byte("value")},
		}

		err = EnsureObjectWithHash(context.Background(), cl, cr, desired, scheme)
		require.NoError(t, err)

		// Verify ResourceVersion didn't change (no update was made)
		got := &corev1.Secret{}
		err = cl.Get(context.Background(), types.NamespacedName{Name: "test-secret", Namespace: "default"}, got)
		require.NoError(t, err)
		assert.Equal(t, existingSecret.ResourceVersion, got.ResourceVersion)
	})

	t.Run("updates when data changes", func(t *testing.T) {
		// Compute hash for old data
		oldSecret := &corev1.Secret{
			Name:      "test-secret",
			Namespace: "default",
			Data:      map[string][]byte{"key": []byte("old-value")},
		}
		oldHash, err := ObjectHash(oldSecret)
		require.NoError(t, err)

		existingSecret := &corev1.Secret{
			APIVersion: "v1",
			Kind:       "Secret",
			Name:       "test-secret",
			Namespace:  "default",
			Annotations: map[string]string{
				naming.AnnotationLastConfigHash.String(): oldHash,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "ps.percona.com/v1",
					Kind:               "PerconaServerMySQL",
					Name:               "test-cr",
					UID:                types.UID("test-uid"),
					Controller:         new(true),
					BlockOwnerDeletion: new(true),
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{"key": []byte("old-value")},
		}

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(cr, existingSecret).
			Build()

		// Build the desired object with updated data
		desired := &corev1.Secret{
			APIVersion: "v1",
			Kind:       "Secret",
			Name:       "test-secret",
			Namespace:  "default",
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"key": []byte("new-value")},
		}

		err = EnsureObjectWithHash(context.Background(), cl, cr, desired, scheme)
		require.NoError(t, err)

		// Verify the secret was updated
		got := &corev1.Secret{}
		err = cl.Get(context.Background(), types.NamespacedName{Name: "test-secret", Namespace: "default"}, got)
		require.NoError(t, err)
		assert.Equal(t, []byte("new-value"), got.Data["key"])
	})
}

func TestGetTLSHash(t *testing.T) {
	const (
		crName    = "cluster1"
		ns        = "tls-ns"
		sslSecret = "cluster1-ssl"
	)

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, apiv1.AddToScheme(scheme))

	newCR := func(crVersion string) *apiv1.PerconaServerMySQL {
		return &apiv1.PerconaServerMySQL{
			Name: crName, Namespace: ns,
			Spec: apiv1.PerconaServerMySQLSpec{
				CRVersion:     crVersion,
				SSLSecretName: sslSecret,
			},
		}
	}

	newSecret := func(ca, cert, key string) *corev1.Secret {
		data := make(map[string][]byte)
		if ca != "" {
			data[naming.TLSCAKey] = []byte(ca)
		}
		data[naming.TLSCertKey] = []byte(cert)
		data[naming.TLSKeyKey] = []byte(key)

		return &corev1.Secret{
			Name: sslSecret, Namespace: ns,
			Data: data,
		}
	}

	hashes := func(t *testing.T, crVersion string, secret *corev1.Secret) (string, string) {
		t.Helper()

		objs := []client.Object{newCR(crVersion)}
		if secret != nil {
			objs = append(objs, secret)
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()

		all, err := GetTLSHash(context.Background(), cl, newCR(crVersion))
		require.NoError(t, err)
		mysql, err := GetMySQLTLSHash(context.Background(), cl, newCR(crVersion))
		require.NoError(t, err)

		return all, mysql
	}

	t.Run("missing secret hashes to nothing", func(t *testing.T) {
		all, mysql := hashes(t, "1.3.0", nil)

		assert.Empty(t, all)
		assert.Empty(t, mysql)
	})

	t.Run("a rotated leaf leaves the mysql hash alone", func(t *testing.T) {
		allBefore, mysqlBefore := hashes(t, "1.3.0", newSecret("ca", "cert", "key"))
		allAfter, mysqlAfter := hashes(t, "1.3.0", newSecret("ca", "new-cert", "new-key"))

		assert.NotEqual(t, allBefore, allAfter, "proxies read their certificates once and must be restarted")
		assert.Equal(t, mysqlBefore, mysqlAfter, "mysqld reloads the leaf and must not be restarted")
	})

	t.Run("a rotated CA changes every hash", func(t *testing.T) {
		allBefore, mysqlBefore := hashes(t, "1.3.0", newSecret("ca", "cert", "key"))
		allAfter, mysqlAfter := hashes(t, "1.3.0", newSecret("new-ca", "cert", "key"))

		assert.NotEqual(t, allBefore, allAfter)
		assert.NotEqual(t, mysqlBefore, mysqlAfter)
	})

	t.Run("a rotated leaf without a CA restarts mysql too", func(t *testing.T) {
		allBefore, mysqlBefore := hashes(t, "1.3.0", newSecret("", "cert", "key"))
		allAfter, mysqlAfter := hashes(t, "1.3.0", newSecret("", "new-cert", "new-key"))

		assert.NotEqual(t, allBefore, allAfter)
		assert.NotEqual(t, mysqlBefore, mysqlAfter)
	})

	t.Run("version gate skips 1.2.0", func(t *testing.T) {
		allBefore, mysqlBefore := hashes(t, "1.2.0", newSecret("ca", "cert", "key"))
		allAfter, mysqlAfter := hashes(t, "1.2.0", newSecret("ca", "new-cert", "new-key"))

		assert.NotEqual(t, allBefore, allAfter)
		assert.NotEqual(t, mysqlBefore, mysqlAfter)
	})
}

func TestRecordPodTemplateHash(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))

	newSTS := func(image string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			Name: "cluster1-mysql", Namespace: "default",
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "mysql", Image: image}},
					},
				},
			},
		}
	}

	// recorded carries the hash of the template it was built from
	recorded := func(t *testing.T, sts *appsv1.StatefulSet) *appsv1.StatefulSet {
		t.Helper()
		cl := fake.NewClientBuilder().WithScheme(scheme).Build()
		_, err := recordPodTemplateHash(t.Context(), cl, sts)
		require.NoError(t, err)
		return sts
	}

	tests := map[string]struct {
		obj      client.Object
		existing func(t *testing.T) []client.Object
		want     bool
		wantHash bool
	}{
		"object is not in the api yet": {
			obj:      newSTS("percona:8.4"),
			want:     false,
			wantHash: true,
		},
		"pod template is unchanged": {
			obj: newSTS("percona:8.4"),
			existing: func(t *testing.T) []client.Object {
				return []client.Object{recorded(t, newSTS("percona:8.4"))}
			},
			want:     false,
			wantHash: true,
		},
		"pod template changed": {
			obj: newSTS("percona:8.4.1"),
			existing: func(t *testing.T) []client.Object {
				return []client.Object{recorded(t, newSTS("percona:8.4"))}
			},
			want:     true,
			wantHash: true,
		},
		// an object that predates the annotation says nothing about its pods
		"object in the api carries no hash": {
			obj: newSTS("percona:8.4.1"),
			existing: func(t *testing.T) []client.Object {
				return []client.Object{newSTS("percona:8.4")}
			},
			want:     false,
			wantHash: true,
		},
		"object has no pod template": {
			obj: &corev1.Service{
				Name: "cluster1-mysql", Namespace: "default",
			},
			want:     false,
			wantHash: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.existing != nil {
				builder = builder.WithObjects(tt.existing(t)...)
			}

			got, err := recordPodTemplateHash(t.Context(), builder.Build(), tt.obj)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)

			hash, ok := tt.obj.GetAnnotations()[naming.AnnotationLastPodTemplateHash.String()]
			require.Equal(t, tt.wantHash, ok, "pod template hash annotation")
			if tt.wantHash {
				assert.NotEmpty(t, hash)
			}
		})
	}
}

func TestEnsureObjectWithHashVerboseDiffSkipsSecrets(t *testing.T) {
	t.Setenv("LOG_LEVEL", "VERBOSE")
	t.Setenv("LOG_STRUCTURED", "false")

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	const password = "super-secret-password"
	const configValue = "visible-config-change"

	secretOut := captureStdout(t, func() {
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{
			Name:      "users",
			Namespace: "default",
			Data:      map[string][]byte{"root": []byte("old-password")},
		}).Build()

		err := EnsureObjectWithHash(context.Background(), cl, nil, &corev1.Secret{
			Name:      "users",
			Namespace: "default",
			Data:      map[string][]byte{"root": []byte(password)},
		}, scheme)
		require.NoError(t, err)
	})
	assert.NotContains(t, secretOut, password)
	assert.NotContains(t, secretOut, "old-password")

	configOut := captureStdout(t, func() {
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{
			Name:      "mysql",
			Namespace: "default",
			Data:      map[string]string{"my.cnf": "old-config"},
		}).Build()

		err := EnsureObjectWithHash(context.Background(), cl, nil, &corev1.ConfigMap{
			Name:      "mysql",
			Namespace: "default",
			Data:      map[string]string{"my.cnf": configValue},
		}, scheme)
		require.NoError(t, err)
	})
	assert.Contains(t, configOut, configValue)
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	orig := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)

	os.Stdout = w
	t.Cleanup(func() {
		os.Stdout = orig
	})

	fn()

	require.NoError(t, w.Close())
	os.Stdout = orig

	out, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(out)
}

func TestIsPodReady(t *testing.T) {
	cond := func(typ corev1.PodConditionType, s corev1.ConditionStatus) corev1.PodCondition {
		return corev1.PodCondition{Type: typ, Status: s}
	}

	tests := map[string]struct {
		phase      corev1.PodPhase
		conditions []corev1.PodCondition
		want       bool
	}{
		"ready": {
			phase:      corev1.PodRunning,
			conditions: []corev1.PodCondition{cond(corev1.PodReady, corev1.ConditionTrue), cond(corev1.ContainersReady, corev1.ConditionTrue)},
			want:       true,
		},
		"no PodReady reported": {
			phase:      corev1.PodRunning,
			conditions: []corev1.PodCondition{cond(corev1.ContainersReady, corev1.ConditionTrue)},
			want:       true,
		},
		"on a lost node": {
			phase:      corev1.PodRunning,
			conditions: []corev1.PodCondition{cond(corev1.PodReady, corev1.ConditionFalse), cond(corev1.ContainersReady, corev1.ConditionTrue)},
		},
		"containers not ready": {
			phase:      corev1.PodRunning,
			conditions: []corev1.PodCondition{cond(corev1.PodReady, corev1.ConditionTrue), cond(corev1.ContainersReady, corev1.ConditionFalse)},
		},
		"no conditions reported": {
			phase: corev1.PodRunning,
		},
		"no ContainersReady reported": {
			phase:      corev1.PodRunning,
			conditions: []corev1.PodCondition{cond(corev1.PodReady, corev1.ConditionTrue)},
		},
		"not running": {
			phase:      corev1.PodPending,
			conditions: []corev1.PodCondition{cond(corev1.PodReady, corev1.ConditionTrue), cond(corev1.ContainersReady, corev1.ConditionTrue)},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			pod := corev1.Pod{Status: corev1.PodStatus{Phase: tt.phase, Conditions: tt.conditions}}
			assert.Equal(t, tt.want, IsPodReady(pod))
		})
	}
}

func TestEnsureObjectWithHashKeepsMySQLStarted(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()

	desired := func(replicas int32) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			Name:      "c-mysql",
			Namespace: "ns",
			Spec:      appsv1.StatefulSetSpec{Replicas: &replicas},
		}
	}
	require.NoError(t, EnsureObjectWithHash(t.Context(), cl, nil, desired(3), scheme))
	require.NoError(t, AnnotateObject(t.Context(), cl, desired(3), map[naming.AnnotationKey]string{
		naming.AnnotationMySQLStarted: "3",
	}))

	require.NoError(t, EnsureObjectWithHash(t.Context(), cl, nil, desired(5), scheme))

	got := new(appsv1.StatefulSet)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(desired(5)), got))
	assert.Equal(t, int32(5), *got.Spec.Replicas)
	assert.Equal(t, "3", got.Annotations["percona.com/mysql-started"])
}
