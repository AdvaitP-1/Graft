package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"time"

	"github.com/AdvaitP-1/Graft/internal/postgres"
)

// Exercise the same boot and authenticated readiness path as a real branch.
// The restored check volume and in-memory identity are discarded together.
func probe(ctx context.Context) error {
	if err := prepareProbe(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	server := exec.CommandContext(ctx, "/bin/sh", "-ec", postgres.StartScript)
	if err := server.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- server.Wait() }()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			<-done
			return ctx.Err()
		case <-done:
			return errors.New("branch bootstrap stopped before readiness")
		case <-tick.C:
			if exec.CommandContext(ctx, "/bin/sh", "-ec", postgres.ReadinessScript).Run() != nil {
				continue
			}
			if err := server.Process.Signal(os.Interrupt); err != nil {
				return err
			}
			if err := <-done; err != nil {
				return errors.New("branch did not shut down cleanly")
			}
			return nil
		}
	}
}

func prepareProbe() error {
	data, err := postgres.NewCredentials("probe.graft-db.svc")
	if err != nil {
		return err
	}
	for _, dir := range []string{"/run/graft/work", "/run/graft/credentials"} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
	}
	for key, value := range data {
		if err := os.WriteFile("/run/graft/credentials/"+key, value, 0600); err != nil {
			return err
		}
	}
	return nil
}
