package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	collection = "/apis/graft.dev/v1alpha1/namespaces/preview/databasebranches"
	path       = collection + "/pr-412"
	canary     = "sensitive-value-must-not-appear"
)

func readyBranch() *graft.DatabaseBranch {
	return &graft.DatabaseBranch{
		TypeMeta: metav1.TypeMeta{Kind: "DatabaseBranch", APIVersion: "graft.dev/v1alpha1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "pr-412", Namespace: "preview", UID: "first", ResourceVersion: "17", Generation: 1,
			Annotations: map[string]string{requestKey: "repo:412", "other": canary},
		},
		Spec: graft.DatabaseBranchSpec{TemplateRef: "main-pg", TTL: metav1.Duration{Duration: 2 * time.Hour}},
		Status: graft.DatabaseBranchStatus{
			Phase: "Ready", ObservedGeneration: 1, SecretName: "graft-first", Endpoint: "graft-first.db.svc",
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 1, Message: canary}},
		},
	}
}

func serve(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	file := filepath.Join(t.TempDir(), "config")
	body := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: %s
    insecure-skip-tls-verify: true
users:
- name: requester
  user:
    token: %s
contexts:
- name: lab
  context:
    cluster: test
    user: requester
    namespace: wrong
current-context: missing
`, server.URL, canary)
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func invoke(t *testing.T, ctx context.Context, config, command string, want int) string {
	t.Helper()
	args := append(strings.Fields(command), "--context", "lab", "--kubeconfig", config, "--namespace", "preview")
	var stdout, stderr bytes.Buffer
	exit := run(ctx, args, &stdout, &stderr)
	if strings.Contains(stdout.String()+stderr.String(), canary) {
		t.Fatal("unexpected disclosure in output")
	}
	if exit != want || (exit == 0) != (stderr.Len() == 0) || (exit != 0 && stdout.Len() != 0) {
		t.Fatalf("%s: exit %d, want %d, stdout %q stderr %q", command, exit, want, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func reply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(body)
}

func reject(w http.ResponseWriter, code int, reason metav1.StatusReason) {
	reply(w, code, metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure, Code: int32(code), Message: canary, Reason: reason,
	})
}

func TestCreateAndReplayAtQuota(t *testing.T) {
	var calls atomic.Int32
	cfg := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			if r.Method != "GET" || r.URL.Path != path {
				t.Error("expected initial lookup by name")
			}
			reject(w, 404, metav1.StatusReasonNotFound)
		case 2:
			if r.Method != "POST" || r.URL.Path != collection {
				t.Error("expected namespaced create")
			}
			var b graft.DatabaseBranch
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				t.Error(err)
			}
			if b.Kind != "DatabaseBranch" || b.APIVersion != "graft.dev/v1alpha1" || b.Namespace != "preview" ||
				b.Name != "pr-412" || b.Spec != readyBranch().Spec || b.Annotations[requestKey] != "repo:412" {
				t.Error("incorrect create body")
			}
			b.UID = "first"
			reply(w, 201, b)
		default:
			if r.Method != "GET" || r.URL.Path != path {
				t.Error("replay attempted a write")
			}
			reply(w, 200, readyBranch())
		}
	})
	cmd := "create pr-412 --template main-pg --request-id repo:412 --output json"
	if out := invoke(t, t.Context(), cfg, cmd, 0); !strings.Contains(out, `"phase":"Pending"`) {
		t.Fatal(out)
	}
	out := invoke(t, t.Context(), cfg, cmd+" --ttl 120m", 0)
	if !strings.Contains(out, `"uid":"first"`) {
		t.Fatal(out)
	}
	for _, args := range []string{
		"--template main-pg",
		"--template main-pg --request-id other",
		"--template other --request-id repo:412",
		"--template main-pg --request-id repo:412 --ttl 3h",
	} {
		invoke(t, t.Context(), cfg, "create pr-412 "+args, 4)
	}
}

func TestConcurrentCreate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		reason metav1.StatusReason
		exists bool
		want   int
	}{
		{"already exists", 409, metav1.StatusReasonAlreadyExists, true, 0},
		{"last slot taken by same request", 403, metav1.StatusReasonForbidden, true, 0},
		{"denied by quota", 403, metav1.StatusReasonForbidden, false, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			cfg := serve(t, func(w http.ResponseWriter, r *http.Request) {
				switch calls.Add(1) {
				case 1:
					reject(w, 404, metav1.StatusReasonNotFound)
				case 2:
					reject(w, tc.code, tc.reason)
				default:
					if tc.exists {
						reply(w, 200, readyBranch())
					} else {
						reject(w, 404, metav1.StatusReasonNotFound)
					}
				}
			})
			invoke(t, t.Context(), cfg, "create pr-412 --template main-pg --request-id repo:412", tc.want)
			if calls.Load() != 3 {
				t.Fatal("expected one follow-up read")
			}
		})
	}
}

func TestDeleteUsesPreconditions(t *testing.T) {
	var deletes atomic.Int32
	cfg := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Error("unexpected resource")
		}
		switch r.Method {
		case "GET":
			reply(w, 200, readyBranch())
		case "DELETE":
			var opts metav1.DeleteOptions
			if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
				t.Error(err)
			}
			p := opts.Preconditions
			if p == nil || p.UID == nil || *p.UID != "first" || p.ResourceVersion == nil || *p.ResourceVersion != "17" {
				t.Error("missing or incorrect delete preconditions")
			}
			if deletes.Add(1) == 1 {
				reject(w, 409, metav1.StatusReasonConflict)
				return
			}
			reply(w, 200, readyBranch())
		default:
			t.Error("unexpected verb")
		}
	})
	invoke(t, t.Context(), cfg, "delete pr-412 --uid stale", 4)
	invoke(t, t.Context(), cfg, "delete pr-412 --uid first --request-id wrong", 4)
	if deletes.Load() != 0 {
		t.Fatal("sent a stale deletion")
	}
	invoke(t, t.Context(), cfg, "delete pr-412 --uid first", 4)
	out := invoke(t, t.Context(), cfg, "delete pr-412 --uid first --request-id repo:412 --output json", 0)
	if !strings.Contains(out, `"phase":"Deleting"`) || deletes.Load() != 2 {
		t.Fatal(out)
	}
}

func TestOutputContract(t *testing.T) {
	cfg := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+canary {
			t.Error("expected authenticated GET")
		}
		switch r.URL.Path {
		case collection:
			reply(w, 200, graft.DatabaseBranchList{
				TypeMeta: metav1.TypeMeta{Kind: "DatabaseBranchList", APIVersion: "graft.dev/v1alpha1"},
				Items:    []graft.DatabaseBranch{*readyBranch()},
			})
		case path:
			reply(w, 200, readyBranch())
		default:
			t.Error("read outside branch namespace")
		}
	})
	const want = `{"namespace":"preview","name":"pr-412","uid":"first","requestId":"repo:412","template":"main-pg","ttl":"2h0m0s","phase":"Ready","secretName":"graft-first","endpoint":"graft-first.db.svc","expiresAt":null}`
	for _, command := range []string{"wait pr-412 --uid first", "status pr-412 --request-id repo:412", "list"} {
		expected := want
		if command == "list" {
			expected = "[" + want + "]"
		}
		if got := invoke(t, t.Context(), cfg, command+" --output json", 0); got != expected+"\n" {
			t.Fatal(got)
		}
	}
	if out := invoke(t, t.Context(), cfg, "status pr-412", 0); !strings.Contains(out, "graft-first.db.svc") {
		t.Fatal(out)
	}
}

func TestWaitPinsIdentity(t *testing.T) {
	var calls atomic.Int32
	cfg := serve(t, func(w http.ResponseWriter, r *http.Request) {
		b := readyBranch()
		if calls.Add(1) == 1 {
			b.Status.Conditions[0].ObservedGeneration = 0
		} else {
			b.UID = "replacement"
		}
		reply(w, 200, b)
	})
	invoke(t, t.Context(), cfg, "wait pr-412 --timeout 5s", 4)
	if calls.Load() != 2 {
		t.Fatal("wait did not pin the first observed UID")
	}
}

func TestWaitStops(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"plain", nil},
		{"with cause", errors.New(canary)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			cfg := serve(t, func(w http.ResponseWriter, r *http.Request) {
				cancel(tc.cause)
				<-r.Context().Done()
			})
			invoke(t, ctx, cfg, "wait pr-412", 130)
		})
	}
}

func TestWaitTimeout(t *testing.T) {
	stale := serve(t, func(w http.ResponseWriter, r *http.Request) {
		b := readyBranch()
		b.Status.ObservedGeneration = 0
		reply(w, 200, b)
	})
	invoke(t, t.Context(), stale, "wait pr-412 --timeout 50ms", 6)
}

func TestTransportFailure(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	for _, tc := range []struct {
		ctx  context.Context
		want int
	}{
		{t.Context(), 1},
		{canceled, 130},
		{expired, 6},
	} {
		if got, _ := failure(tc.ctx, io.ErrUnexpectedEOF); got != tc.want {
			t.Errorf("context error %v: exit %d, want %d", tc.ctx.Err(), got, tc.want)
		}
	}
}

func TestMissingAndDenied(t *testing.T) {
	missing := serve(t, func(w http.ResponseWriter, r *http.Request) {
		reject(w, 404, metav1.StatusReasonNotFound)
	})
	invoke(t, t.Context(), missing, "status pr-412", 3)
	out := invoke(t, t.Context(), missing, "delete pr-412 --uid old --output json", 0)
	if !strings.Contains(out, `"phase":"Deleted"`) {
		t.Fatal(out)
	}
	denied := serve(t, func(w http.ResponseWriter, r *http.Request) {
		reject(w, 403, metav1.StatusReasonForbidden)
	})
	invoke(t, t.Context(), denied, "wait pr-412", 5)
}

func TestCreateTTLBounds(t *testing.T) {
	for _, ttl := range []time.Duration{10 * time.Second, 24 * time.Hour} {
		opts, err := parse([]string{"create", "pr-412", "--namespace", "preview", "--template", "main", "--ttl", ttl.String()})
		if err != nil || opts.ttl != ttl {
			t.Errorf("ttl %s parsed as %s: %v", ttl, opts.ttl, err)
		}
	}
}

func TestInvalidArguments(t *testing.T) {
	for _, args := range []string{
		"", "unknown", "list extra --namespace ns", "status pr-412", "wait ../name --namespace ns",
		"delete pr-412 --namespace ns", "delete pr-412 --namespace ns --uid= --request-id repo:412",
		"status pr-412 --namespace ns --request-id=", "list --namespace ns --context=",
		"wait pr-412 --namespace ns --timeout 0s",
		"create pr-412 --namespace ns", "create pr-412 --namespace ns --template main --ttl 9s",
		"create pr-412 --namespace ns --template main --ttl 25h",
		"status pr-412 --namespace ns --request-id !", "list --namespace ns --output yaml",
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), strings.Fields(args), &stdout, &stderr); code != 2 || stdout.Len() != 0 {
			t.Errorf("%q returned %d", args, code)
		}
	}
}

func TestWaitRejectsFailedAndDeletingBranches(t *testing.T) {
	failed := serve(t, func(w http.ResponseWriter, r *http.Request) {
		b := readyBranch()
		b.Status.Phase = "Failed"
		reply(w, 200, b)
	})
	invoke(t, t.Context(), failed, "wait pr-412 --timeout 2s", 1)
	deleting := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("unexpected write during deletion")
		}
		b := readyBranch()
		now := metav1.Now()
		b.DeletionTimestamp = &now
		reply(w, 200, b)
	})
	invoke(t, t.Context(), deleting, "wait pr-412 --timeout 2s", 4)
	invoke(t, t.Context(), deleting, "create pr-412 --template main-pg --request-id repo:412", 4)
	out := invoke(t, t.Context(), deleting, "delete pr-412 --uid first --output json", 0)
	if !strings.Contains(out, `"phase":"Deleting"`) || strings.Contains(out, "graft-first") {
		t.Fatal(out)
	}
}

func TestListEmpty(t *testing.T) {
	cfg := serve(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, graft.DatabaseBranchList{
			TypeMeta: metav1.TypeMeta{Kind: "DatabaseBranchList", APIVersion: "graft.dev/v1alpha1"},
		})
	})
	if out := invoke(t, t.Context(), cfg, "list --output json", 0); out != "[]\n" {
		t.Fatal(out)
	}
}

func TestListFollowsPagesWithoutPublishingPartialResults(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("secondPageFailure=%t", fail), func(t *testing.T) {
			cfg := serve(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != collection || q.Get("limit") == "" || q.Get("limit") == "0" {
					t.Error("expected a bounded namespace list")
				}
				page := graft.DatabaseBranchList{
					TypeMeta: metav1.TypeMeta{Kind: "DatabaseBranchList", APIVersion: "graft.dev/v1alpha1"},
					Items:    []graft.DatabaseBranch{*readyBranch()},
				}
				switch q.Get("continue") {
				case "":
					page.Continue = "next/+"
				case "next/+":
					if fail {
						reject(w, http.StatusForbidden, metav1.StatusReasonForbidden)
						return
					}
					page.Items[0].Name = "pr-413"
					page.Items[0].UID = "second"
				default:
					t.Error("incorrect continuation token")
					reject(w, http.StatusBadRequest, metav1.StatusReasonBadRequest)
					return
				}
				reply(w, http.StatusOK, page)
			})
			if fail {
				if got := invoke(t, t.Context(), cfg, "list --output json", 5); got != "" {
					t.Fatalf("partial output %s", got)
				}
				return
			}
			var rows []result
			got := invoke(t, t.Context(), cfg, "list --output json", 0)
			if err := json.Unmarshal([]byte(got), &rows); err != nil || len(rows) != 2 || rows[0].UID != "first" || rows[1].UID != "second" {
				t.Fatalf("incomplete output %s", got)
			}
		})
	}
}

func TestListRejectsStalledPagination(t *testing.T) {
	var calls atomic.Int32
	cfg := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 2 {
			t.Error("retried a stalled page")
			reject(w, http.StatusBadRequest, metav1.StatusReasonBadRequest)
			return
		}
		reply(w, http.StatusOK, graft.DatabaseBranchList{
			TypeMeta: metav1.TypeMeta{Kind: "DatabaseBranchList", APIVersion: "graft.dev/v1alpha1"},
			ListMeta: metav1.ListMeta{Continue: "same"},
			Items:    []graft.DatabaseBranch{*readyBranch()},
		})
	})
	if got := invoke(t, t.Context(), cfg, "list --output json", 1); got != "" || calls.Load() != 2 {
		t.Fatalf("stalled list produced %q after %d calls", got, calls.Load())
	}
}
