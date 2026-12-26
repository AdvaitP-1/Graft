package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/AdvaitP-1/Graft/internal/grouprestore"
	group "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumegroupsnapshot/v1"
	snap "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	timeout := flag.Duration("timeout", 5*time.Minute, "Deadline for group capture and binding. Read a JSON plan from stdin.")
	flag.Parse()
	if err := run(os.Stdin, *timeout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func readPlan(input io.Reader) (grouprestore.Plan, error) {
	var p grouprestore.Plan
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&p); err != nil {
		return p, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return p, errors.New("expected one JSON plan")
	}
	return p, nil
}

func run(input io.Reader, timeout time.Duration) error {
	if timeout <= 0 {
		return errors.New("expected a positive timeout")
	}
	p, err := readPlan(input)
	if err != nil {
		return err
	}
	s := runtime.NewScheme()
	register := runtime.NewSchemeBuilder(core.AddToScheme, storage.AddToScheme, group.AddToScheme, snap.AddToScheme)
	if err := register.AddToScheme(s); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctrl.SetupSignalHandler(), timeout)
	defer cancel()
	if err := grouprestore.Restore(ctx, c, p); err != nil {
		return err
	}
	fmt.Printf("Group %s/%s restored and verified (%d bound claims)\n", p.Namespace, p.Name, len(p.Volumes))
	return nil
}
