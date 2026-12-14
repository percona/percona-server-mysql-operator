package handler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
)

func TestRequireAuth(t *testing.T) {
	const pass = "xb-pass"

	tests := []struct {
		name     string
		auth     func(req *http.Request)
		password func() (string, error)
		want     int
	}{
		{name: "valid", auth: func(r *http.Request) { r.SetBasicAuth("xtrabackup", pass) }, want: http.StatusOK},
		{name: "no credentials", auth: func(*http.Request) {}, want: http.StatusUnauthorized},
		{name: "wrong password", auth: func(r *http.Request) { r.SetBasicAuth("xtrabackup", "nope") }, want: http.StatusUnauthorized},
		{name: "wrong user", auth: func(r *http.Request) { r.SetBasicAuth("operator", pass) }, want: http.StatusUnauthorized},
		{
			name:     "empty secret",
			auth:     func(r *http.Request) { r.SetBasicAuth("xtrabackup", "") },
			password: func() (string, error) { return "", nil },
			want:     http.StatusInternalServerError,
		},
		{
			name:     "unreadable secret",
			auth:     func(r *http.Request) { r.SetBasicAuth("xtrabackup", pass) },
			password: func() (string, error) { return "", errors.New("boom") },
			want:     http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			password := tt.password
			if password == nil {
				password = func() (string, error) { return pass, nil }
			}
			called := false
			h := RequireAuth(apiv1.UserXtraBackup, password, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
			}))

			req := httptest.NewRequest(http.MethodPost, "/backup/b1", nil)
			tt.auth(req)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			assert.Equal(t, tt.want, rec.Code)
			assert.Equal(t, tt.want == http.StatusOK, called)
		})
	}
}
