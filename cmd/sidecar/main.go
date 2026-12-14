package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/percona/percona-server-mysql-operator/cmd/bootstrap/utils"
	"github.com/percona/percona-server-mysql-operator/cmd/sidecar/handler"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

func newMux(secret handler.SecretFunc) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("/health/", func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintf(w, "OK")
	})
	mux.Handle("/backup/", handler.RequireBackupAuth(secret, handler.Backup()))
	mux.Handle("/backup/checkpoint-info", handler.RequireBackupAuth(secret, http.HandlerFunc(handler.GetBackupInfoFunc))) // Deprecated: use /backup/info instead
	mux.Handle("/backup/info", handler.RequireBackupAuth(secret, http.HandlerFunc(handler.GetBackupInfoFunc)))
	mux.Handle("/logs/", handler.RequireBackupAuth(secret, http.HandlerFunc(handler.LogsHandlerFunc)))
	mux.Handle("/failover/stream", handler.FailoverStream(secret))

	return mux
}

func startServer() *http.Server {
	log := logf.Log.WithName("startServer")
	mux := newMux(utils.GetSecret)

	srv := &http.Server{
		Addr:              ":" + strconv.Itoa(mysql.SidecarHTTPPort),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Info("starting http server")
		// always returns error. ErrServerClosed on graceful close
		if err := srv.ListenAndServe(); err != http.ErrServerClosed {
			log.Error(err, "http server failed")
		}
	}()

	return srv
}

func main() {
	log := logf.Log.WithName("sidecar")

	opts := zap.Options{Development: true}
	logf.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	srv := startServer()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	<-stop

	log.Info("received interrupt signal, shutting down http server")

	// TODO: should this timeout use terminationGracePeriodSeconds?
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		log.Error(err, "graceful shutdown failed")
		os.Exit(1)
	}

	os.Exit(0)
}
