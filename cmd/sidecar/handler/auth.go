package handler

import (
	"crypto/subtle"
	"errors"
	"log"
	"net/http"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/cmd/bootstrap/utils"
)

func checkBasicAuth(req *http.Request, user apiv1.SystemUser, password func() (string, error)) (bool, error) {
	want, err := password()
	if err != nil {
		return false, err
	}
	if want == "" {
		return false, errors.New("the " + string(user) + " password is empty")
	}

	u, pass, ok := req.BasicAuth()
	if !ok || u != string(user) {
		return false, nil
	}

	return subtle.ConstantTimeCompare([]byte(pass), []byte(want)) == 1, nil
}

func RequireAuth(user apiv1.SystemUser, password func() (string, error), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ok, err := checkBasicAuth(req, user, password)
		if err != nil {
			log.Printf("ERROR: failed to check credentials: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !ok {
			log.Printf("ERROR: authentication failed for %s %s from %s", req.Method, req.URL.Path, req.RemoteAddr)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, req)
	})
}

func RequireBackupAuth(next http.Handler) http.Handler {
	return RequireAuth(apiv1.UserXtraBackup, func() (string, error) { return utils.GetSecret(apiv1.UserXtraBackup) }, next)
}
