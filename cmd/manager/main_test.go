package main

import (
	"testing"

	coordination "k8s.io/api/coordination/v1"
)

func TestValidateNamespaces(t *testing.T) {
	if err := validateNamespaces("graft-preview", "graft-db", "graft-system"); err != nil {
		t.Fatal(err)
	}
	for _, ns := range [][3]string{
		{"same", "same", "system"},
		{"preview", "runtime", "preview"},
		{"preview", "runtime", "runtime"},
		{"", "runtime", "system"},
		{"preview", "", "system"},
		{"preview", "runtime", ""},
		{"invalid.name", "runtime", "system"},
		{"preview", "Invalid", "system"},
		{"preview", "runtime", "system-"},
	} {
		if err := validateNamespaces(ns[0], ns[1], ns[2]); err == nil {
			t.Errorf("accepted namespaces %q", ns)
		}
	}
}

func TestManagerOptionsScopeElectionAndCache(t *testing.T) {
	opts, err := managerOptions("requests", "databases", "lease-holder")
	if err != nil {
		t.Fatal(err)
	}
	if !opts.LeaderElection || opts.LeaderElectionNamespace != "lease-holder" || !opts.LeaderElectionReleaseOnCancel {
		t.Fatal("manager must coordinate leadership in the election namespace")
	}
	if !opts.Scheme.Recognizes(coordination.SchemeGroupVersion.WithKind("Lease")) {
		t.Fatal("manager cannot decode the leader election lease")
	}
	if _, ok := opts.Cache.DefaultNamespaces["requests"]; !ok || len(opts.Cache.DefaultNamespaces) != 1 || !opts.Cache.ReaderFailOnMissingInformer {
		t.Fatal("manager must not start unscoped watches")
	}
}
