// Command scale races unprivileged branch requests in the disposable K3s lab.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	requests  = 100
	capacity  = 10
	namespace = "graft-preview"
)

func main() {
	host, err := os.Hostname()
	if err != nil || !strings.HasPrefix(host, "lima-graft-m0-") || os.Getenv("KUBECONFIG") != "/etc/rancher/k3s/k3s.yaml" {
		log.Fatal("requires disposable Graft guest")
	}
	config, err := ctrl.GetConfig()
	if err != nil {
		log.Fatal(err)
	}
	config.Impersonate.UserName = "system:serviceaccount:" + namespace + ":graft-requester"
	config.QPS, config.Burst = requests, requests
	scheme := runtime.NewScheme()
	if err := graft.AddToScheme(scheme); err != nil {
		log.Fatal(err)
	}
	c, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := race(ctx, c); err != nil {
		log.Fatal(err)
	}
}

func race(ctx context.Context, c client.Client) error {
	start := make(chan struct{})
	results := make(chan error, requests)
	for i := range requests {
		go func() {
			branch := &graft.DatabaseBranch{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("load-%02d", i), Namespace: namespace},
				Spec:       graft.DatabaseBranchSpec{TemplateRef: "main-pg", TTL: metav1.Duration{Duration: 10 * time.Minute}},
			}
			<-start
			results <- c.Create(ctx, branch)
		}()
	}
	submitted := time.Now().UnixMilli()
	close(start)
	admitted := 0
	var unexpected error
	for range requests {
		err := <-results
		switch {
		case err == nil:
			admitted++
		case apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota: branch-limit"):
		default:
			unexpected = err
		}
	}
	if unexpected != nil {
		return fmt.Errorf("unexpected admission result: %w", unexpected)
	}
	fmt.Printf("%d requests, %d admitted, %d rejected by quota\n", requests, admitted, requests-admitted)
	if admitted != capacity {
		return fmt.Errorf("expected %d admissions", capacity)
	}
	fmt.Printf("{\"submitted_ms\":%d}\n", submitted)
	return nil
}
