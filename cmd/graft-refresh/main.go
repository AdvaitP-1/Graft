package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/AdvaitP-1/Graft/internal/refresh"
	"github.com/AdvaitP-1/Graft/internal/scheme"
	"k8s.io/apimachinery/pkg/api/resource"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "graft-refresh:", err)
		os.Exit(1)
	}
}

func validateAction(action, uid string) error {
	switch action {
	case "run", "collect":
		if uid != "" {
			return errors.New("snapshot UID is only valid for revocation")
		}
	case "revoke":
		if uid == "" {
			return errors.New("revocation requires a snapshot UID")
		}
	default:
		return errors.New("unknown action")
	}
	return nil
}

func run(ctx context.Context) error {
	var r refresh.Runner
	action := flag.String("action", "run", "run, collect or revoke")
	uid := flag.String("uid", "", "snapshot UID to revoke")
	size := flag.String("size", "2Gi", "fresh volume capacity")
	flag.StringVar(&r.Template.Namespace, "namespace", "graft-db", "operator-managed namespace")
	flag.StringVar(&r.PreviewNamespace, "preview-namespace", "graft-preview", "namespace of branch requests")
	flag.StringVar(&r.Template.Name, "template", "", "managed template name")
	flag.StringVar(&r.Policy, "policy", "graft-rules", "ConfigMap containing policy.json and schema.sql")
	flag.StringVar(&r.SourceSecret, "source-secret", "graft-source", "Secret containing source.dsn")
	flag.StringVar(&r.Checks, "checks", "", "optional ConfigMap containing a synthetic canary")
	flag.StringVar(&r.SnapshotClass, "snapshot-class", "graft-zfs", "VolumeSnapshotClass name")
	flag.StringVar(&r.ZFSNamespace, "zfs-namespace", "", "wait for OpenEBS ZFS snapshot reclamation in this namespace")
	flag.StringVar(&r.ImportImage, "import-image", "localhost/graft-import:m2", "importer image")
	flag.DurationVar(&r.FreshFor, "fresh-for", 48*time.Hour, "maximum age for new pins")
	flag.Parse()
	if flag.NArg() != 0 || r.Template.Name == "" || r.Template.Namespace == "" || r.PreviewNamespace == "" || r.PreviewNamespace == r.Template.Namespace {
		return errors.New("a template and distinct namespaces are required")
	}
	if err := validateAction(*action, *uid); err != nil {
		return err
	}
	var err error
	r.Size, err = resource.ParseQuantity(*size)
	if err != nil {
		return err
	}
	r.Client, err = newClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	switch *action {
	case "run":
		return r.Run(ctx)
	case "collect":
		return r.Collect(ctx)
	case "revoke":
		return r.Revoke(ctx, *uid)
	default:
		return errors.New("unknown action")
	}
}

func newClient() (client.Client, error) {
	s, err := scheme.New()
	if err != nil {
		return nil, err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: s})
}
