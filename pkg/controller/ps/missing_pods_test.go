package ps

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
)

func TestPodFromStatefulSet(t *testing.T) {
	configVolume := corev1.Volume{
		Name: "config",
		ConfigMap: &corev1.ConfigMapVolumeSource{
			Name: "my-config",
		},
	}
	claimVolume := func(name, claim string) corev1.Volume {
		return corev1.Volume{
			Name:                  name,
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
		}
	}

	sts := &appsv1.StatefulSet{
		Name:      "c-mysql",
		Namespace: "ns",
		UID:       "sts-uid",
		Spec: appsv1.StatefulSetSpec{
			ServiceName: "c-mysql",
			Template: corev1.PodTemplateSpec{
				Labels:      map[string]string{"a": "b"},
				Annotations: map[string]string{"x": "y"},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "mysql"}},
					Volumes: []corev1.Volume{
						configVolume,
						{Name: "datadir", EmptyDir: &corev1.EmptyDirVolumeSource{}},
					},
				},
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{Name: "datadir"},
				{Name: "extra"},
			},
		},
		Status: appsv1.StatefulSetStatus{UpdateRevision: "rev-2"},
	}
	before := sts.DeepCopy()

	pod := podFromStatefulSet(sts, 1)

	assert.Equal(t, "c-mysql-1", pod.Name)
	assert.Equal(t, "ns", pod.Namespace)
	assert.Equal(t, map[string]string{
		"a":                                  "b",
		"statefulset.kubernetes.io/pod-name": "c-mysql-1",
		"apps.kubernetes.io/pod-index":       "1",
		"controller-revision-hash":           "rev-2",
	}, pod.Labels)
	assert.Equal(t, map[string]string{"x": "y"}, pod.Annotations)
	assert.Equal(t, "c-mysql-1", pod.Spec.Hostname)
	assert.Equal(t, "c-mysql", pod.Spec.Subdomain)
	assert.Equal(t, []corev1.Container{{Name: "mysql"}}, pod.Spec.Containers)

	require.Len(t, pod.OwnerReferences, 1)
	owner := pod.OwnerReferences[0]
	assert.Equal(t, "StatefulSet", owner.Kind)
	assert.Equal(t, "apps/v1", owner.APIVersion)
	assert.Equal(t, "c-mysql", owner.Name)
	assert.Equal(t, types.UID("sts-uid"), owner.UID)
	require.NotNil(t, owner.Controller)
	assert.True(t, *owner.Controller)
	assert.Nil(t, owner.BlockOwnerDeletion)

	// a claim replaces a template volume of the same name
	assert.ElementsMatch(t, []corev1.Volume{
		claimVolume("datadir", "datadir-c-mysql-1"),
		claimVolume("extra", "extra-c-mysql-1"),
		configVolume,
	}, pod.Spec.Volumes)

	assert.Equal(t, before, sts, "the StatefulSet comes from the cache and must not change")
}

func TestStartedMySQLPods(t *testing.T) {
	tests := map[string]struct {
		crVersion   string
		pause       bool
		replicas    int32
		ready       int32
		staleStsGen bool
		started     int32
		change      func(pod *corev1.Pod) // applied to the last pod
		want        int32
	}{
		"all pods ready":                  {replicas: 3, ready: 3, want: 3},
		"one pod not ready":               {replicas: 3, ready: 2},
		"status is behind the spec":       {replicas: 3, ready: 3, staleStsGen: true},
		"older crVersion":                 {crVersion: "1.3.0", replicas: 3, ready: 3},
		"stays once set":                  {replicas: 3, ready: 1, started: 3, want: 3},
		"raised after a scale-up":         {replicas: 5, ready: 5, started: 3, want: 5},
		"kept during a scale-up":          {replicas: 5, ready: 4, started: 3, want: 3},
		"lowered by a scale-down":         {replicas: 1, ready: 0, started: 3, want: 1},
		"reset on pause":                  {pause: true, replicas: 3, ready: 3, started: 3},
		"reset when scaled to zero":       {replicas: 0, ready: 0, started: 3},
		"not set on a paused cluster":     {pause: true, replicas: 3, ready: 3},
		"not set on an empty StatefulSet": {replicas: 0, ready: 0},
		// terminating pods stay ready for a while and count as ready replicas,
		// so scaling to zero and back can look like a started cluster
		"a ready pod is terminating": {
			replicas: 3, ready: 3,
			change: func(pod *corev1.Pod) {
				pod.DeletionTimestamp = new(metav1.Now())
				pod.Finalizers = []string{"test/keep"}
			},
		},
		"a pod is not ready yet in the pod itself": {
			replicas: 3, ready: 3,
			change: func(pod *corev1.Pod) { pod.Status = corev1.PodStatus{Phase: corev1.PodPending} },
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := readDefaultCRForUpgrade("c", "ns")
			cr.Spec.CRVersion = "1.4.0"
			if tc.crVersion != "" {
				cr.Spec.CRVersion = tc.crVersion
			}
			cr.Spec.Pause = tc.pause

			cr.Status.StartedMySQLPods = tc.started

			sts := heldBackStatefulSet()
			sts.Spec.Replicas = new(tc.replicas)
			sts.Status.ReadyReplicas = tc.ready
			if tc.staleStsGen {
				sts.Status.ObservedGeneration = sts.Generation - 1
			}

			b := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr, sts).WithStatusSubresource(cr)
			for i := range tc.ready {
				pod := readyPod(fmt.Sprintf("c-mysql-%d", i), "ns")
				if tc.change != nil && i == tc.ready-1 {
					tc.change(&pod)
				}
				b.WithObjects(&pod)
			}
			cl := b.Build()
			r := &PerconaServerMySQLReconciler{Client: cl, APIReader: cl, Recorder: record.NewFakeRecorder(10)}
			require.NoError(t, r.reconcileMissingMySQLPods(t.Context(), cr))

			got := new(apiv1.PerconaServerMySQL)
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
			assert.Equal(t, tc.want, got.Status.StartedMySQLPods)
			assert.Equal(t, tc.want, cr.Status.StartedMySQLPods)
		})
	}

	// a PVC resize recreates the StatefulSet around the running pods
	t.Run("kept without a StatefulSet", func(t *testing.T) {
		cr := readDefaultCRForUpgrade("c", "ns")
		cr.Status.StartedMySQLPods = 3
		cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cr).WithStatusSubresource(cr).Build()
		r := &PerconaServerMySQLReconciler{Client: cl}
		require.NoError(t, r.reconcileMissingMySQLPods(t.Context(), cr))

		got := new(apiv1.PerconaServerMySQL)
		require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(cr), got))
		assert.Equal(t, int32(3), got.Status.StartedMySQLPods)
	})
}

// heldBackStatefulSet returns a StatefulSet of three replicas, one of them ready.
func heldBackStatefulSet() *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		Name:       "c-mysql",
		Namespace:  "ns",
		UID:        "sts-uid",
		Generation: 2,
		Spec: appsv1.StatefulSetSpec{
			Replicas:             new(int32(3)),
			ServiceName:          "c-mysql",
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{Name: "datadir"}},
		},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 2,
			ReadyReplicas:      1,
			UpdateRevision:     newRev,
		},
	}
}

type heldBackFixture struct {
	cr   *apiv1.PerconaServerMySQL
	sts  *appsv1.StatefulSet
	pods map[string]corev1.Pod
	pvcs map[string]corev1.PersistentVolumeClaim
}

// newHeldBackFixture is a cluster whose mysql-1 is gone while mysql-0 is not
// ready, which keeps an OrderedReady StatefulSet from recreating it.
func newHeldBackFixture() *heldBackFixture {
	f := &heldBackFixture{
		cr:  readDefaultCRForUpgrade("c", "ns"),
		sts: heldBackStatefulSet(),
		pods: map[string]corev1.Pod{
			"c-mysql-0": notReadyPod("c-mysql-0", "ns"),
			"c-mysql-2": readyPod("c-mysql-2", "ns"),
		},
		pvcs: make(map[string]corev1.PersistentVolumeClaim),
	}
	f.cr.Spec.CRVersion = "1.4.0"
	f.cr.Status.StartedMySQLPods = 3
	for _, name := range []string{"datadir-c-mysql-0", "datadir-c-mysql-1", "datadir-c-mysql-2"} {
		f.pvcs[name] = corev1.PersistentVolumeClaim{Name: name, Namespace: "ns"}
	}
	return f
}

func (f *heldBackFixture) setPhase(name string, phase corev1.PodPhase) {
	f.pods[name] = corev1.Pod{Name: name, Namespace: "ns", UID: types.UID(name + "-old"), Status: corev1.PodStatus{Phase: phase}}
}

func (f *heldBackFixture) client(t *testing.T, funcs interceptor.Funcs) client.Client {
	t.Helper()

	b := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(f.cr, f.sts).
		WithStatusSubresource(&apiv1.PerconaServerMySQL{}).WithInterceptorFuncs(funcs)
	for _, pod := range f.pods {
		b.WithObjects(&pod)
	}
	for _, pvc := range f.pvcs {
		b.WithObjects(&pvc)
	}
	return b.Build()
}

func drainEvents(r *record.FakeRecorder) []string {
	var events []string
	for len(r.Events) > 0 {
		events = append(events, <-r.Events)
	}
	return events
}

func TestReconcileMissingMySQLPods(t *testing.T) {
	const (
		created1 = "Normal MySQLPodCreated Created c-mysql-1, which the StatefulSet holds back until lower ordinals are ready"
		created2 = "Normal MySQLPodCreated Created c-mysql-2, which the StatefulSet holds back until lower ordinals are ready"
		failed1  = "Warning MySQLPodCreateFailed Could not create c-mysql-1, which the StatefulSet holds back until lower ordinals are ready: boom"
	)
	deleted1 := func(phase string) string {
		return "Normal MySQLFinishedPodDeleted Deleted " + phase + " pod c-mysql-1 to recreate it"
	}
	now := metav1.Now()

	tests := map[string]struct {
		change     func(f *heldBackFixture)
		wantPods   []string
		wantEvents []string
	}{
		"async": {
			change:     func(f *heldBackFixture) { f.cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync },
			wantPods:   []string{"c-mysql-0", "c-mysql-1", "c-mysql-2"},
			wantEvents: []string{created1},
		},
		"group replication": {
			change:     func(f *heldBackFixture) { f.cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeGR },
			wantPods:   []string{"c-mysql-0", "c-mysql-1", "c-mysql-2"},
			wantEvents: []string{created1},
		},
		"ordinal 0 is missing too": {
			change:     func(f *heldBackFixture) { delete(f.pods, "c-mysql-0") },
			wantPods:   []string{"c-mysql-1", "c-mysql-2"},
			wantEvents: []string{created1},
		},
		"two held back pods": {
			change:     func(f *heldBackFixture) { delete(f.pods, "c-mysql-2") },
			wantPods:   []string{"c-mysql-0", "c-mysql-1", "c-mysql-2"},
			wantEvents: []string{created1, created2},
		},
		"lower ordinal is ready": {
			change:   func(f *heldBackFixture) { f.pods["c-mysql-0"] = readyPod("c-mysql-0", "ns") },
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"cluster has not started": {
			change:   func(f *heldBackFixture) { f.cr.Status.StartedMySQLPods = 0 },
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"older crVersion": {
			change:   func(f *heldBackFixture) { f.cr.Spec.CRVersion = "1.3.0" },
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"paused": {
			change:   func(f *heldBackFixture) { f.cr.Spec.Pause = true },
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"status is behind the spec": {
			change:   func(f *heldBackFixture) { f.sts.Status.ObservedGeneration = 1 },
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"no update revision": {
			change:   func(f *heldBackFixture) { f.sts.Status.UpdateRevision = "" },
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"StatefulSet is being deleted": {
			change: func(f *heldBackFixture) {
				f.sts.DeletionTimestamp = &now
				f.sts.Finalizers = []string{"test/keep"}
			},
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"no claim templates": {
			change:   func(f *heldBackFixture) { f.sts.Spec.VolumeClaimTemplates = nil },
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"claim is missing": {
			change:   func(f *heldBackFixture) { delete(f.pvcs, "datadir-c-mysql-1") },
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"claim is being deleted": {
			change: func(f *heldBackFixture) {
				pvc := f.pvcs["datadir-c-mysql-1"]
				pvc.DeletionTimestamp = &now
				pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}
				f.pvcs["datadir-c-mysql-1"] = pvc
			},
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"claim of a second template is missing": {
			change: func(f *heldBackFixture) {
				f.sts.Spec.VolumeClaimTemplates = append(f.sts.Spec.VolumeClaimTemplates, corev1.PersistentVolumeClaim{Name: "extra"})
			},
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		// a scale-down keeps the claims, but the group may have changed since
		"scale-up over old claims waits its turn": {
			change:   func(f *heldBackFixture) { f.cr.Status.StartedMySQLPods = 1 },
			wantPods: []string{"c-mysql-0", "c-mysql-2"},
		},
		"scale-up waits its turn": {
			change:     func(f *heldBackFixture) { f.sts.Spec.Replicas = new(int32(4)) },
			wantPods:   []string{"c-mysql-0", "c-mysql-1", "c-mysql-2"},
			wantEvents: []string{created1},
		},
		"failed pod": {
			change:     func(f *heldBackFixture) { f.setPhase("c-mysql-1", corev1.PodFailed) },
			wantPods:   []string{"c-mysql-0", "c-mysql-2"},
			wantEvents: []string{deleted1("Failed")},
		},
		"succeeded pod": {
			change:     func(f *heldBackFixture) { f.setPhase("c-mysql-1", corev1.PodSucceeded) },
			wantPods:   []string{"c-mysql-0", "c-mysql-2"},
			wantEvents: []string{deleted1("Succeeded")},
		},
		"failed pod is already being deleted": {
			change: func(f *heldBackFixture) {
				f.setPhase("c-mysql-1", corev1.PodFailed)
				pod := f.pods["c-mysql-1"]
				pod.DeletionTimestamp = &now
				pod.Finalizers = []string{"test/keep"}
				f.pods["c-mysql-1"] = pod
			},
			wantPods: []string{"c-mysql-0", "c-mysql-1", "c-mysql-2"},
		},
		"failed ordinal 0 is left to the StatefulSet": {
			change: func(f *heldBackFixture) {
				f.setPhase("c-mysql-0", corev1.PodFailed)
				f.pods["c-mysql-1"] = readyPod("c-mysql-1", "ns")
			},
			wantPods: []string{"c-mysql-0", "c-mysql-1", "c-mysql-2"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newHeldBackFixture()
			tc.change(f)
			cl := f.client(t, interceptor.Funcs{})
			recorder := record.NewFakeRecorder(10)
			r := &PerconaServerMySQLReconciler{Client: cl, Recorder: recorder}

			require.NoError(t, r.reconcileMissingMySQLPods(t.Context(), f.cr))

			pods := new(corev1.PodList)
			require.NoError(t, cl.List(t.Context(), pods, client.InNamespace("ns")))
			var names []string
			for _, pod := range pods.Items {
				names = append(names, pod.Name)
				if _, existed := f.pods[pod.Name]; !existed {
					assert.Equal(t, newRev, pod.Labels[controllerRevisionHash])
				}
			}
			assert.ElementsMatch(t, tc.wantPods, names)
			assert.Equal(t, tc.wantEvents, drainEvents(recorder))
		})
	}

	t.Run("a deleted failed pod is recreated on the next pass", func(t *testing.T) {
		f := newHeldBackFixture()
		f.setPhase("c-mysql-1", corev1.PodFailed)
		cl := f.client(t, interceptor.Funcs{})
		recorder := record.NewFakeRecorder(10)
		r := &PerconaServerMySQLReconciler{Client: cl, Recorder: recorder}

		require.NoError(t, r.reconcileMissingMySQLPods(t.Context(), f.cr))
		require.NoError(t, r.reconcileMissingMySQLPods(t.Context(), f.cr))

		pod := new(corev1.Pod)
		require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Namespace: "ns", Name: "c-mysql-1"}, pod))
		assert.Empty(t, pod.Status.Phase)
		assert.Equal(t, []string{deleted1("Failed"), created1}, drainEvents(recorder))
	})

	failCreate := func(err error) interceptor.Funcs {
		return interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return err },
		}
	}

	t.Run("the StatefulSet created the pod first", func(t *testing.T) {
		f := newHeldBackFixture()
		exists := k8serrors.NewAlreadyExists(corev1.Resource("pods"), "c-mysql-1")
		recorder := record.NewFakeRecorder(10)
		r := &PerconaServerMySQLReconciler{Client: f.client(t, failCreate(exists)), Recorder: recorder}

		require.NoError(t, r.reconcileMissingMySQLPods(t.Context(), f.cr))
		assert.Empty(t, drainEvents(recorder))
	})

	t.Run("create fails", func(t *testing.T) {
		f := newHeldBackFixture()
		recorder := record.NewFakeRecorder(10)
		r := &PerconaServerMySQLReconciler{Client: f.client(t, failCreate(errors.New("boom"))), Recorder: recorder}

		require.EqualError(t, r.reconcileMissingMySQLPods(t.Context(), f.cr), "create pod c-mysql-1: boom")
		assert.Equal(t, []string{failed1}, drainEvents(recorder))
	})

	// events are rate limited per cluster, a repeated one would hide the rest
	t.Run("a failing create is reported once until the pod is back", func(t *testing.T) {
		f := newHeldBackFixture()
		refuse := true
		cl := f.client(t, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if refuse {
					return errors.New("boom")
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		recorder := record.NewFakeRecorder(10)
		r := &PerconaServerMySQLReconciler{Client: cl, Recorder: recorder}

		require.EqualError(t, r.reconcileMissingMySQLPods(t.Context(), f.cr), "create pod c-mysql-1: boom")
		require.EqualError(t, r.reconcileMissingMySQLPods(t.Context(), f.cr), "create pod c-mysql-1: boom")
		assert.Equal(t, []string{failed1}, drainEvents(recorder))

		refuse = false
		require.NoError(t, r.reconcileMissingMySQLPods(t.Context(), f.cr))
		require.NoError(t, r.reconcileMissingMySQLPods(t.Context(), f.cr))
		assert.Equal(t, []string{created1}, drainEvents(recorder))

		pod := new(corev1.Pod)
		require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Namespace: "ns", Name: "c-mysql-1"}, pod))
		require.NoError(t, cl.Delete(t.Context(), pod))
		refuse = true
		require.EqualError(t, r.reconcileMissingMySQLPods(t.Context(), f.cr), "create pod c-mysql-1: boom")
		assert.Equal(t, []string{failed1}, drainEvents(recorder))
	})
}

// A quota or an admission webhook can refuse the pod for as long as it likes,
// and forcing a promotion is then the way out, so the reconcile has to go on.
func TestReconcileGoesOnWithoutMissingPod(t *testing.T) {
	t.Setenv("DISABLE_TELEMETRY", "true")

	f := newHeldBackFixture()
	refused := false
	cl := f.client(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetName() == "c-mysql-1" {
				refused = true
				return errors.New("exceeded quota")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	r := &PerconaServerMySQLReconciler{
		Client:        cl,
		Scheme:        cl.Scheme(),
		ServerVersion: &platform.ServerVersion{Platform: platform.Kubernetes},
		Recorder:      record.NewFakeRecorder(10),
	}

	require.NoError(t, r.doReconcile(t.Context(), f.cr))
	assert.True(t, refused)
}

// Removing a cluster from a ClusterSet dissolves its group, and only a pod that
// starts alone creates a new one. The recovery scales the StatefulSet to zero
// and the same reconcile scales it back, so it has to reset the count.
func TestClusterSetRecoveryResetsStartedMySQLPods(t *testing.T) {
	f := newHeldBackFixture()
	cl := f.client(t, interceptor.Funcs{})
	r := &PerconaServerMySQLReconciler{
		Client:    cl,
		ClientCmd: &fakeClient{disableCheck: true, scripts: make([]fakeClientScript, 3)},
	}

	require.NoError(t, r.recoverClustersetReplicaCluster(t.Context(), f.cr, "pass", []corev1.Pod{f.pods["c-mysql-2"]}))

	got := new(appsv1.StatefulSet)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(f.sts), got))
	assert.Equal(t, int32(0), *got.Spec.Replicas)

	cr := new(apiv1.PerconaServerMySQL)
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(f.cr), cr))
	assert.Zero(t, cr.Status.StartedMySQLPods)
}
