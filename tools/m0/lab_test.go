package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestParentDeletionWaitsForDriver(t *testing.T) {
	for _, failAt := range []int{0, 1, 2, 3} {
		t.Run(fmt.Sprintf("fail-at-%d", failAt), func(t *testing.T) {
			var steps []string
			failure := errors.New("driver unavailable")
			s := storage{run: func(_ context.Context, args ...string) (string, error) {
				steps = append(steps, strings.Join(args, " "))
				if len(steps) == failAt {
					return "", failure
				}
				return "", nil
			}}
			err := s.retireParent(t.Context(), "graft/pvc-123")
			want := []string{
				"kubectl delete pvc/cold-seed --timeout=60s",
				`kubectl -n openebs wait zfsvolume/pvc-123 --for=jsonpath={.metadata.annotations.openebs\.io/marked-for-deletion}=true --timeout=60s`,
				"kubectl delete volumesnapshot/golden --wait=false",
			}
			if failAt > 0 {
				want = want[:failAt]
				if !errors.Is(err, failure) {
					t.Fatalf("lost failure: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(steps, want) {
				t.Fatalf("got steps %v, want %v", steps, want)
			}
		})
	}
}

func TestReclamationChecksKubernetesAndZFS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const root = "graft\t-\t327680\t98304\n"
		const orphan = "graft/pvc-stale\t-\t12345\t12345\n"
		polls := 0
		guest := lab{disk: storage{pool: "graft", run: func(_ context.Context, args ...string) (string, error) {
			switch args[0] {
			case "kubectl":
				polls++
				if polls == 1 {
					return "zfsvolume/pvc-stale\n", nil
				}
				return "", nil
			case "zfs":
				if polls == 2 {
					return root + orphan, nil
				}
				return root, nil
			default:
				t.Fatalf("unexpected command %v", args)
				return "", nil
			}
		}}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := guest.waitReclaimed(ctx); err != nil {
			t.Fatal(err)
		}
		if polls != 3 {
			t.Fatalf("got %d polls, expected both inventories to empty on poll 3", polls)
		}
	})
}

func TestReclamationDeadlineNamesLeakedResources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		guest := lab{disk: storage{pool: "graft", run: func(_ context.Context, args ...string) (string, error) {
			if args[0] == "kubectl" {
				return "volumesnapshotcontent/golden\n", nil
			}
			return "graft\t-\t123\t12\ngraft/pvc-test\t-\t55\t55\n", nil
		}}}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		err := guest.waitReclaimed(ctx)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "golden") || !strings.Contains(err.Error(), "graft/pvc-test") {
			t.Fatalf("missing leak details: %v", err)
		}
	})
}

func TestNamespaceOwnership(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fail    string
		cleanup bool
	}{
		{"existing namespace", "create namespace", false},
		{"error after creation", "create secret", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			// Fail before the first workload. No command can reach the user's cluster.
			kubectl := `#!/bin/sh
set -eu
[ "$1" = --namespace ] && [ "$2" = graft-m0 ] || exit 80
shift 2
echo "$1 $2" >> "$TRACE"
if [ "$1 $2" = "$FAIL" ]; then echo "injected failure" >&2; exit 1; fi
`
			if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(kubectl), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			t.Setenv("FAIL", tc.fail)
			trace := filepath.Join(bin, "trace")
			t.Setenv("TRACE", trace)
			disk := storage{pool: "graft", run: func(_ context.Context, args ...string) (string, error) {
				if args[0] == "zfs" {
					return "graft\t-\t0\t0\n", nil
				}
				return "", nil
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := (lab{disk: disk}).benchmark(ctx, &report{})
			if err == nil || !strings.Contains(err.Error(), "injected failure") {
				t.Fatalf("wanted original command failure, got %v", err)
			}
			calls, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(calls), "delete namespace") != tc.cleanup {
				t.Fatalf("wrong cleanup decision, commands:\n%s", calls)
			}
		})
	}
}

func TestCloneUsesExistingFixture(t *testing.T) {
	for _, marker := range []string{"t", "f"} {
		t.Run(marker, func(t *testing.T) {
			checks := 0
			guest := lab{db: postgres{
				input: func(context.Context, string, ...string) (string, error) {
					t.Fatal("seeding a clone masks missing data")
					return "", nil
				},
				run: func(_ context.Context, args ...string) (string, error) {
					checks++
					if args[2] != "clone" || !strings.Contains(args[len(args)-1], "FROM preferences") {
						t.Fatalf("expected a marker query on the clone, got %v", args)
					}
					return marker, nil
				},
			}}
			err := guest.populate(t.Context(), "clone", source{base: "graft/cold-seed"})
			if checks != 1 || (err == nil) != (marker == "t") {
				t.Fatalf("marker %q, checks = %d, err = %v", marker, checks, err)
			}
		})
	}
}
