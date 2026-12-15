package ps

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"path/filepath"
	"time"

	cm "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

var _ = Describe("TLS secrets without cert-manager", Ordered, func() {
	ctx := context.Background()
	cr, err := readDefaultCR("ps-cluster1", "tls-1")
	It("should read defautl cr.yaml", func() {
		Expect(err).NotTo(HaveOccurred())
	})
	namespace := &corev1.Namespace{
		Name: cr.Namespace,
	}

	BeforeAll(func() {
		By("Creating the Namespace to perform the tests")
		err := k8sClient.Create(ctx, namespace)
		Expect(err).To(Not(HaveOccurred()))
	})

	AfterAll(func() {
		By("Deleting the Namespace to perform the tests")
		_ = k8sClient.Delete(ctx, namespace)
	})

	It("should create PerconaServerMySQL", func() {
		Expect(k8sClient.Create(ctx, cr)).Should(Succeed())
	})

	Context("without custom SANs", Ordered, func() {
		It("should reconcile", func() {
			req := ctrl.Request{
				Namespace: cr.Namespace,
				Name:      cr.Name,
			}
			_, err := reconciler().Reconcile(ctx, req)
			Expect(err).Should(Succeed())
		})
		Specify("should not have custom SAN", func() {
			secret := new(corev1.Secret)

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: cr.Spec.SSLSecretName, Namespace: cr.Namespace}, secret)
				return err == nil
			}, time.Second*15, time.Millisecond*250).Should(BeTrue())

			bl, _ := pem.Decode(secret.Data["tls.crt"])

			tlsCert, err := x509.ParseCertificate(bl.Bytes)
			Expect(err).NotTo(HaveOccurred())

			dnsNames := []string{
				"*.ps-cluster1-mysql",
				"*.ps-cluster1-mysql.tls-1",
				"*.ps-cluster1-mysql.tls-1.svc",
				"*.ps-cluster1-orchestrator",
				"*.ps-cluster1-orchestrator.tls-1",
				"*.ps-cluster1-orchestrator.tls-1.svc",
				"*.ps-cluster1-router",
				"*.ps-cluster1-router.tls-1",
				"*.ps-cluster1-router.tls-1.svc",
				"ps-cluster1-mysql-primary",
				"ps-cluster1-mysql-primary.tls-1",
				"ps-cluster1-mysql-primary.tls-1.svc",
			}

			Expect(tlsCert.DNSNames).Should(BeEquivalentTo(dnsNames))
		})
	})

	Context("with custom SANs", func() {
		Specify("CR should be updated", func() {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, cr)).Should(Succeed())
			cr.Spec.TLS = &apiv1.TLSSpec{
				SANs: []string{"mysql-1.example.com"},
			}
			Expect(k8sClient.Update(ctx, cr)).Should(Succeed())
		})
		It("should reconcile", func() {
			req := ctrl.Request{
				Namespace: cr.Namespace,
				Name:      cr.Name,
			}
			_, err := reconciler().Reconcile(ctx, req)
			Expect(err).Should(Succeed())
		})
		Specify("should have custom SAN", func() {
			secret := new(corev1.Secret)

			dnsNames := []string{
				"*.ps-cluster1-mysql",
				"*.ps-cluster1-mysql.tls-1",
				"*.ps-cluster1-mysql.tls-1.svc",
				"*.ps-cluster1-orchestrator",
				"*.ps-cluster1-orchestrator.tls-1",
				"*.ps-cluster1-orchestrator.tls-1.svc",
				"*.ps-cluster1-router",
				"*.ps-cluster1-router.tls-1",
				"*.ps-cluster1-router.tls-1.svc",
				"mysql-1.example.com",
				"ps-cluster1-mysql-primary",
				"ps-cluster1-mysql-primary.tls-1",
				"ps-cluster1-mysql-primary.tls-1.svc",
			}

			Eventually(func() []string {
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: cr.Spec.SSLSecretName, Namespace: cr.Namespace}, secret); err != nil {
					return nil
				}
				bl, _ := pem.Decode(secret.Data["tls.crt"])
				if bl == nil {
					return nil
				}
				tlsCert, err := x509.ParseCertificate(bl.Bytes)
				if err != nil {
					return nil
				}
				return tlsCert.DNSNames
			}, time.Second*15, time.Millisecond*250).Should(BeEquivalentTo(dnsNames))
		})
	})

	Context("with specified TLS issuerConf", func() {
		Specify("CR should be updated", func() {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}, cr)).Should(Succeed())

			cr.Spec.TLS = &apiv1.TLSSpec{
				SANs: []string{"mysql-1.example.com"},
				IssuerConf: &cmmeta.IssuerReference{
					Name: "some-issuer",
				},
			}
			Expect(k8sClient.Update(ctx, cr)).Should(Succeed())
		})
		It("should fail on ensure TLS secret", func() {
			Expect(reconciler().ensureTLSSecret(ctx, cr)).ShouldNot(BeNil())
		})
	})
})

var _ = Describe("TLS cert-manager leak regression", Ordered, func() {
	const crName = "tls-leak-regression"
	const ns = crName

	ctx := context.Background()

	cr, err := readDefaultCR(crName, ns)

	namespace := &corev1.Namespace{
		Name: ns,
	}

	req := ctrl.Request{
		Namespace: ns, Name: crName,
	}

	BeforeAll(func() {
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		Expect(k8sClient.Create(ctx, cr)).To(Succeed())

		_, reconcileErr := reconciler().Reconcile(ctx, req)
		Expect(reconcileErr).NotTo(HaveOccurred())
		secret := &corev1.Secret{}
		Eventually(func() bool {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      cr.Spec.SSLSecretName,
				Namespace: ns,
			}, secret) == nil
		}, 15*time.Second, 250*time.Millisecond).Should(BeTrue())

		_, installErr := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
			Paths: []string{filepath.Join("testdata", "cert-manager.yaml")},
		})
		Expect(installErr).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_ = k8sClient.Delete(ctx, namespace)
	})

	It("second reconcile must not block in waitForCert when TLS secret already exists", func() {
		tightCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()

		r := reconciler()
		r.CertWaitPoll = defaultCertWaitPoll
		r.CertWaitTimeout = defaultCertWaitTimeout

		_, reconcileErr := r.Reconcile(tightCtx, req)
		Expect(reconcileErr).NotTo(HaveOccurred())
	})

	It("waitForCert must return before the 3 s ticker when context deadline expires", func() {
		tightCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()

		r := reconciler()
		r.CertWaitPoll = defaultCertWaitPoll
		r.CertWaitTimeout = defaultCertWaitTimeout

		start := time.Now()
		err := r.waitForCert(tightCtx, cr, "nonexistent-cert", "nonexistent-secret")
		elapsed := time.Since(start)

		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue(),
			"expected context.DeadlineExceeded, got: %v", err)
		Expect(elapsed).To(BeNumerically("<", 1*time.Second))
	})
})

var _ = Describe("TLS issuer kind handling", Ordered, func() {
	const namespace = "default"
	const clusterIssuerName = "tls-kind-test-cluster-issuer"
	const missingClusterIssuerName = "tls-kind-test-missing-cluster-issuer"
	const issuerName = "tls-kind-test-issuer"

	BeforeAll(func(ctx SpecContext) {
		_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
			Paths: []string{filepath.Join("testdata", "cert-manager.yaml")},
		})
		Expect(err).NotTo(HaveOccurred())

		clusterIssuer := &cm.ClusterIssuer{
			Name: clusterIssuerName,
			Spec: cm.IssuerSpec{
				IssuerConfig: cm.IssuerConfig{SelfSigned: &cm.SelfSignedIssuer{}},
			},
		}
		Expect(k8sClient.Create(ctx, clusterIssuer)).To(Succeed())

		issuer := &cm.Issuer{
			Name: issuerName, Namespace: namespace,
			Spec: cm.IssuerSpec{
				IssuerConfig: cm.IssuerConfig{SelfSigned: &cm.SelfSignedIssuer{}},
			},
		}
		Expect(k8sClient.Create(ctx, issuer)).To(Succeed())
	})

	AfterAll(func(ctx SpecContext) {
		_ = k8sClient.Delete(ctx, &cm.ClusterIssuer{Name: clusterIssuerName})
		_ = k8sClient.Delete(ctx, &cm.Issuer{Name: issuerName, Namespace: namespace})
	})

	It("returns nil when tls is not configured", func(ctx SpecContext) {
		cr := &apiv1.PerconaServerMySQL{
			Namespace: namespace,
		}

		Expect(reconciler().checkTLSIssuer(ctx, cr)).To(Succeed())
	})

	It("returns nil when tls.issuerConf is not configured", func(ctx SpecContext) {
		cr := &apiv1.PerconaServerMySQL{
			Namespace: namespace,
			Spec: apiv1.PerconaServerMySQLSpec{
				TLS: &apiv1.TLSSpec{},
			},
		}

		Expect(reconciler().checkTLSIssuer(ctx, cr)).To(Succeed())
	})

	It("checks existing ClusterIssuer when tls.issuerConf.kind is set", func(ctx SpecContext) {
		cr := &apiv1.PerconaServerMySQL{
			Namespace: namespace,
			Spec: apiv1.PerconaServerMySQLSpec{
				TLS: &apiv1.TLSSpec{
					IssuerConf: &cmmeta.IssuerReference{
						Name:  clusterIssuerName,
						Kind:  cm.ClusterIssuerKind,
						Group: "cert-manager.io",
					},
				},
			},
		}

		Expect(reconciler().checkTLSIssuer(ctx, cr)).To(Succeed())
	})

	It("checks existing Issuer when tls.issuerConf.kind is Issuer", func(ctx SpecContext) {
		cr := &apiv1.PerconaServerMySQL{
			Namespace: namespace,
			Spec: apiv1.PerconaServerMySQLSpec{
				TLS: &apiv1.TLSSpec{
					IssuerConf: &cmmeta.IssuerReference{
						Name: issuerName,
						Kind: cm.IssuerKind,
					},
				},
			},
		}

		Expect(reconciler().checkTLSIssuer(ctx, cr)).To(Succeed())
	})

	It("fails when referenced ClusterIssuer does not exist", func(ctx SpecContext) {
		cr := &apiv1.PerconaServerMySQL{
			Namespace: namespace,
			Spec: apiv1.PerconaServerMySQLSpec{
				TLS: &apiv1.TLSSpec{
					IssuerConf: &cmmeta.IssuerReference{
						Name:  missingClusterIssuerName,
						Kind:  cm.ClusterIssuerKind,
						Group: "cert-manager.io",
					},
				},
			},
		}

		err := reconciler().checkTLSIssuer(ctx, cr)
		Expect(k8serrors.IsNotFound(err)).To(BeTrue())
	})

	It("ignores forbidden error when ClusterIssuer lookup is RBAC denied", func(ctx SpecContext) {
		baseReconciler := reconciler()
		testReconciler := *baseReconciler
		testReconciler.Client = &forbiddenClusterIssuerGetClient{Client: baseReconciler.Client}

		cr := &apiv1.PerconaServerMySQL{
			Namespace: namespace,
			Spec: apiv1.PerconaServerMySQLSpec{
				TLS: &apiv1.TLSSpec{
					IssuerConf: &cmmeta.IssuerReference{
						Name: clusterIssuerName,
						Kind: cm.ClusterIssuerKind,
					},
				},
			},
		}

		Expect(testReconciler.checkTLSIssuer(ctx, cr)).To(Succeed())
	})

	It("updates certificate issuerRef when switching from ClusterIssuer to Issuer", func(ctx SpecContext) {
		const crName = "tls-kind-switch"
		const ns = "tls-kind-switch"

		cr, err := readDefaultCR(crName, ns)
		Expect(err).NotTo(HaveOccurred())
		cr.Spec.TLS = &apiv1.TLSSpec{
			IssuerConf: &cmmeta.IssuerReference{
				Name:  clusterIssuerName,
				Kind:  cm.ClusterIssuerKind,
				Group: "cert-manager.io",
			},
		}

		nsObj := &corev1.Namespace{Name: ns}
		Expect(k8sClient.Create(ctx, nsObj)).To(Succeed())
		DeferCleanup(func(cleanupCtx SpecContext) {
			_ = k8sClient.Delete(cleanupCtx, nsObj)
		})

		Expect(k8sClient.Create(ctx, cr)).To(Succeed())

		// There is no cert-manager controller in envtest, so waitForCert never
		// observes a Ready certificate. Keep the wait short and expect an error.
		r := reconciler()
		r.CertWaitPoll = 100 * time.Millisecond
		r.CertWaitTimeout = 500 * time.Millisecond

		err = r.ensureTLSSecret(ctx, cr)
		Expect(err).To(HaveOccurred())

		cert := &cm.Certificate{}
		certNN := types.NamespacedName{Name: cr.Name + "-ssl", Namespace: ns}
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, certNN, cert)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cert.Spec.IssuerRef.Name).To(Equal(clusterIssuerName))
			g.Expect(cert.Spec.IssuerRef.Kind).To(Equal(cm.ClusterIssuerKind))
			g.Expect(cert.Spec.IssuerRef.Group).To(Equal("cert-manager.io"))
		}, 5*time.Second, 200*time.Millisecond).Should(Succeed())

		// Simulate the secret cert-manager issues for the ClusterIssuer-backed
		// Certificate. It is not owned by the CR and carries ClusterIssuer
		// annotations, which is what made the operator treat it as user-provided.
		sslSecret := &corev1.Secret{
			Name:      cr.Spec.SSLSecretName,
			Namespace: ns,
			Labels: map[string]string{
				cm.PartOfCertManagerControllerLabelKey: "true",
			},
			Annotations: map[string]string{
				cm.CertificateNameKey:       cr.Name + "-ssl",
				cm.IssuerNameAnnotationKey:  clusterIssuerName,
				cm.IssuerKindAnnotationKey:  cm.ClusterIssuerKind,
				cm.IssuerGroupAnnotationKey: "cert-manager.io",
			},
			Type: corev1.SecretTypeTLS,
			Data: map[string][]byte{
				corev1.TLSCertKey:       []byte("dummy"),
				corev1.TLSPrivateKeyKey: []byte("dummy"),
			},
		}
		Expect(k8sClient.Create(ctx, sslSecret)).To(Succeed())

		nsIssuer := &cm.Issuer{
			Name: issuerName, Namespace: ns,
			Spec: cm.IssuerSpec{
				IssuerConfig: cm.IssuerConfig{SelfSigned: &cm.SelfSignedIssuer{}},
			},
		}
		Expect(k8sClient.Create(ctx, nsIssuer)).To(Succeed())
		DeferCleanup(func(cleanupCtx SpecContext) {
			_ = k8sClient.Delete(cleanupCtx, nsIssuer)
		})

		latest := &apiv1.PerconaServerMySQL{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: crName, Namespace: ns}, latest)).To(Succeed())
		latest.Spec.TLS.IssuerConf = &cmmeta.IssuerReference{
			Name:  issuerName,
			Kind:  cm.IssuerKind,
			Group: "cert-manager.io",
		}
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())

		// The existing ClusterIssuer-issued secret must not be treated as
		// user-created: ensureTLSSecret has to proceed to cert-manager (and fail
		// in waitForCert) instead of returning early with nil.
		err = r.ensureTLSSecret(ctx, latest)
		Expect(err).To(HaveOccurred())

		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, certNN, cert)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cert.Spec.IssuerRef.Name).To(Equal(issuerName))
			g.Expect(cert.Spec.IssuerRef.Kind).To(Equal(cm.IssuerKind))
			g.Expect(cert.Spec.IssuerRef.Group).To(Equal("cert-manager.io"))
		}, 5*time.Second, 200*time.Millisecond).Should(Succeed())
	})
})

type forbiddenClusterIssuerGetClient struct {
	client.Client
}

func (c *forbiddenClusterIssuerGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*cm.ClusterIssuer); ok {
		return k8serrors.NewForbidden(schema.GroupResource{Group: "cert-manager.io", Resource: "clusterissuers"}, key.Name, errors.New("forbidden"))
	}

	return c.Client.Get(ctx, key, obj, opts...)
}

var _ = Describe("Finalizer delete-ssl", Ordered, func() {
	ctx := context.Background()

	const crName = "delete-ssl-finalizer"
	const ns = crName
	crNamespacedName := types.NamespacedName{Name: crName, Namespace: ns}

	namespace := &corev1.Namespace{
		Name:      crName,
		Namespace: ns,
	}

	BeforeAll(func() {
		By("Creating the Namespace to perform the tests")
		err := k8sClient.Create(ctx, namespace)
		Expect(err).To(Not(HaveOccurred()))

		_, err = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
			Paths: []string{filepath.Join("testdata", "cert-manager.yaml")},
		})
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		By("Deleting the Namespace to perform the tests")
		_ = k8sClient.Delete(ctx, namespace)
	})

	Context("delete-ssl finalizer specified", Ordered, func() {
		cr, err := readDefaultCR(crName, ns)
		cr.Finalizers = append(cr.Finalizers, naming.FinalizerDeleteSSL)
		It("should read and create defautl cr.yaml", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Create(ctx, cr)).Should(Succeed())
		})

		When("PS cluster is deleted with delete-ssl finalizer certs should be removed", func() {
			It("should delete PS cluster and reconcile changes", func() {
				Expect(k8sClient.Delete(ctx, cr, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &cr.UID}})).
					Should(Succeed())

				_, err := reconciler().Reconcile(ctx, ctrl.Request{NamespacedName: crNamespacedName})
				Expect(err).NotTo(HaveOccurred())
			})

			It("controller should remove secrets", func() {
				secret := &corev1.Secret{}
				Eventually(func() bool {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Namespace: cr.Namespace,
						Name:      cr.Spec.SSLSecretName,
					}, secret)

					return k8serrors.IsNotFound(err)
				}, time.Second*15, time.Millisecond*250).Should(BeTrue())

				Eventually(func() bool {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Namespace: cr.Namespace,
						Name:      cr.Name + "-ca-cert",
					}, secret)

					return k8serrors.IsNotFound(err)
				}, time.Second*15, time.Millisecond*250).Should(BeTrue())
			})

			It("controller should delete issuers and certificates", func() {
				issuers := &cm.IssuerList{}
				Eventually(func() bool {
					opts := &client.ListOptions{Namespace: cr.Namespace}
					err := k8sClient.List(ctx, issuers, opts)

					return err == nil
				}, time.Second*30, time.Millisecond*250).Should(BeTrue())

				Expect(issuers.Items).Should(BeEmpty())

				certs := &cm.CertificateList{}
				Eventually(func() bool {
					opts := &client.ListOptions{Namespace: cr.Namespace}
					err := k8sClient.List(ctx, certs, opts)

					return err == nil
				}, time.Second*30, time.Millisecond*250).Should(BeTrue())

				Expect(certs.Items).Should(BeEmpty())
			})
		})
	})
})
