package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
)

const (
	xtrabackupPass = "xb-pass"
	operatorPass   = "op-pass"
)

func fakeSecret(user apiv1.SystemUser) (string, error) {
	switch user {
	case apiv1.UserXtraBackup:
		return xtrabackupPass, nil
	case apiv1.UserOperator:
		return operatorPass, nil
	}
	return "", errors.New("unexpected user " + string(user))
}

type route struct {
	method string
	path   string
	user   apiv1.SystemUser
	pass   string
}

func routes() []route {
	xb := func(method, path string) route {
		return route{method: method, path: path, user: apiv1.UserXtraBackup, pass: xtrabackupPass}
	}
	return []route{
		xb(http.MethodPost, "/backup/b1"),
		xb(http.MethodGet, "/backup/"),
		xb(http.MethodDelete, "/backup/b1"),
		xb(http.MethodPost, "/backup/info"),
		xb(http.MethodPost, "/backup/info/"),
		xb(http.MethodPost, "/backup/checkpoint-info"),
		xb(http.MethodGet, "/logs/b1"),
		xb(http.MethodGet, "/backup"),
		xb(http.MethodGet, "/logs"),
		xb(http.MethodGet, "//backup/"),
		xb(http.MethodGet, "/health/../backup/"),
		{method: http.MethodPost, path: "/failover/stream", user: apiv1.UserOperator, pass: operatorPass},
	}
}

func do(t *testing.T, srv *httptest.Server, method, path string, auth func(*http.Request)) (int, string) {
	t.Helper()

	body := `{"destination":"x","type":"s3","s3":{"bucket":"b","endpointUrl":"http://127.0.0.1:1","accessKey":"a","secretKey":"s"}}`
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	auth(req)

	client := srv.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, string(data)
}

func TestMuxRoutes(t *testing.T) {
	srv := httptest.NewServer(newMux(fakeSecret))
	defer srv.Close()

	for _, r := range routes() {
		other := apiv1.UserOperator
		if r.user == apiv1.UserOperator {
			other = apiv1.UserXtraBackup
		}
		otherPass, err := fakeSecret(other)
		require.NoError(t, err)

		cases := map[string]func(*http.Request){
			"no credentials": func(*http.Request) {},
			"wrong password": func(req *http.Request) { req.SetBasicAuth(string(r.user), "wrong") },
			"other user":     func(req *http.Request) { req.SetBasicAuth(string(other), otherPass) },
			"root":           func(req *http.Request) { req.SetBasicAuth(string(apiv1.UserRoot), r.pass) },
		}
		for name, auth := range cases {
			t.Run(r.method+" "+r.path+"/"+name, func(t *testing.T) {
				code, _ := do(t, srv, r.method, r.path, auth)
				assert.Equal(t, http.StatusUnauthorized, code)
			})
		}
	}
}

func TestMuxRoutesSystemUser(t *testing.T) {
	srv := httptest.NewServer(newMux(fakeSecret))
	defer srv.Close()

	code, body := do(t, srv, http.MethodGet, "/backup/", func(req *http.Request) {
		req.SetBasicAuth(string(apiv1.UserXtraBackup), xtrabackupPass)
	})
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "backup is not running\n", body)

	code, _ = do(t, srv, http.MethodPost, "/failover/stream", func(req *http.Request) {
		req.SetBasicAuth(string(apiv1.UserOperator), operatorPass)
	})
	assert.NotEqual(t, http.StatusUnauthorized, code)
}

func TestMuxHealth(t *testing.T) {
	srv := httptest.NewServer(newMux(fakeSecret))
	defer srv.Close()

	code, body := do(t, srv, http.MethodGet, "/health/", func(*http.Request) {})
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "OK", body)
}
