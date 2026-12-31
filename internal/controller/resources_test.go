package controller

import (
	"bytes"
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var branchResources = []string{"networkpolicy", "server", "claim", "service", "pod", "client"}

func TestProvisionRetriesEveryCreateAfterLostResponse(t *testing.T) {
	for _, kind := range branchResources {
		t.Run(kind, func(t *testing.T) {
			b := desiredBranch()
			template, snap := approvedSource()
			base := branchClient(t, b, template, snap)
			var interrupted bool
			c := interceptor.NewClient(base, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, options ...client.CreateOption) error {
					if err := c.Create(ctx, obj, options...); err != nil {
						return err
					}
					if !interrupted && resourceKind(obj) == kind {
						interrupted = true
						return errors.New("lost response")
					}
					return nil
				},
			})
			now := b.CreationTimestamp.Time
			key := client.ObjectKey{Name: resourceName(b), Namespace: "runtime"}
			clientKey := client.ObjectKey{Name: key.Name, Namespace: b.Namespace}
			for range 4 {
				step(t, c, b, now)
			}
			if phase := currentBranch(t, c, b).Status.Phase; phase != "Provisioning" {
				t.Fatalf("before readiness: %s", phase)
			}
			if err := c.Get(t.Context(), clientKey, &corev1.Secret{}); !apierrors.IsNotFound(err) {
				t.Fatalf("premature client access: %v", err)
			}
			var server corev1.Secret
			if err := c.Get(t.Context(), key, &server); err != nil {
				t.Fatal(err)
			}
			markReady(t, c, key)
			for range 2 {
				step(t, c, b, now)
			}
			ready := currentBranch(t, c, b)
			if !interrupted || ready.Status.Phase != "Ready" || ready.Status.SecretName != key.Name || ready.Status.Endpoint != endpoint(key.Name, key.Namespace) {
				t.Fatalf("retry did not converge: interrupted=%t status=%+v", interrupted, ready.Status)
			}
			var published corev1.Secret
			if err := c.Get(t.Context(), clientKey, &published); err != nil {
				t.Fatal(err)
			}
			if len(published.Data) != 6 || !metav1.IsControlledBy(&published, b) {
				t.Fatal("unexpected client Secret")
			}
			for _, field := range []string{"host", "port", "username", "password", "database", "ca.crt"} {
				if len(published.Data[field]) == 0 || !bytes.Equal(published.Data[field], server.Data[field]) {
					t.Fatalf("missing or changed %s", field)
				}
			}
			step(t, c, b, now)
			if ready.ResourceVersion != currentBranch(t, c, b).ResourceVersion {
				t.Fatal("rewrote stable Ready branch")
			}
		})
	}
}

func resourceKind(obj client.Object) string {
	switch obj.(type) {
	case *corev1.PersistentVolumeClaim:
		return "claim"
	case *corev1.Secret:
		if obj.GetNamespace() == "preview" {
			return "client"
		}
		return "server"
	case *corev1.Service:
		return "service"
	case *corev1.Pod:
		return "pod"
	case *networking.NetworkPolicy:
		return "networkpolicy"
	}
	return ""
}

func markReady(t testing.TB, c client.Client, key client.ObjectKey) {
	t.Helper()
	var pod corev1.Pod
	if err := c.Get(t.Context(), key, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(t.Context(), &pod); err != nil {
		t.Fatal(err)
	}
}

func TestLiveBranchNeverReplacesLostDataOrIdentity(t *testing.T) {
	for _, lost := range []client.Object{&corev1.Secret{}, &corev1.PersistentVolumeClaim{}} {
		t.Run(resourceKind(lost), func(t *testing.T) {
			b := desiredBranch()
			template, snap := approvedSource()
			c := branchClient(t, b, template, snap)
			now := b.CreationTimestamp.Time
			key := client.ObjectKey{Name: resourceName(b), Namespace: "runtime"}
			for range 3 {
				step(t, c, b, now)
			}
			markReady(t, c, key)
			step(t, c, b, now)
			if err := c.Get(t.Context(), key, lost); err != nil {
				t.Fatal(err)
			}
			if err := c.Delete(t.Context(), lost); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				step(t, c, b, now)
			}
			if phase := currentBranch(t, c, b).Status.Phase; phase != "Failed" {
				t.Fatalf("unexpected phase %s", phase)
			}
			if err := c.Get(t.Context(), key, lost); !apierrors.IsNotFound(err) {
				t.Fatalf("lost resource was replaced: %v", err)
			}
		})
	}
}

func TestUnexpectedNetworkAccessBlocksProvisioning(t *testing.T) {
	b := desiredBranch()
	template, snap := approvedSource()
	policy := networkPolicy(b, "runtime")
	peer := policy.Spec.Ingress[0].From[0]
	if peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != b.Namespace || peer.PodSelector.MatchLabels[clientLabel] != string(b.UID) {
		t.Fatal("expected a single peer matching both preview namespace and client UID")
	}
	policy.Spec.Ingress[0].From = nil
	c := branchClient(t, b, template, snap, policy)
	for range 3 {
		step(t, c, b, b.CreationTimestamp.Time)
	}
	if status := currentBranch(t, c, b).Status; status.Phase != "Failed" {
		t.Fatalf("accepted open ingress: %+v", status)
	}
	key := client.ObjectKeyFromObject(policy)
	if err := c.Get(t.Context(), key, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected writer: %v", err)
	}
}

func TestFinalizerResumesAfterEachLostDeleteResponse(t *testing.T) {
	b := desiredBranch()
	template, snap := approvedSource()
	base := branchClient(t, b, template, snap)
	now := b.CreationTimestamp.Time
	for range 3 {
		step(t, base, b, now)
	}
	markReady(t, base, client.ObjectKey{Name: resourceName(b), Namespace: "runtime"})
	step(t, base, b, now)
	if err := base.Delete(t.Context(), currentBranch(t, base, b)); err != nil {
		t.Fatal(err)
	}

	lost := errors.New("lost delete response")
	deleted := map[string]bool{}
	unreliable := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := c.Delete(ctx, obj, opts...); err != nil {
				return err
			}
			kind := resourceKind(obj)
			if deleted[kind] {
				t.Fatalf("recreated %s during deletion", kind)
			}
			deleted[kind] = true
			return lost
		},
	})
	for pass := range 2 {
		r := Reconciler{Client: unreliable, RuntimeNamespace: "runtime"}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)})
		if !errors.Is(err, lost) {
			t.Fatalf("expected interruption, got %v after deleting %v", err, deleted)
		}
		if pass == 0 {
			assertAccessRemoved(t, base, b)
			if deleted["claim"] || deleted["server"] {
				t.Fatal("released storage or identity without confirming writer termination")
			}
		}
		if currentBranch(t, base, b).Status.Phase != "Deleting" {
			t.Fatal("released finalizer during interrupted cleanup")
		}
	}
	for _, kind := range branchResources {
		if !deleted[kind] {
			t.Errorf("%s was not removed", kind)
		}
	}
	step(t, base, b, now)
	if err := base.Get(t.Context(), client.ObjectKeyFromObject(b), b); !apierrors.IsNotFound(err) {
		t.Fatalf("branch not finalized: %v", err)
	}
}

func TestWriterRejectsUnexpectedConfiguration(t *testing.T) {
	pod := databasePod(desiredBranch(), "runtime")
	scheduled := pod.DeepCopy()
	scheduled.Spec.NodeName = "node-1"
	scheduled.Spec.DNSPolicy = corev1.DNSClusterFirst
	scheduled.Spec.RestartPolicy = corev1.RestartPolicyAlways
	scheduled.Spec.Containers[0].TerminationMessagePath = "/dev/termination-log"
	if !matches(pod, scheduled) {
		t.Fatal("rejected scheduled writer")
	}
	for name, mutate := range map[string]func(*corev1.PodSpec){
		"host":     func(p *corev1.PodSpec) { p.HostNetwork = true },
		"token":    func(p *corev1.PodSpec) { p.AutomountServiceAccountToken = new(true) },
		"init":     func(p *corev1.PodSpec) { p.InitContainers = []corev1.Container{{Name: "unexpected"}} },
		"sidecar":  func(p *corev1.PodSpec) { p.Containers = append(p.Containers, corev1.Container{Name: "sidecar"}) },
		"argument": func(p *corev1.PodSpec) { p.Containers[0].Args = []string{"unexpected"} },
		"environment": func(p *corev1.PodSpec) {
			p.Containers[0].Env = append(p.Containers[0].Env, corev1.EnvVar{Name: "OTHER"})
		},
		"privilege":   func(p *corev1.PodSpec) { p.Containers[0].SecurityContext.Privileged = new(true) },
		"data":        func(p *corev1.PodSpec) { p.Volumes[0].PersistentVolumeClaim.ClaimName = "other" },
		"credentials": func(p *corev1.PodSpec) { p.Volumes[1].Secret.SecretName = "other" },
		"probe":       func(p *corev1.PodSpec) { p.Containers[0].ReadinessProbe.Exec.Command = []string{"true"} },
	} {
		t.Run(name, func(t *testing.T) {
			changed := scheduled.DeepCopy()
			mutate(&changed.Spec)
			if matches(pod, changed) {
				t.Fatal("accepted writer drift")
			}
		})
	}
}
