package ps

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql/gtid"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

const asyncUUID = "11111111-1111-1111-1111-111111111111"

func TestCoveringGTIDSet(t *testing.T) {
	const (
		a = asyncUUID + ":1-100"
		b = asyncUUID + ":1-200"
		c = "22222222-2222-2222-2222-222222222222:1-2"
	)
	for _, tc := range []struct {
		name      string
		positions []string
		want      string
		wantOK    bool
	}{
		{"interrupted clone", []string{"", a, b}, b, true},
		{"tied complete sets", []string{a, b, b}, b, true},
		{"all equal", []string{a, a, a}, a, true},
		{"all empty", []string{"", "", ""}, "", true},
		{"multiple sources", []string{b, a + ",\n" + c, b + "," + c}, b + "," + c, true},
		{"divergent sources", []string{a, b, c}, "", false},
		{"gap in history", []string{a, asyncUUID + ":1-98:100-200", ""}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sets []gtid.Set
			for _, position := range tc.positions {
				s, err := gtid.Parse(position)
				require.NoError(t, err)
				sets = append(sets, s)
			}
			got := coveringGTIDSet(sets)
			require.Equal(t, tc.wantOK, got >= 0)
			if got >= 0 {
				want, err := gtid.Parse(tc.want)
				require.NoError(t, err)
				require.Equal(t, want, sets[got])
			}
		})
	}
}

type splitTopologyCmd struct {
	fakeDiscoverClientCmd
	instances   []*orchestrator.Instance
	positions   map[string]string
	sources     map[string]string
	writable    map[string]bool
	recoveries  []orchestrator.Recovery
	manual      bool
	unreachable string
}

func (f *splitTopologyCmd) Exec(_ context.Context, pod *corev1.Pod, _ string, cmd []string, _ io.Reader, out, _ io.Writer, _ bool) error {
	q := strings.Join(cmd, " ")
	switch {
	case strings.Contains(q, "api/discover/"):
		_, err := io.WriteString(out, `{"Code":"OK"}`)
		return err
	case strings.Contains(q, "api/all-instances"):
		return json.NewEncoder(out).Encode(f.instances)
	case strings.Contains(q, "api/audit-recovery"):
		return json.NewEncoder(out).Encode(f.recoveries)
	case strings.Contains(q, "no-bootstrap"):
		if f.manual {
			_, err := io.WriteString(out, "/var/lib/mysql/no-bootstrap")
			return err
		}
		return nil
	case strings.Contains(q, "@@global.gtid_executed"):
		if pod.Name == f.unreachable {
			return fmt.Errorf("connection refused")
		}
		writable := 0
		if f.writable[pod.Name] {
			writable = 1
		}
		_, err := fmt.Fprintf(out, "%s\t%s\t%s\t%d\n", pod.Name, f.positions[pod.Name], f.sources[pod.Name], writable)
		return err
	}
	return fmt.Errorf("unexpected exec on %s", pod.Name)
}

type splitFixture struct {
	cr      *apiv1.PerconaServerMySQL
	cmd     *splitTopologyCmd
	pods    []*corev1.Pod
	builder *fake.ClientBuilder
}

func (f *splitFixture) addBackup(state apiv1.BackupState) *apiv1.PerconaServerMySQLBackup {
	b := new(apiv1.PerconaServerMySQLBackup)
	b.Name, b.Namespace = "backup", f.cr.Namespace
	b.Spec.ClusterName, b.Status.State = f.cr.Name, state
	f.builder.WithObjects(b)
	return b
}

func newSplitFixture(t *testing.T) *splitFixture {
	t.Helper()
	cr, err := readDefaultCR("async", "ns")
	require.NoError(t, err)
	cr.Spec.MySQL.ClusterType = apiv1.ClusterTypeAsync
	cr.Spec.MySQL.Size = 3
	cr.Spec.Orchestrator.Enabled = true
	cr.Spec.Orchestrator.Size = 3
	sts := &appsv1.StatefulSet{Name: mysql.Name(cr), Namespace: cr.Namespace, UID: "sts"}
	sts.Status.UpdateRevision = "rev"
	orc := readyPod(orchestrator.PodName(cr, 0), cr.Namespace)
	orc.Labels = orchestrator.MatchLabels(cr)
	orcSTS := &appsv1.StatefulSet{Name: orchestrator.Name(cr), Namespace: cr.Namespace}
	orcSTS.Status.ReadyReplicas = 1
	secret := &corev1.Secret{Name: cr.InternalSecretName(), Namespace: cr.Namespace, Data: map[string][]byte{string(apiv1.UserOperator): []byte("test")}}
	fc := &splitTopologyCmd{positions: map[string]string{}, sources: map[string]string{}, writable: map[string]bool{}}
	builder := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(sts, orcSTS, &orc, secret).
		WithIndex(&apiv1.PerconaServerMySQLBackup{}, "spec.clusterName", func(o client.Object) []string {
			return []string{o.(*apiv1.PerconaServerMySQLBackup).Spec.ClusterName}
		})
	var pods []*corev1.Pod
	for i, pos := range []string{"", asyncUUID + ":1-200", asyncUUID + ":1-300"} {
		p := readyPod(mysql.PodName(cr, i), cr.Namespace)
		p.Labels = mysql.MatchLabels(cr)
		p.Labels[controllerRevisionHash] = "rev"
		p.UID = types.UID(p.Name)
		p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		pods = append(pods, &p)
		fc.positions[p.Name] = pos
		host := mysql.FQDN(cr, i)
		fc.instances = append(fc.instances, &orchestrator.Instance{Alias: p.Name, ClusterName: host, Key: orchestrator.InstanceKey{Hostname: host, Port: 3306}, ReadOnly: true, IsLastCheckValid: true})
	}
	return &splitFixture{cr, fc, pods, builder}
}

func TestReconcileAsyncSplitTopology(t *testing.T) {
	ctx := t.Context()
	name := func(i int) string { return fmt.Sprintf("async-mysql-%d", i) }
	for _, tc := range []struct {
		name    string
		change  func(*splitFixture)
		want    []int
		wantErr string
	}{
		{name: "recover", want: []int{2}},
		{name: "tie", want: []int{1}, change: func(f *splitFixture) { f.cmd.positions[name(1)] = f.cmd.positions[name(2)] }},
		{name: "all tied", want: []int{0}, change: func(f *splitFixture) {
			f.cmd.positions[name(0)] = f.cmd.positions[name(2)]
			f.cmd.positions[name(1)] = f.cmd.positions[name(2)]
		}},
		{name: "diverged", change: func(f *splitFixture) { f.cmd.positions[name(0)] = asyncUUID + ":301" }},
		{name: "kept source is writable", want: []int{2}, change: func(f *splitFixture) { f.cmd.writable[name(2)] = true }},
		{name: "writable source wins a tie", want: []int{2}, change: func(f *splitFixture) {
			f.cmd.positions[name(1)] = f.cmd.positions[name(2)]
			f.cmd.writable[name(2)] = true
		}},
		{name: "writable source does not cover", change: func(f *splitFixture) { f.cmd.writable[name(1)] = true }},
		{name: "two writable sources", change: func(f *splitFixture) {
			f.cmd.writable[name(1)] = true
			f.cmd.writable[name(2)] = true
		}},
		{name: "replica of the kept source", want: []int{0, 2}, change: func(f *splitFixture) {
			f.cmd.sources[name(0)] = mysql.PodFQDN(f.cr, f.pods[2])
		}},
		{name: "replica of another source", change: func(f *splitFixture) {
			f.cmd.sources[name(0)] = mysql.PodFQDN(f.cr, f.pods[1])
		}},
		{name: "a single source left", change: func(f *splitFixture) {
			f.cmd.sources[name(0)] = mysql.PodFQDN(f.cr, f.pods[2])
			f.cmd.sources[name(1)] = mysql.PodFQDN(f.cr, f.pods[2])
		}},
		{name: "stale Orchestrator roles", want: []int{2}, change: func(f *splitFixture) {
			f.cmd.instances[2].ReadOnly = false
			f.cmd.instances[0].MasterKey = f.cmd.instances[1].Key
		}},
		{name: "most advanced pod not discovered", want: []int{2}, change: func(f *splitFixture) {
			f.cmd.instances = f.cmd.instances[:2]
		}},
		{name: "unreachable former instance", want: []int{2}, change: func(f *splitFixture) {
			f.cmd.instances = append(f.cmd.instances, &orchestrator.Instance{Alias: name(3)})
		}},
		{name: "not ready", change: func(f *splitFixture) { f.pods[2].Status.Conditions = nil }},
		{name: "missing", want: []int{0, 1}, change: func(f *splitFixture) { f.pods = f.pods[:2] }},
		{name: "recently recreated", change: func(f *splitFixture) { f.pods[2].CreationTimestamp = metav1.Now() }},
		{name: "disabled", change: func(f *splitFixture) { f.cr.Spec.MySQL.AutoRecovery = false }},
		{name: "no PVC", change: func(f *splitFixture) { f.cr.Spec.MySQL.VolumeSpec.PersistentVolumeClaim = nil }},
		{name: "manual recovery", change: func(f *splitFixture) { f.cmd.manual = true }},
		{name: "active recovery", change: func(f *splitFixture) { f.cmd.recoveries = []orchestrator.Recovery{{IsActive: true}} }},
		{name: "pending rollout", want: []int{2}, change: func(f *splitFixture) { f.pods[2].Labels[controllerRevisionHash] = "old" }},
		{name: "backup", change: func(f *splitFixture) { f.addBackup(apiv1.BackupRunning) }},
		// A suspended backup waits for the cluster to be ready, so it must
		// not keep recovery from making it ready.
		{name: "suspended backup", want: []int{2}, change: func(f *splitFixture) { f.addBackup(apiv1.BackupSuspended) }},
		{name: "finished backup", want: []int{2}, change: func(f *splitFixture) { f.addBackup(apiv1.BackupSucceeded) }},
		{name: "backup of another cluster", want: []int{2}, change: func(f *splitFixture) {
			b := f.addBackup(apiv1.BackupRunning)
			b.Spec.ClusterName = "other"
		}},
		{name: "restore", change: func(f *splitFixture) {
			l := new(coordinationv1.Lease)
			l.Name, l.Namespace = naming.RestoreLeaseName(f.cr.Name), f.cr.Namespace
			f.builder.WithObjects(l)
		}},
		{name: "unreachable", wantErr: "connection refused", change: func(f *splitFixture) { f.cmd.unreachable = name(2) }},
		{name: "invalid GTID", wantErr: "parse GTIDs", change: func(f *splitFixture) { f.cmd.positions[name(2)] = "invalid" }},
		{name: "second delete fails", want: []int{1, 2}, wantErr: "delete failed", change: func(f *splitFixture) {
			f.builder.WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if obj.GetName() == name(1) {
						return fmt.Errorf("delete failed")
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSplitFixture(t)
			if tc.change != nil {
				tc.change(f)
			}
			for _, p := range f.pods {
				f.builder.WithObjects(p)
			}
			cr, fc, builder := f.cr, f.cmd, f.builder
			cl := builder.Build()
			recorder := record.NewFakeRecorder(10)
			r := &PerconaServerMySQLReconciler{Client: cl, ClientCmd: fc, Recorder: recorder}
			err := r.reconcileReplication(ctx, cr)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			if len(tc.want) > 0 {
				// While replacements are absent, do not delete any more pods.
				require.NoError(t, r.reconcileReplication(ctx, cr))
			}
			pods, err := k8s.PodsByLabels(ctx, cl, mysql.MatchLabels(cr), cr.Namespace)
			require.NoError(t, err)
			if tc.want == nil {
				require.Len(t, pods, 3)
				return
			}
			var got, want []string
			for _, p := range pods {
				got = append(got, p.Name)
			}
			for _, i := range tc.want {
				want = append(want, name(i))
			}
			require.ElementsMatch(t, want, got)
			if len(want) == 1 {
				require.Len(t, recorder.Events, len(f.pods)-1)
				for _, pod := range f.pods {
					if pod.Name != want[0] {
						require.Equal(t, fmt.Sprintf("Normal AsyncReplicaRestart Restarting %s to rejoin %s", pod.Name, want[0]), <-recorder.Events)
					}
				}
			}
		})
	}
}

// A restart that stops partway leaves a replica of the kept source next to
// the remaining sources. The next attempt must restart those, not stall.
func TestReconcileAsyncSplitTopologyResumes(t *testing.T) {
	ctx := t.Context()
	f := newSplitFixture(t)
	failed := false
	f.builder.WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == f.pods[1].Name && !failed {
				failed = true
				return fmt.Errorf("delete failed")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	for _, p := range f.pods {
		f.builder.WithObjects(p)
	}
	cl := f.builder.Build()
	r := &PerconaServerMySQLReconciler{Client: cl, ClientCmd: f.cmd, Recorder: record.NewFakeRecorder(10)}

	require.ErrorContains(t, r.reconcileReplication(ctx, f.cr), "delete failed")

	// mysql-0 comes back as a replica of mysql-2.
	rejoined := f.pods[0].DeepCopy()
	rejoined.ResourceVersion = ""
	require.NoError(t, cl.Create(ctx, rejoined))
	f.cmd.positions[rejoined.Name] = f.cmd.positions[f.pods[2].Name]
	f.cmd.sources[rejoined.Name] = mysql.PodFQDN(f.cr, f.pods[2])
	f.cmd.writable[f.pods[2].Name] = true // Orchestrator fixes the non-writable source.

	require.NoError(t, r.reconcileReplication(ctx, f.cr))

	pods, err := k8s.PodsByLabels(ctx, cl, mysql.MatchLabels(f.cr), f.cr.Namespace)
	require.NoError(t, err)
	var got []string
	for _, p := range pods {
		got = append(got, p.Name)
	}
	require.ElementsMatch(t, []string{f.pods[0].Name, f.pods[2].Name}, got)
}
