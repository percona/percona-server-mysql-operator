package clientcmd

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

func TestNewExecutor(t *testing.T) {
	const execPath = "/api/v1/namespaces/ns/pods/p/exec"

	type env struct {
		config  *restclient.Config
		url     *url.URL
		methods func() []string
	}

	offline := func(tls restclient.TLSClientConfig) env {
		return env{
			config: &restclient.Config{Host: "https://localhost:6443", TLSClientConfig: tls},
			url:    &url.URL{Scheme: "https", Host: "localhost:6443", Path: execPath},
		}
	}

	tests := map[string]struct {
		setup         func(t *testing.T) env
		wantErrMsg    string
		wantStreamMsg string
		wantMethods   []string
	}{
		"valid config": {
			setup: func(t *testing.T) env { return offline(restclient.TLSClientConfig{}) },
		},
		"missing CA file": {
			setup: func(t *testing.T) env {
				return offline(restclient.TLSClientConfig{CAFile: filepath.Join(t.TempDir(), "missing.crt")})
			},
			wantErrMsg: "no such file or directory",
		},
		"malformed CA data": {
			setup: func(t *testing.T) env {
				f := filepath.Join(t.TempDir(), "bad.crt")
				require.NoError(t, os.WriteFile(f, []byte("not a cert"), 0o600))
				return offline(restclient.TLSClientConfig{CAFile: f})
			},
			wantErrMsg: "unable to parse bytes as PEM block",
		},
		"server rejects websocket upgrade falls back to SPDY": {
			setup: func(t *testing.T) env {
				var mu sync.Mutex
				var methods []string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					methods = append(methods, r.Method)
					mu.Unlock()
					http.Error(w, "upgrade not supported", http.StatusBadRequest)
				}))
				t.Cleanup(srv.Close)

				u, err := url.Parse(srv.URL + execPath)
				require.NoError(t, err)
				return env{
					config: &restclient.Config{Host: srv.URL},
					url:    u,
					methods: func() []string {
						mu.Lock()
						defer mu.Unlock()
						return methods
					},
				}
			},
			wantStreamMsg: "unable to upgrade connection",
			wantMethods:   []string{http.MethodGet, http.MethodPost},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			e := tc.setup(t)

			exec, err := newExecutor(e.config, e.url)
			if tc.wantErrMsg != "" {
				require.ErrorContains(t, err, tc.wantErrMsg)
				assert.Nil(t, exec)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, exec)

			if tc.wantStreamMsg == "" {
				return
			}
			err = exec.StreamWithContext(t.Context(), remotecommand.StreamOptions{Stdout: io.Discard})
			require.ErrorContains(t, err, tc.wantStreamMsg)
			assert.Equal(t, tc.wantMethods, e.methods())
		})
	}
}
