/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"flag"
	"os"
	"strconv"
	"strings"

	cmscheme "github.com/cert-manager/cert-manager/pkg/client/clientset/versioned/scheme"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	uzap "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	coordv1 "k8s.io/api/coordination/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
	"github.com/percona/percona-server-mysql-operator/pkg/controller/ps"
	"github.com/percona/percona-server-mysql-operator/pkg/controller/psbackup"
	"github.com/percona/percona-server-mysql-operator/pkg/controller/psclusterset"
	"github.com/percona/percona-server-mysql-operator/pkg/controller/psrestore"
	"github.com/percona/percona-server-mysql-operator/pkg/platform"
	"github.com/percona/percona-server-mysql-operator/pkg/xtrabackup"
	"github.com/percona/percona-server-mysql-operator/pkg/xtrabackup/storage"
)

var (
	GitCommit string
	BuildTime string
	scheme    = runtime.NewScheme()
	setupLog  = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(apiv1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddrFlag string
	var enableLeaderElectionFlag bool
	var probeAddrFlag string
	flag.StringVar(&metricsAddrFlag, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddrFlag, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElectionFlag, "leader-elect", true,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")

	opts := zap.Options{
		Encoder: getLogEncoder(setupLog),
		Level:   getLogLevel(setupLog),
		// We rely on github.com/pkg/errors to capture stacktrace on the error itself.
		// Zap's stacktrace on log.Error only adds the logger call site from controller-runtime,
		// which is redundant and obscures the real failure stack.
		StacktraceLevel: zapcore.PanicLevel,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	setupLog.Info("Build info", "GitCommit", GitCommit, "BuildTime", BuildTime)

	if ps.ValidateTelemetryEnv() != nil {
		setupLog.Info("Invalid DISABLE_TELEMETRY value, telemetry stays enabled", "value", os.Getenv("DISABLE_TELEMETRY"))
	}

	ctx := ctrl.SetupSignalHandler()

	options, err := configureOptions(metricsAddrFlag, probeAddrFlag, enableLeaderElectionFlag)
	if err != nil {
		setupLog.Error(err, "failed to configure manager options")
		os.Exit(1)
	}

	// Get a config to talk to the apiserver
	config, err := ctrl.GetConfig()
	if err != nil {
		setupLog.Error(err, "")
		os.Exit(1)
	}
	mgr, err := ctrl.NewManager(config, options)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	nsClient := mgr.GetClient()
	if err := cleanupLeaderElectionLease(ctx, nsClient, options); err != nil {
		setupLog.Error(err, "unable to clean up leader election Lease")
		os.Exit(1)
	}

	cliCmd, err := clientcmd.NewClient()
	if err != nil {
		setupLog.Error(err, "unable to create clientcmd")
		os.Exit(1)
	}

	serverVersion, err := platform.GetServerVersion(cliCmd)
	if err != nil {
		setupLog.Error(err, "unable to get server version")
		os.Exit(1)
	}
	// Setup Scheme for cert-manager resources
	if err := cmscheme.AddToScheme(mgr.GetScheme()); err != nil {
		setupLog.Error(err, "unable to add cert-manager scheme")
		os.Exit(1)
	}

	if err = (&ps.PerconaServerMySQLReconciler{
		Client:        nsClient,
		Scheme:        mgr.GetScheme(),
		ServerVersion: serverVersion,
		Recorder:      mgr.GetEventRecorderFor("ps-controller"),
		ClientCmd:     cliCmd,
		Crons:         ps.NewCronRegistry(),
		APIReader:     mgr.GetAPIReader(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ps-controller")
		os.Exit(1)
	}
	if err = (&psbackup.PerconaServerMySQLBackupReconciler{
		Client:           nsClient,
		Scheme:           mgr.GetScheme(),
		ServerVersion:    serverVersion,
		ClientCmd:        cliCmd,
		NewSidecarClient: xtrabackup.NewSidecarClient,
		NewStorageClient: storage.NewClient,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "PerconaServerMySQLBackup")
		os.Exit(1)
	}
	if err = (&psrestore.PerconaServerMySQLRestoreReconciler{
		Client:           nsClient,
		Scheme:           mgr.GetScheme(),
		ServerVersion:    serverVersion,
		ClientCmd:        cliCmd,
		NewStorageClient: storage.NewClient,
		APIReader:        mgr.GetAPIReader(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "PerconaServerMySQLRestore")
		os.Exit(1)
	}

	if err = (&psclusterset.PerconaServerMySQLClusterSetReconciler{
		Client:    nsClient,
		Scheme:    mgr.GetScheme(),
		ClientCmd: cliCmd,
		Recorder:  mgr.GetEventRecorder("psclusterset-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "PerconaServerMySQLClusterSet")
		os.Exit(1)
	}
	//+kubebuilder:scaffold:builder

	if err := setupFieldIndexers(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to setup field indexers")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info(
		"starting manager",
		"GitCommit", GitCommit,
		"BuildTime", BuildTime,
		"Platform", serverVersion.String(),
		"Version", serverVersion.Info,
	)
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func cleanupLeaderElectionLease(ctx context.Context, cl client.Client, options ctrl.Options) error {
	if options.LeaderElection {
		return nil
	}
	lease := &coordv1.Lease{
		Name:      options.LeaderElectionID,
		Namespace: options.LeaderElectionNamespace,
	}
	if err := cl.Delete(ctx, lease); err != nil {
		return client.IgnoreNotFound(err)
	}
	setupLog.Info("deleted leader election Lease", "lease", client.ObjectKeyFromObject(lease))
	return nil
}

func getLogEncoder(log logr.Logger) zapcore.Encoder {
	consoleEnc := zapcore.NewConsoleEncoder(uzap.NewDevelopmentEncoderConfig())

	s, found := os.LookupEnv("LOG_STRUCTURED")
	if !found {
		return consoleEnc
	}

	useJson, err := strconv.ParseBool(s)
	if err != nil {
		log.Info("Can't parse LOG_STRUCTURED env var, using console logger", "envVar", s)
		return consoleEnc
	}
	if !useJson {
		return consoleEnc
	}

	return zapcore.NewJSONEncoder(uzap.NewProductionEncoderConfig())
}

func getLogLevel(log logr.Logger) zapcore.LevelEnabler {
	l, found := os.LookupEnv("LOG_LEVEL")
	if !found {
		return zapcore.InfoLevel
	}

	switch strings.ToUpper(l) {
	case "VERBOSE", "DEBUG":
		return zapcore.DebugLevel
	case "INFO":
		return zapcore.InfoLevel
	case "ERROR":
		return zapcore.ErrorLevel
	default:
		log.Info("Unsupported log level, using INFO", "level", l)
		return zapcore.InfoLevel
	}
}

func setupFieldIndexers(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(
		ctx,
		&eventsv1.Event{},
		"regarding.name",
		func(rawObj client.Object) []string {
			event := rawObj.(*eventsv1.Event)
			return []string{event.Regarding.Name}
		},
	); err != nil {
		return errors.Wrap(err, "unable to index field 'regarding.name'")
	}
	if err := mgr.GetFieldIndexer().IndexField(
		ctx,
		&eventsv1.Event{},
		"regarding.namespace",
		func(rawObj client.Object) []string {
			event := rawObj.(*eventsv1.Event)
			return []string{event.Regarding.Namespace}
		},
	); err != nil {
		return errors.Wrap(err, "unable to index field 'regarding.namespace'")
	}
	if err := mgr.GetFieldIndexer().IndexField(
		ctx,
		&apiv1.PerconaServerMySQLBackup{},
		"spec.clusterName",
		func(rawObj client.Object) []string {
			backup := rawObj.(*apiv1.PerconaServerMySQLBackup)
			return []string{backup.Spec.ClusterName}
		},
	); err != nil {
		return errors.Wrap(err, "unable to index field 'spec.clusterName'")
	}
	return nil
}
