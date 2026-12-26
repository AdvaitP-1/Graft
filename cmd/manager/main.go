package main

import (
	"errors"
	"flag"
	"os"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/controller"
	"github.com/AdvaitP-1/Graft/internal/scheme"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	runtimecontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func main() {
	preview := flag.String("preview-namespace", "graft-preview", "Namespace of branch requests and client credentials")
	runtime := flag.String("runtime-namespace", "graft-db", "Operator-managed namespace of snapshots and databases")
	flag.Parse()
	ctrl.SetLogger(zap.New())
	if err := run(*preview, *runtime); err != nil {
		ctrl.Log.Error(err, "Manager stopped")
		os.Exit(1)
	}
}

func validateNamespaces(preview, runtime string) error {
	if preview == runtime || len(validation.IsDNS1123Label(preview)) != 0 || len(validation.IsDNS1123Label(runtime)) != 0 {
		return errors.New("preview and runtime must be distinct valid namespace names")
	}
	return nil
}

func run(preview, runtime string) error {
	if err := validateNamespaces(preview, runtime); err != nil {
		return err
	}
	s, err := scheme.New()
	if err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 s,
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{preview: {}}, ReaderFailOnMissingInformer: true},
		HealthProbeBindAddress: ":8081",
		Metrics:                server.Options{BindAddress: "127.0.0.1:8080"},
	})
	if err != nil {
		return err
	}
	// Watch branch requests only. Read individual Secrets and child resources directly.
	direct, err := client.New(cfg, client.Options{Scheme: s, Mapper: mgr.GetRESTMapper()})
	if err != nil {
		return err
	}
	reconciler := &controller.Reconciler{Client: direct, RuntimeNamespace: runtime}
	if err := ctrl.NewControllerManagedBy(mgr).For(&graft.DatabaseBranch{}).
		WithOptions(runtimecontroller.Options{MaxConcurrentReconciles: 4}).
		Complete(reconciler); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("live", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("ready", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}
