/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ps

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cmscheme "github.com/cert-manager/cert-manager/pkg/client/clientset/versioned/scheme"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	psv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	cfg       *rest.Config
	k8sClient client.Client
	testEnv   *envtest.Environment
)

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "PS Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}

	var err error
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	// This is a hack to ensure clientcmd.NewClient() can get the Kubernetes config in envtest
	user, err := testEnv.AddUser(envtest.User{Name: "test-user", Groups: []string{"group1"}}, cfg)
	Expect(err).NotTo(HaveOccurred())

	kubectl, err := user.Kubectl()
	Expect(err).NotTo(HaveOccurred())

	kubecfg := strings.Split(kubectl.Opts[0], "=")
	Expect(kubecfg[0]).To(Equal("--kubeconfig"))

	err = os.Setenv("KUBECONFIG", kubecfg[1])
	Expect(err).NotTo(HaveOccurred())

	err = psv1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	err = cmscheme.AddToScheme(k8sClient.Scheme())
	Expect(err).ToNot(HaveOccurred())
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})

func reconciler() *PerconaServerMySQLReconciler {
	cr := NewCronRegistry()
	DeferCleanup(cr.crons.Stop)
	return &PerconaServerMySQLReconciler{
		Client:          k8sClient,
		APIReader:       k8sClient,
		Scheme:          k8sClient.Scheme(),
		CertWaitPoll:    10 * time.Millisecond,
		CertWaitTimeout: 50 * time.Millisecond,
		ServerVersion: &platform.ServerVersion{
			Platform: platform.Kubernetes,
		},
		Crons:    cr,
		Recorder: new(record.FakeRecorder),
	}
}

func readDefaultCR(name, namespace string) (*psv1.PerconaServerMySQL, error) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "cr.yaml"))
	if err != nil {
		return nil, err
	}

	cr := &psv1.PerconaServerMySQL{}

	if err := yaml.Unmarshal(data, cr); err != nil {
		return nil, err
	}

	cr.Name = name
	cr.Namespace = namespace
	cr.Spec.InitContainer.Image = "perconalab/percona-server-mysql-operator:main"
	return cr, nil
}

// shrinkMemory lowers the MySQL memory allocation of the default CR so that a
// test can run the cluster on a volume smaller than the default one: autoconfig
// sizes the redo log from memory and rejects a configuration whose redo log
// claims too large a share of the data volume.
func shrinkMemory(cr *psv1.PerconaServerMySQL) {
	cr.Spec.MySQL.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2Gi")
	cr.Spec.MySQL.Resources.Requests[corev1.ResourceMemory] = resource.MustParse("1Gi")
}
