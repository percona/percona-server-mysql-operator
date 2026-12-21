package ps

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	restclient "k8s.io/client-go/rest"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

type fakeDiscoverClientCmd struct {
	commands []string
	err      error
	stdout   string
	// stdoutByHost overrides stdout for commands that contain the key
	stdoutByHost map[string]string
}

func (f *fakeDiscoverClientCmd) Exec(_ context.Context, _ *corev1.Pod, _ string, cmd []string, _ io.Reader, stdout, _ io.Writer, _ bool) error {
	c := strings.Join(cmd, " ")
	f.commands = append(f.commands, c)
	if stdout != nil {
		out := f.stdout
		for host, o := range f.stdoutByHost {
			if strings.Contains(c, host) {
				out = o
			}
		}
		if out == "" {
			out = `{"Code":"OK","Message":"Instance discovered"}`
		}
		_, _ = stdout.Write([]byte(out))
	}
	return f.err
}

func (f *fakeDiscoverClientCmd) REST() restclient.Interface { return nil }

func (f *fakeDiscoverClientCmd) Config() *restclient.Config { return nil }

func bootstrappedPod(name string) corev1.Pod {
	return corev1.Pod{
		Name: name, Namespace: "ns",
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: mysql.AppName, Started: new(true)},
			},
		},
	}
}

func TestDiscoverMissingInstances(t *testing.T) {
	cr := &apiv1.PerconaServerMySQL{}
	cr.Name = "cluster1"
	cr.Namespace = "ns"

	pods := []corev1.Pod{
		bootstrappedPod("cluster1-mysql-0"),
		bootstrappedPod("cluster1-mysql-1"),
		bootstrappedPod("cluster1-mysql-2"),
	}

	t.Run("discovers the pod orchestrator does not know", func(t *testing.T) {
		instances := []*orchestrator.Instance{{Alias: "cluster1-mysql-0"}, {Alias: "cluster1-mysql-1"}}
		cliCmd := &fakeDiscoverClientCmd{}
		r := &PerconaServerMySQLReconciler{ClientCmd: cliCmd}

		r.discoverMissingInstances(t.Context(), cr, &corev1.Pod{}, instances, pods)

		require.Len(t, cliCmd.commands, 1)
		assert.Contains(t, cliCmd.commands[0], "api/discover/cluster1-mysql-2.cluster1-mysql.ns/3306")
	})

	t.Run("discovers nothing when the topology is complete", func(t *testing.T) {
		instances := []*orchestrator.Instance{
			{Alias: "cluster1-mysql-0"}, {Alias: "cluster1-mysql-1"}, {Alias: "cluster1-mysql-2"},
		}
		cliCmd := &fakeDiscoverClientCmd{}
		r := &PerconaServerMySQLReconciler{ClientCmd: cliCmd}

		r.discoverMissingInstances(t.Context(), cr, &corev1.Pod{}, instances, pods)

		assert.Empty(t, cliCmd.commands)
	})

	t.Run("skips a pod that has not bootstrapped yet", func(t *testing.T) {
		starting := corev1.Pod{
			Name: "cluster1-mysql-2", Namespace: "ns",
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: mysql.AppName, Started: new(false)},
				},
			},
		}
		instances := []*orchestrator.Instance{{Alias: "cluster1-mysql-0"}, {Alias: "cluster1-mysql-1"}}
		cliCmd := &fakeDiscoverClientCmd{}
		r := &PerconaServerMySQLReconciler{ClientCmd: cliCmd}

		r.discoverMissingInstances(t.Context(), cr, &corev1.Pod{}, instances, []corev1.Pod{starting})

		assert.Empty(t, cliCmd.commands)
	})

	t.Run("a pod that is not up yet is left for the next reconcile", func(t *testing.T) {
		instances := []*orchestrator.Instance{{Alias: "cluster1-mysql-0"}, {Alias: "cluster1-mysql-1"}}
		cliCmd := &fakeDiscoverClientCmd{stdout: `{"Code":"ERROR","Message":"Cannot discover instance"}`}
		r := &PerconaServerMySQLReconciler{ClientCmd: cliCmd}

		r.discoverMissingInstances(t.Context(), cr, &corev1.Pod{}, instances, pods)

		assert.Len(t, cliCmd.commands, 1, "the attempt still has to be made")
	})
}

func TestDiscoverAnyInstance(t *testing.T) {
	cr := &apiv1.PerconaServerMySQL{}
	cr.Name = "cluster1"
	cr.Namespace = "ns"

	noSuchHost := `{"Code":"ERROR","Message":"dial tcp: lookup cluster1-mysql-0.cluster1-mysql.ns on 10.0.0.10:53: no such host"}`

	t.Run("discovers the first pod by its own address", func(t *testing.T) {
		cliCmd := &fakeDiscoverClientCmd{}
		r := &PerconaServerMySQLReconciler{ClientCmd: cliCmd}

		err := r.discoverAnyInstance(t.Context(), cr, &corev1.Pod{}, []corev1.Pod{
			bootstrappedPod("cluster1-mysql-0"),
			bootstrappedPod("cluster1-mysql-1"),
		})

		require.NoError(t, err)
		require.Len(t, cliCmd.commands, 1)
		assert.Contains(t, cliCmd.commands[0], "api/discover/cluster1-mysql-0.cluster1-mysql.ns/3306")
	})

	t.Run("an unreachable pod does not stop the others", func(t *testing.T) {
		cliCmd := &fakeDiscoverClientCmd{stdoutByHost: map[string]string{"cluster1-mysql-0": noSuchHost}}
		r := &PerconaServerMySQLReconciler{ClientCmd: cliCmd}

		err := r.discoverAnyInstance(t.Context(), cr, &corev1.Pod{}, []corev1.Pod{
			bootstrappedPod("cluster1-mysql-0"),
			bootstrappedPod("cluster1-mysql-1"),
		})

		require.NoError(t, err)
		require.Len(t, cliCmd.commands, 2)
		assert.Contains(t, cliCmd.commands[1], "api/discover/cluster1-mysql-1.cluster1-mysql.ns/3306")
	})

	t.Run("a pod that has not bootstrapped is not tried", func(t *testing.T) {
		pending := corev1.Pod{}
		pending.Name = "cluster1-mysql-0"
		cliCmd := &fakeDiscoverClientCmd{}
		r := &PerconaServerMySQLReconciler{ClientCmd: cliCmd}

		err := r.discoverAnyInstance(t.Context(), cr, &corev1.Pod{}, []corev1.Pod{
			pending,
			bootstrappedPod("cluster1-mysql-1"),
		})

		require.NoError(t, err)
		require.Len(t, cliCmd.commands, 1)
		assert.Contains(t, cliCmd.commands[0], "api/discover/cluster1-mysql-1.cluster1-mysql.ns/3306")
	})

	t.Run("no bootstrapped pod", func(t *testing.T) {
		cliCmd := &fakeDiscoverClientCmd{}
		r := &PerconaServerMySQLReconciler{ClientCmd: cliCmd}

		err := r.discoverAnyInstance(t.Context(), cr, &corev1.Pod{}, []corev1.Pod{{}})

		require.ErrorIs(t, err, errNoBootstrappedMySQL)
		assert.Empty(t, cliCmd.commands)
	})

	t.Run("every pod fails", func(t *testing.T) {
		cliCmd := &fakeDiscoverClientCmd{stdout: noSuchHost}
		r := &PerconaServerMySQLReconciler{ClientCmd: cliCmd}

		err := r.discoverAnyInstance(t.Context(), cr, &corev1.Pod{}, []corev1.Pod{
			bootstrappedPod("cluster1-mysql-0"),
			bootstrappedPod("cluster1-mysql-1"),
		})

		require.ErrorIs(t, err, orchestrator.ErrNoSuchHost)
		assert.Len(t, cliCmd.commands, 2)
	})
}
