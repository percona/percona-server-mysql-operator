package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/go-logr/logr/funcr"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/percona/percona-server-mysql-operator/cmd/bootstrap/async"
	"github.com/percona/percona-server-mysql-operator/cmd/bootstrap/gr"
	"github.com/percona/percona-server-mysql-operator/cmd/bootstrap/utils"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

const terminationLogPath = "/dev/termination-log"

func main() {
	f, err := os.OpenFile(filepath.Join(mysql.DataMountPath, "bootstrap.log"), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0666)
	if err != nil {
		log.Fatalf("error opening file: %v", err)
	}
	defer f.Close()

	mw := io.MultiWriter(os.Stderr, f)
	log.SetOutput(mw)
	logf.SetLogger(funcr.New(func(_, args string) { log.Print(args) }, funcr.Options{}))

	if err := utils.CheckClustersetRecovery(); err != nil {
		log.Fatalf("failed to check clusterset recovery: %v", err)
	}

	requested, rFile := utils.ManualRecoveryRequested()
	if requested {
		log.Printf("%s exists. exiting...", rFile)
		os.Exit(0)
	}

	exists, err := utils.LockExists("bootstrap")
	if err != nil {
		log.Fatalf("failed to check bootstrap.lock: %s", err)
	}
	if exists {
		log.Printf("Waiting for bootstrap.lock to be deleted")
		if err = utils.WaitLockRemoval("bootstrap"); err != nil {
			log.Fatalf("failed to wait for bootstrap.lock: %s", err)
		}
	}

	log.Println("Waiting for MySQL ready state")
	if err := utils.WaitForMySQLReadyState(); err != nil {
		log.Fatalf("Failed to wait for ready MySQL state: %s", err)
	}
	log.Println("MySQL is ready")

	ctx := context.Background()

	clusterType := os.Getenv("CLUSTER_TYPE")
	switch clusterType {
	case "group-replication":
		if err := gr.Bootstrap(ctx); err != nil {
			failBootstrap(err)
		}
	case "async":
		if err := async.Bootstrap(ctx); err != nil {
			failBootstrap(err)
		}
	default:
		log.Fatalf("Invalid cluster type: %v", clusterType)
	}
}

func failBootstrap(err error) {
	if rerr := reportBootstrapFailure(terminationLogPath, err); rerr != nil {
		log.Printf("WARNING: failed to report bootstrap failure: %v", rerr)
	}
	log.Fatalf("bootstrap failed: %v", err)
}

func reportBootstrapFailure(path string, err error) error {
	f, ok := errors.AsType[*mysql.BootstrapFailure](err)
	if !ok {
		return nil
	}

	msg, err := f.TerminationMessage()
	if err != nil {
		return fmt.Errorf("encode bootstrap failure: %w", err)
	}
	if err := os.WriteFile(path, msg, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
