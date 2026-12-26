package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestStorageProvisioning(t *testing.T) {
	create := []string{"kubectl", "create", "-f", "-"}
	bound := []string{"kubectl", "wait", "-f", "-", "--for=jsonpath={.status.phase}=Bound", "--timeout=120s"}
	ready := []string{"kubectl", "wait", "-f", "-", "--for=jsonpath={.status.readyToUse}=true", "--timeout=120s"}
	steps := [][]string{create, bound, create, ready, create, bound}
	var created string
	s := storage{input: func(_ context.Context, manifest string, args ...string) (string, error) {
		if len(steps) == 0 || !slices.Equal(args, steps[0]) {
			t.Fatalf("unexpected command %v, remaining steps %v", args, steps)
		}
		steps = steps[1:]
		if args[1] == "create" {
			created = manifest
		} else if manifest != created {
			t.Fatalf("wait must target the created object: %s", manifest)
		}
		return "", nil
	}}

	if err := s.claim(t.Context(), "source", ""); err != nil {
		t.Fatal(err)
	}
	assertManifest(t, created, `{
		"apiVersion":"v1", "kind":"PersistentVolumeClaim", "metadata":{"name":"source"},
		"spec":{"storageClassName":"graft-zfs", "accessModes":["ReadWriteOnce"],
		        "resources":{"requests":{"storage":"2Gi"}}}
	}`)

	if err := s.snapshot(t.Context(), "golden", "source"); err != nil {
		t.Fatal(err)
	}
	assertManifest(t, created, `{
		"apiVersion":"snapshot.storage.k8s.io/v1", "kind":"VolumeSnapshot", "metadata":{"name":"golden"},
		"spec":{"volumeSnapshotClassName":"graft-zfs", "source":{"persistentVolumeClaimName":"source"}}
	}`)

	if err := s.claim(t.Context(), "branch", "golden"); err != nil {
		t.Fatal(err)
	}
	assertManifest(t, created, `{
		"apiVersion":"v1", "kind":"PersistentVolumeClaim", "metadata":{"name":"branch"},
		"spec":{"storageClassName":"graft-zfs", "accessModes":["ReadWriteOnce"],
		        "resources":{"requests":{"storage":"2Gi"}},
		        "dataSource":{"apiGroup":"snapshot.storage.k8s.io","kind":"VolumeSnapshot","name":"golden"}}
	}`)

	if len(steps) > 0 {
		t.Fatalf("missing commands: %v", steps)
	}
}

func assertManifest(t *testing.T, got, want string) {
	t.Helper()
	var actual, expected map[string]any
	if err := json.Unmarshal([]byte(got), &actual); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("created %s, want %s", got, want)
	}
}

func TestStorageStopsOnProvisioningFailure(t *testing.T) {
	for _, step := range []string{"create", "wait"} {
		t.Run(step, func(t *testing.T) {
			failure := errors.New("CSI unavailable")
			s := storage{input: func(_ context.Context, _ string, args ...string) (string, error) {
				if args[1] == step {
					return "", failure
				}
				if args[1] != "create" {
					t.Fatalf("unexpected command: %v", args)
				}
				return "", nil
			}}
			err := s.claim(t.Context(), "branch", "golden")
			if !errors.Is(err, failure) || !strings.Contains(err.Error(), "PersistentVolumeClaim/branch") {
				t.Fatalf("want failure identifying branch, got %v", err)
			}
		})
	}
}

func TestStorageInventory(t *testing.T) {
	s := storage{pool: "tank", run: func(_ context.Context, args ...string) (string, error) {
		want := []string{"zfs", "list", "-H", "-p", "-r", "-t", "filesystem,volume,snapshot", "-o", "name,origin,used,referenced", "tank"}
		if !slices.Equal(args, want) {
			t.Fatalf("unexpected inventory command: %v", args)
		}
		return "tank\t-\t6442450944\t4096\n" +
			"tank/pvc-a\t-\t1048576\t1048576\n" +
			"tank/pvc-a@initial\t-\t0\t1048576\n" +
			"tank/pvc-b\ttank/pvc-a@initial\t4096\t1048576\n", nil
	}}
	got, err := s.inventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []datasetStat{
		{"tank", "-", 6442450944, 4096},
		{"tank/pvc-a", "-", 1048576, 1048576},
		{"tank/pvc-a@initial", "-", 0, 1048576},
		{"tank/pvc-b", "tank/pvc-a@initial", 4096, 1048576},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestStorageRejectsIncompleteInventory(t *testing.T) {
	for _, out := range []string{
		"",
		"other\t-\t0\t0",
		"tank\t-\t1\t2\ntank/pvc-a\t-\t1",
		"tank\t-\t1KiB\t1",
		"tank\t-\t1\t-1",
		"tank\t-\t1\t18446744073709551616",
	} {
		s := storage{pool: "tank", run: func(context.Context, ...string) (string, error) { return out, nil }}
		if got, err := s.inventory(t.Context()); err == nil || got != nil {
			t.Errorf("accepted invalid ZFS inventory %q: %+v", out, got)
		}
	}
}

func TestStorageResolvesOnlyExistingClaimDatasets(t *testing.T) {
	for _, pv := range []string{"pvc-a", "", "manual", "pvc-missing", "pvc-a@initial", "pvc-a/child"} {
		s := storage{pool: "tank", run: func(_ context.Context, args ...string) (string, error) {
			if args[0] == "kubectl" {
				if !slices.Equal(args[1:], []string{"get", "pvc/source", "-o", "jsonpath={.spec.volumeName}"}) {
					t.Fatalf("unexpected volume lookup: %v", args)
				}
				return pv, nil
			}
			return "tank\t-\t100\t10\ntank/pvc-a\t-\t50\t10\ntank/pvc-a@initial\t-\t0\t10\ntank/pvc-a/child\t-\t40\t40", nil
		}}
		got, err := s.dataset(t.Context(), "source")
		if pv == "pvc-a" {
			if got != (datasetStat{Name: "tank/pvc-a", Origin: "-", Used: 50, Referenced: 10}) || err != nil {
				t.Fatalf("resolve dataset: got %+v, %v", got, err)
			}
		} else if got != (datasetStat{}) || err == nil {
			t.Errorf("resolved invalid PV %q as %+v", pv, got)
		}
	}
}

func TestStoragePropagatesLookupFailures(t *testing.T) {
	for _, failingTool := range []string{"kubectl", "zfs"} {
		s := storage{pool: "tank", run: func(_ context.Context, args ...string) (string, error) {
			if args[0] == failingTool {
				return "", context.DeadlineExceeded
			}
			return "pvc-a", nil
		}}
		got, err := s.dataset(t.Context(), "source")
		if got != (datasetStat{}) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("lost %s deadline: got %+v, %v", failingTool, got, err)
		}
	}
}

func TestVerifyCloneRequiresDirectOrigin(t *testing.T) {
	const base = "tank/pvc-a"
	clone := datasetStat{Name: "tank/pvc-b", Origin: base + "@initial", Referenced: 100}
	if err := verifyClone(base, clone); err != nil {
		t.Fatal(err)
	}
	if err := verifyClone(base, datasetStat{Name: base, Origin: base + "@initial", Referenced: 100}); err == nil {
		t.Error("accepted the source as its own clone")
	}
	for _, origin := range []string{"-", "", base, base + "@", base + "-copy@initial", base + "/child@initial", base + "@a@b"} {
		clone.Origin = origin
		if err := verifyClone(base, clone); err == nil {
			t.Errorf("accepted unrelated or malformed origin %q", origin)
		}
	}
}

func TestVerifyCloneRequiresNinetyPercentSharedBeforeBoot(t *testing.T) {
	for _, tc := range []struct {
		name             string
		used, referenced uint64
		valid            bool
	}{
		{"zero-referenced", 0, 0, false},
		{"no-private-bytes", 0, 100, true},
		{"exactly-ten-percent", 10, 100, true},
		{"just-below-threshold", 10, 101, true},
		{"just-above-threshold", 10, 99, false},
		{"fully-materialized", 100, 100, false},
		{"reserved-space", 110, 100, false},
		{"large-clone", math.MaxUint64 / 10, math.MaxUint64, true},
		{"multiplication-overflow", math.MaxUint64/10 + 1, math.MaxUint64, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clone := datasetStat{
				Name: "tank/pvc-b", Origin: "tank/pvc-a@initial",
				Used: tc.used, Referenced: tc.referenced,
			}
			err := verifyClone("tank/pvc-a", clone)
			if (err == nil) != tc.valid {
				t.Errorf("used %d, referenced %d: want valid=%t, got %v", tc.used, tc.referenced, tc.valid, err)
			}
		})
	}
}
