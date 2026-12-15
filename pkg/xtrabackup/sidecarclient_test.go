package xtrabackup

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSidecarClientSendsCredentials(t *testing.T) {
	var user, pass string
	var ok bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok = r.BasicAuth()
		http.Error(w, "backup is not running", http.StatusNotFound)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	c := &sidecarClient{srcNode: u.Hostname(), password: "xb-pass"}

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/backup/", nil)
	require.NoError(t, err)
	resp, err := c.do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	assert.True(t, ok)
	assert.Equal(t, "xtrabackup", user)
	assert.Equal(t, "xb-pass", pass)
}
