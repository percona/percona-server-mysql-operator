package ps

import (
	"maps"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
)

func TestReconcileAdvertisedAddresses(t *testing.T) {
	const ns = "advertise-ns"

	newCR := func(svcType corev1.ServiceType, advertise bool) *apiv1.PerconaServerMySQL {
		cr := &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: ns}
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
		cr.Spec.MySQL.Size = 3
		cr.Spec.MySQL.Expose.Enabled = true
		cr.Spec.MySQL.Expose.Type = svcType
		cr.Spec.MySQL.Expose.AdvertiseExternalAddress = advertise
		return cr
	}

	podService := func(name, ip string) *corev1.Service {
		svc := &corev1.Service{Name: name, Namespace: ns}
		if ip != "" {
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ip}}
		}
		return svc
	}

	tests := map[string]struct {
		cr       *apiv1.PerconaServerMySQL
		services []client.Object
		wantCM   bool
		wantData map[string]string
	}{
		"all assigned": {
			cr: newCR(corev1.ServiceTypeLoadBalancer, true),
			services: []client.Object{
				podService("cluster1-mysql-0", "10.0.0.1"),
				podService("cluster1-mysql-1", "10.0.0.2"),
				podService("cluster1-mysql-2", "10.0.0.3"),
			},
			wantCM: true,
			wantData: map[string]string{
				"cluster1-mysql-0": "10.0.0.1",
				"cluster1-mysql-1": "10.0.0.2",
				"cluster1-mysql-2": "10.0.0.3",
			},
		},
		"pending ingress": {
			cr: newCR(corev1.ServiceTypeLoadBalancer, true),
			services: []client.Object{
				podService("cluster1-mysql-0", "10.0.0.1"),
				podService("cluster1-mysql-1", "10.0.0.2"),
				podService("cluster1-mysql-2", ""),
			},
			wantCM: true,
			wantData: map[string]string{
				"cluster1-mysql-0": "10.0.0.1",
				"cluster1-mysql-1": "10.0.0.2",
			},
		},
		"expose not loadbalancer": {
			cr: newCR(corev1.ServiceTypeClusterIP, false),
			services: []client.Object{
				podService("cluster1-mysql-0", ""),
			},
			wantCM: false,
		},
		"flag off but loadbalancer": {
			cr: newCR(corev1.ServiceTypeLoadBalancer, false),
			services: []client.Object{
				podService("cluster1-mysql-0", "10.0.0.1"),
			},
			wantCM: true,
			wantData: map[string]string{
				"cluster1-mysql-0": "10.0.0.1",
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			scheme := newScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.cr).WithObjects(tt.services...).Build()
			r := &PerconaServerMySQLReconciler{Client: cl, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}

			require.NoError(t, r.reconcileAdvertisedAddresses(t.Context(), tt.cr))

			cm := new(corev1.ConfigMap)
			err := cl.Get(t.Context(), types.NamespacedName{Name: mysql.AdvertisedAddressesConfigMapName(tt.cr), Namespace: ns}, cm)
			if !tt.wantCM {
				assert.True(t, k8serrors.IsNotFound(err), "expected no ConfigMap, got err=%v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "cluster1-mysql-advertised-addresses", cm.Name)
			assert.Equal(t, tt.wantData, cm.Data)
		})
	}
}

func TestAdvertisedAddresses(t *testing.T) {
	const ns = "advertise-ns"
	cr := &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: ns}

	t.Run("configmap present", func(t *testing.T) {
		scheme := newScheme(t)
		cm := &corev1.ConfigMap{
			Name:      "cluster1-mysql-advertised-addresses",
			Namespace: ns,
			Data:      map[string]string{"cluster1-mysql-0": "10.0.0.1"},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, cm).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, Scheme: scheme}

		got, err := r.advertisedAddresses(t.Context(), cr)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"cluster1-mysql-0": "10.0.0.1"}, got)
	})

	t.Run("no configmap", func(t *testing.T) {
		scheme := newScheme(t)
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).Build()
		r := &PerconaServerMySQLReconciler{Client: cl, Scheme: scheme}

		got, err := r.advertisedAddresses(t.Context(), cr)
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.NotNil(t, got)
	})
}

func TestMergeAdvertisedAddresses(t *testing.T) {
	podNames := []string{"cluster1-mysql-0", "cluster1-mysql-1", "cluster1-mysql-2"}

	previous := map[string]string{
		"cluster1-mysql-0": "34.1.1.0",
		"cluster1-mysql-1": "34.1.1.1",
		"cluster1-mysql-3": "34.1.1.3",
	}
	current := map[string]string{
		"cluster1-mysql-0": "34.9.9.0",
	}

	got := mergeAdvertisedAddresses(previous, current, podNames)
	assert.Equal(t, map[string]string{
		"cluster1-mysql-0": "34.9.9.0", // current overrides previous
		"cluster1-mysql-1": "34.1.1.1", // current missing, previous kept
		// cluster1-mysql-2: neither, absent
		// cluster1-mysql-3: scaled down, dropped
	}, got)
}

func TestStaleAdvertisedAddressPods(t *testing.T) {
	tests := map[string]struct {
		previous, next map[string]string
		expected       []string
	}{
		"changed": {
			previous: map[string]string{"cluster1-mysql-1": "34.1.1.1"},
			next:     map[string]string{"cluster1-mysql-1": "34.9.9.9"},
			expected: []string{"cluster1-mysql-1"},
		},
		"new entry": {
			previous: map[string]string{},
			next:     map[string]string{"cluster1-mysql-1": "34.9.9.9"},
			expected: nil,
		},
		"unchanged": {
			previous: map[string]string{"cluster1-mysql-1": "34.1.1.1"},
			next:     map[string]string{"cluster1-mysql-1": "34.1.1.1"},
			expected: nil,
		},
		"dropped by scale-down": {
			previous: map[string]string{"cluster1-mysql-3": "34.1.1.3"},
			next:     map[string]string{},
			expected: nil,
		},
		"sorted": {
			previous: map[string]string{"cluster1-mysql-2": "a", "cluster1-mysql-0": "b"},
			next:     map[string]string{"cluster1-mysql-2": "c", "cluster1-mysql-0": "d"},
			expected: []string{"cluster1-mysql-0", "cluster1-mysql-2"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.expected, staleAdvertisedAddressPods(tt.previous, tt.next))
		})
	}
}

func stalePod(name string, primary, stale, ready bool) *corev1.Pod {
	pod := &corev1.Pod{
		Name:        name,
		Namespace:   "advertise-ns",
		Labels:      map[string]string{},
		Annotations: map[string]string{},
	}
	if primary {
		pod.Labels[naming.LabelMySQLPrimary] = "true"
	}
	if stale {
		pod.Annotations[naming.AnnotationStaleAdvertisedAddress.String()] = "true"
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: status}, {Type: corev1.PodReady, Status: status}}
	return pod
}

func TestPodToRestartForStaleAddress(t *testing.T) {
	pods := func(stale0, stale1, stale2 bool) []corev1.Pod {
		return []corev1.Pod{
			*stalePod("cluster1-mysql-0", true, stale0, true),
			*stalePod("cluster1-mysql-1", false, stale1, true),
			*stalePod("cluster1-mysql-2", false, stale2, true),
		}
	}

	assert.Nil(t, podToRestartForStaleAddress(pods(false, false, false)))
	assert.Equal(t, "cluster1-mysql-2", podToRestartForStaleAddress(pods(false, false, true)).Name)
	assert.Equal(t, "cluster1-mysql-1", podToRestartForStaleAddress(pods(true, true, false)).Name)
	assert.Equal(t, "cluster1-mysql-0", podToRestartForStaleAddress(pods(true, false, false)).Name)
}

func TestReconcileAdvertisedAddressesStale(t *testing.T) {
	const ns = "advertise-ns"

	newCR := func(advertise bool) *apiv1.PerconaServerMySQL {
		cr := &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: ns}
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
		cr.Spec.MySQL.Size = 3
		cr.Spec.MySQL.Expose.Enabled = true
		cr.Spec.MySQL.Expose.Type = corev1.ServiceTypeLoadBalancer
		cr.Spec.MySQL.Expose.AdvertiseExternalAddress = advertise
		return cr
	}
	podService := func(name, ip string) client.Object {
		svc := &corev1.Service{Name: name, Namespace: ns}
		if ip != "" {
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ip}}
		}
		return svc
	}
	existingCM := func(data map[string]string) client.Object {
		return &corev1.ConfigMap{Name: "cluster1-mysql-advertised-addresses", Namespace: ns, Data: data}
	}

	tests := map[string]struct {
		advertise   bool
		pod1Address string
		wantCM      map[string]string
		wantStale   bool
	}{
		"pending ingress keeps previous address": {
			advertise:   true,
			pod1Address: "",
			wantCM:      map[string]string{"cluster1-mysql-0": "34.1.1.0", "cluster1-mysql-1": "34.1.1.1", "cluster1-mysql-2": "34.1.1.2"},
			wantStale:   false,
		},
		"address changed, flag on": {
			advertise:   true,
			pod1Address: "34.9.9.9",
			wantCM:      map[string]string{"cluster1-mysql-0": "34.1.1.0", "cluster1-mysql-1": "34.9.9.9", "cluster1-mysql-2": "34.1.1.2"},
			wantStale:   true,
		},
		"address changed, flag off": {
			advertise:   false,
			pod1Address: "34.9.9.9",
			wantCM:      map[string]string{"cluster1-mysql-0": "34.1.1.0", "cluster1-mysql-1": "34.9.9.9", "cluster1-mysql-2": "34.1.1.2"},
			wantStale:   false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newCR(tt.advertise)
			scheme := newScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				cr,
				existingCM(map[string]string{"cluster1-mysql-0": "34.1.1.0", "cluster1-mysql-1": "34.1.1.1", "cluster1-mysql-2": "34.1.1.2"}),
				podService("cluster1-mysql-0", "34.1.1.0"),
				podService("cluster1-mysql-1", tt.pod1Address),
				podService("cluster1-mysql-2", "34.1.1.2"),
				stalePod("cluster1-mysql-0", true, false, true),
				stalePod("cluster1-mysql-1", false, false, true),
				stalePod("cluster1-mysql-2", false, false, true),
			).Build()
			r := &PerconaServerMySQLReconciler{Client: cl, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}

			require.NoError(t, r.reconcileAdvertisedAddresses(t.Context(), cr))

			cm := new(corev1.ConfigMap)
			require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: "cluster1-mysql-advertised-addresses", Namespace: ns}, cm))
			assert.Equal(t, tt.wantCM, cm.Data)

			for _, name := range []string{"cluster1-mysql-0", "cluster1-mysql-1", "cluster1-mysql-2"} {
				pod := new(corev1.Pod)
				require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: name, Namespace: ns}, pod))
				_, stale := pod.Annotations[naming.AnnotationStaleAdvertisedAddress.String()]
				assert.Equal(t, tt.wantStale && name == "cluster1-mysql-1", stale, "pod %s", name)
			}
		})
	}
}

func TestReconcileStaleAdvertisedAddresses(t *testing.T) {
	const ns = "advertise-ns"

	newCR := func(advertise bool) *apiv1.PerconaServerMySQL {
		cr := &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: ns}
		cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
		cr.Spec.MySQL.Size = 3
		cr.Spec.MySQL.Expose.Enabled = true
		cr.Spec.MySQL.Expose.Type = corev1.ServiceTypeLoadBalancer
		cr.Spec.MySQL.Expose.AdvertiseExternalAddress = advertise
		return cr
	}

	sts := func(cr *apiv1.PerconaServerMySQL, rolling bool) *appsv1.StatefulSet {
		s := &appsv1.StatefulSet{Name: mysql.Name(cr), Namespace: ns}
		s.Spec.Replicas = new(int32(3))
		s.Status.CurrentRevision = "rev-1"
		s.Status.UpdateRevision = "rev-1"
		s.Status.UpdatedReplicas = 3
		if rolling {
			s.Status.UpdateRevision = "rev-2"
			s.Status.UpdatedReplicas = 1
		}
		return s
	}

	pod := func(cr *apiv1.PerconaServerMySQL, name string, primary, stale, ready bool) *corev1.Pod {
		p := stalePod(name, primary, stale, ready)
		maps.Copy(p.Labels, mysql.MatchLabels(cr))
		p.Labels[controllerRevisionHash] = "rev-1"
		return p
	}

	backup := func(cr *apiv1.PerconaServerMySQL) *apiv1.PerconaServerMySQLBackup {
		b := &apiv1.PerconaServerMySQLBackup{Name: "backup1", Namespace: ns}
		b.Spec.ClusterName = cr.Name
		b.Status.State = apiv1.BackupRunning
		return b
	}

	tests := map[string]struct {
		advertise     bool
		rolling       bool
		pod2Ready     bool
		backupRunning bool
		wantDeleted   bool
	}{
		"settled": {advertise: true, pod2Ready: true, wantDeleted: true},
		// A stale primary can block SmartUpdate (it cannot be resolved by its
		// old address), so the restart must not wait for the rollout.
		"rollout in progress": {advertise: true, rolling: true, pod2Ready: true, wantDeleted: true},
		"pod not ready":       {advertise: true, pod2Ready: false, wantDeleted: false},
		"backup running":      {advertise: true, pod2Ready: true, backupRunning: true, wantDeleted: false},
		"flag off":            {advertise: false, pod2Ready: true, wantDeleted: false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newCR(tt.advertise)
			scheme := newScheme(t)
			objs := []client.Object{
				cr,
				sts(cr, tt.rolling),
				pod(cr, "cluster1-mysql-0", true, false, true),
				pod(cr, "cluster1-mysql-1", false, true, true),
				pod(cr, "cluster1-mysql-2", false, false, tt.pod2Ready),
			}
			if tt.backupRunning {
				objs = append(objs, backup(cr))
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
			r := &PerconaServerMySQLReconciler{Client: cl, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}

			require.NoError(t, r.reconcileStaleAdvertisedAddresses(t.Context(), cr))

			err := cl.Get(t.Context(), types.NamespacedName{Name: "cluster1-mysql-1", Namespace: ns}, new(corev1.Pod))
			if tt.wantDeleted {
				assert.True(t, k8serrors.IsNotFound(err), "expected pod-1 deleted, got err=%v", err)
			} else {
				assert.NoError(t, err)
			}
			for _, other := range []string{"cluster1-mysql-0", "cluster1-mysql-2"} {
				assert.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: other, Namespace: ns}, new(corev1.Pod)), "pod %s must stay", other)
			}
		})
	}
}

func TestReconcileStaleAdvertisedAddressesPrimary(t *testing.T) {
	const ns = "advertise-ns"

	cr := &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: ns}
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR
	cr.Spec.MySQL.Size = 3
	cr.Spec.MySQL.Expose.Enabled = true
	cr.Spec.MySQL.Expose.Type = corev1.ServiceTypeLoadBalancer
	cr.Spec.MySQL.Expose.AdvertiseExternalAddress = true

	pod := func(name string, primary, stale bool) *corev1.Pod {
		p := stalePod(name, primary, stale, true)
		maps.Copy(p.Labels, mysql.MatchLabels(cr))
		return p
	}
	secret := &corev1.Secret{
		Name:      cr.InternalSecretName(),
		Namespace: ns,
		Data:      map[string][]byte{string(apiv1.UserOperator): []byte("test-pass")},
	}

	// After the switchover Group Replication reports pod-1 as primary.
	newPrimaryCSV := []byte("host\n" + mysql.PodFQDN(cr, pod("cluster1-mysql-1", false, false)) + "\n")

	tests := map[string]struct {
		scripts     []fakeClientScript
		wantErr     bool
		wantDeleted bool
	}{
		"switches over before deleting the primary": {
			scripts: []fakeClientScript{
				{},                      // switchOverGR: setPrimaryInstance
				{stdout: newPrimaryCSV}, // wait loop: current primary
				{},                      // primary label: replicas
				{stdout: newPrimaryCSV}, // primary label: primary
			},
			wantDeleted: true,
		},
		"keeps the primary when the switchover fails": {
			scripts: []fakeClientScript{
				{err: errors.New("set primary instance failed")},
			},
			wantErr:     true,
			wantDeleted: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			scheme := newScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				cr.DeepCopy(),
				secret.DeepCopy(),
				pod("cluster1-mysql-0", true, true),
				pod("cluster1-mysql-1", false, false),
				pod("cluster1-mysql-2", false, false),
			).Build()
			fc := &fakeClient{disableCheck: true, scripts: tt.scripts}
			r := &PerconaServerMySQLReconciler{Client: cl, Scheme: scheme, ClientCmd: fc, Recorder: record.NewFakeRecorder(10)}

			err := r.reconcileStaleAdvertisedAddresses(t.Context(), cr)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, len(tt.scripts), fc.execCount, "switchover must run before the primary is deleted")

			err = cl.Get(t.Context(), types.NamespacedName{Name: "cluster1-mysql-0", Namespace: ns}, new(corev1.Pod))
			if tt.wantDeleted {
				assert.True(t, k8serrors.IsNotFound(err), "expected the old primary deleted, got err=%v", err)

				newPrimary := new(corev1.Pod)
				require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: "cluster1-mysql-1", Namespace: ns}, newPrimary))
				assert.Equal(t, "true", newPrimary.Labels[naming.LabelMySQLPrimary])
			} else {
				assert.NoError(t, err, "the primary must not be deleted")
			}
		})
	}
}

func TestMemberPodName(t *testing.T) {
	const ns = "advertise-ns"

	tests := map[string]struct {
		clusterType apiv1.ClusterType
		host        string
		wantPod     string
		wantErr     bool
	}{
		"gr internal name": {clusterType: apiv1.ClusterTypeGR, host: "cluster1-mysql-0.cluster1-mysql.advertise-ns", wantPod: "cluster1-mysql-0"},
		"gr advertised ip": {clusterType: apiv1.ClusterTypeGR, host: "34.14.1.2", wantPod: "cluster1-mysql-1"},
		"gr unknown ip":    {clusterType: apiv1.ClusterTypeGR, host: "34.14.9.9", wantErr: true},
		"async bare name":  {clusterType: apiv1.ClusterTypeAsync, host: "cluster1-mysql-1", wantPod: "cluster1-mysql-1"},
		"async fqdn":       {clusterType: apiv1.ClusterTypeAsync, host: "cluster1-mysql-1.cluster1-mysql.advertise-ns", wantPod: "cluster1-mysql-1"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &apiv1.PerconaServerMySQL{Name: "cluster1", Namespace: ns}
			cr.Spec.MySQL.ClusterType = tt.clusterType
			cm := &corev1.ConfigMap{
				Name:      "cluster1-mysql-advertised-addresses",
				Namespace: ns,
				Data:      map[string]string{"cluster1-mysql-1": "34.14.1.2"},
			}
			scheme := newScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, cm).Build()
			r := &PerconaServerMySQLReconciler{Client: cl, Scheme: scheme}

			got, err := r.memberPodName(t.Context(), cr, tt.host)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPod, got)
		})
	}
}
