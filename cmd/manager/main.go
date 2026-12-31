package main

import (
	"errors"
	"flag"
	"os"

	"github.com/AdvaitP-1/Graft/internal/controller"
	"github.com/AdvaitP-1/Graft/internal/scheme"
	coordination "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func main() {
	preview := flag.String("preview-namespace", "graft-preview", "Namespace of branch requests and client credentials")
	runtime := flag.String("runtime-namespace", "graft-db", "Operator-managed namespace of snapshots and databases")
	election := flag.String("leader-election-namespace", "graft-system", "Dedicated namespace for this installation's manager lease")
	immediateClass := flag.String("immediate-storage-class", "", "StorageClass known to bind before a consumer Pod exists")
	flag.Parse()
	ctrl.SetLogger(zap.New())
	if err := run(*preview, *runtime, *election, *immediateClass); err != nil {
		ctrl.Log.Error(err, "Manager stopped")
		os.Exit(1)
	}
}

func validateNamespaces(preview, runtime, election string) error {
	for _, name := range []string{preview, runtime, election} {
		if len(validation.IsDNS1123Label(name)) != 0 {
			return errors.New("namespace names must be valid DNS labels")
		}
	}
	if preview == runtime || preview == election || runtime == election {
		return errors.New("preview, runtime and leader election namespaces must be distinct")
	}
	return nil
}

func run(preview, runtime, election, immediateClass string) error {
	if immediateClass != "" && len(validation.IsDNS1123Subdomain(immediateClass)) != 0 {
		return errors.New("immediate storage class must be a valid DNS subdomain")
	}
	if err := validateNamespaces(preview, runtime, election); err != nil {
		return err
	}
	opts, err := managerOptions(preview, runtime, election)
	if err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, opts)
	if err != nil {
		return err
	}
	// Use informers for scheduling only. Recheck approval and ownership against the API server.
	direct, err := client.New(cfg, client.Options{Scheme: opts.Scheme, Mapper: mgr.GetRESTMapper()})
	if err != nil {
		return err
	}
	ctx := ctrl.SetupSignalHandler()
	reconciler := &controller.Reconciler{
		Client:                direct,
		RuntimeNamespace:      runtime,
		ImmediateStorageClass: immediateClass,
	}
	if err := reconciler.Setup(ctx, mgr, preview); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("live", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("ready", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

func managerOptions(preview, runtime, election string) (ctrl.Options, error) {
	s, err := scheme.New()
	if err != nil {
		return ctrl.Options{}, err
	}
	if err := coordination.AddToScheme(s); err != nil {
		return ctrl.Options{}, err
	}
	cache, err := controller.WatchOptions(preview, runtime)
	if err != nil {
		return ctrl.Options{}, err
	}
	return ctrl.Options{
		Scheme:                        s,
		Cache:                         cache,
		LeaderElection:                true,
		LeaderElectionID:              "graft-manager",
		LeaderElectionNamespace:       election,
		LeaderElectionReleaseOnCancel: true,
		HealthProbeBindAddress:        ":8081",
		Metrics:                       server.Options{BindAddress: "127.0.0.1:8080"},
	}, nil
}
