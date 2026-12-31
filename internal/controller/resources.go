package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/postgres"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	ownerLabel  = "graft.dev/branch-uid"
	clientLabel = "graft.dev/client"
	port        = postgres.Port
)

var (
	errConflict         = errors.New("branch resource conflict")
	errWaitingForVolume = errors.New("waiting for claim binding")
)

func resourceName(b *graft.DatabaseBranch) string { return "graft-" + string(b.UID) }
func endpoint(name, namespace string) string      { return name + "." + namespace + ".svc" }

func metadata(b *graft.DatabaseBranch, namespace string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: resourceName(b), Namespace: namespace, Labels: map[string]string{ownerLabel: string(b.UID)}}
}

// Create missing children, but never replace a live volume or adopt a different resource.
func (r *Reconciler) ensure(ctx context.Context, want, current client.Object, required bool) error {
	key := client.ObjectKeyFromObject(want)
	err := r.Get(ctx, key, current)
	if apierrors.IsNotFound(err) {
		if required {
			return fmt.Errorf("%w: missing %T %s", errConflict, want, key)
		}
		return r.Create(ctx, want)
	}
	if err != nil {
		return err
	}
	if current.GetLabels()[ownerLabel] != want.GetLabels()[ownerLabel] || !current.GetDeletionTimestamp().IsZero() || !matches(want, current) {
		return fmt.Errorf("%w: unexpected or terminating %T %s", errConflict, want, key)
	}
	return nil
}

func matches(want, current client.Object) bool {
	switch w := want.(type) {
	case *networking.NetworkPolicy:
		return equality.Semantic.DeepEqual(w.Spec, current.(*networking.NetworkPolicy).Spec)
	case *corev1.PersistentVolumeClaim:
		actual := current.(*corev1.PersistentVolumeClaim).Spec
		return (actual.VolumeMode == nil || *actual.VolumeMode == corev1.PersistentVolumeFilesystem) &&
			equality.Semantic.DeepEqual(w.Spec.AccessModes, actual.AccessModes) &&
			equality.Semantic.DeepEqual(w.Spec.DataSource, actual.DataSource) &&
			equality.Semantic.DeepEqual(w.Spec.StorageClassName, actual.StorageClassName)
	case *corev1.Service:
		actual := current.(*corev1.Service).Spec
		return (actual.Type == "" || actual.Type == corev1.ServiceTypeClusterIP) &&
			len(actual.ExternalIPs) == 0 && !actual.PublishNotReadyAddresses &&
			maps.Equal(w.Spec.Selector, actual.Selector) && len(actual.Ports) == 1 &&
			equality.Semantic.DeepDerivative(w.Spec.Ports, actual.Ports)
	case *corev1.Pod:
		actual := current.(*corev1.Pod).Spec
		return matchesWriter(&w.Spec, &actual)
	default:
		return false
	}
}

func matchesWriter(want, actual *corev1.PodSpec) bool {
	if len(actual.Containers) != 1 || len(actual.InitContainers) != 0 || len(actual.EphemeralContainers) != 0 ||
		actual.HostNetwork || actual.HostPID || actual.HostIPC || len(actual.Volumes) != len(want.Volumes) {
		return false
	}
	w, a := want.Containers[0], actual.Containers[0]
	return len(a.Args) == 0 && len(a.EnvFrom) == 0 &&
		equality.Semantic.DeepEqual(w.Command, a.Command) &&
		equality.Semantic.DeepEqual(w.Env, a.Env) &&
		equality.Semantic.DeepEqual(w.VolumeMounts, a.VolumeMounts) &&
		equality.Semantic.DeepEqual(w.SecurityContext, a.SecurityContext) &&
		equality.Semantic.DeepDerivative(*want, *actual)
}

func (r *Reconciler) provision(ctx context.Context, b *graft.DatabaseBranch, t *graft.DatabaseTemplate, snap *snapshotv1.VolumeSnapshot) (bool, error) {
	ns := r.RuntimeNamespace
	server, err := r.serverSecret(ctx, b)
	if err != nil {
		return false, err
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metadata(b, ns),
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &t.Spec.StorageClassName,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: snap.Status.RestoreSize.DeepCopy(),
			}},
			DataSource: &corev1.TypedLocalObjectReference{
				APIGroup: new("snapshot.storage.k8s.io"), Kind: "VolumeSnapshot", Name: snap.Name,
			},
		},
	}
	var current corev1.PersistentVolumeClaim
	published := b.Status.SecretName != ""
	if err := r.ensure(ctx, claim, &current, published); err != nil {
		return false, err
	}
	if current.Status.Phase == corev1.ClaimLost {
		return false, errConflict
	}
	// Waiting on a WaitForFirstConsumer class would prevent the scheduler from binding it.
	if r.ImmediateStorageClass != "" && t.Spec.StorageClassName == r.ImmediateStorageClass &&
		(current.Status.Phase != corev1.ClaimBound || current.Spec.VolumeName == "") {
		if published {
			return false, errConflict
		}
		return false, errWaitingForVolume
	}
	if err := r.ensure(ctx, networkPolicy(b, ns), &networking.NetworkPolicy{}, false); err != nil {
		return false, err
	}
	svc := &corev1.Service{ObjectMeta: metadata(b, ns), Spec: corev1.ServiceSpec{
		Selector: map[string]string{ownerLabel: string(b.UID)},
		Ports:    []corev1.ServicePort{{Name: "postgres", Port: port, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(port)}},
	}}
	if err := r.ensure(ctx, svc, &corev1.Service{}, false); err != nil {
		return false, err
	}
	var pod corev1.Pod
	if err := r.ensure(ctx, databasePod(b, ns), &pod, false); err != nil {
		return false, err
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return true, r.publish(ctx, b, server)
		}
	}
	return false, nil
}

func (r *Reconciler) serverSecret(ctx context.Context, b *graft.DatabaseBranch) (*corev1.Secret, error) {
	s := &corev1.Secret{}
	key := client.ObjectKey{Name: resourceName(b), Namespace: r.RuntimeNamespace}
	err := r.Get(ctx, key, s)
	if apierrors.IsNotFound(err) {
		if b.Status.SecretName != "" {
			return nil, fmt.Errorf("%w: missing server identity", errConflict)
		}
		s.ObjectMeta = metadata(b, r.RuntimeNamespace)
		s.Immutable = new(true)
		data, err := postgres.NewCredentials(endpoint(key.Name, key.Namespace))
		if err != nil {
			return nil, err
		}
		s.Data = data
		return s, r.Create(ctx, s)
	}
	if err != nil {
		return nil, err
	}
	if s.Labels[ownerLabel] != string(b.UID) || !s.DeletionTimestamp.IsZero() || s.Immutable == nil || !*s.Immutable ||
		string(s.Data["host"]) != endpoint(key.Name, key.Namespace) || string(s.Data["port"]) != strconv.Itoa(port) ||
		string(s.Data["username"]) != postgres.Username || string(s.Data["database"]) != postgres.Database ||
		len(s.Data["password"]) == 0 || len(s.Data["ca.crt"]) == 0 || len(s.Data["tls.crt"]) == 0 || len(s.Data["tls.key"]) == 0 {
		return nil, fmt.Errorf("%w: unexpected server secret", errConflict)
	}
	return s, nil
}

func (r *Reconciler) publish(ctx context.Context, b *graft.DatabaseBranch, server *corev1.Secret) error {
	data := make(map[string][]byte)
	for _, key := range []string{"host", "port", "database", "username", "password", "ca.crt"} {
		if len(server.Data[key]) == 0 {
			return fmt.Errorf("%w: missing credential field %s", errConflict, key)
		}
		data[key] = server.Data[key]
	}

	var s corev1.Secret
	key := client.ObjectKey{Namespace: b.Namespace, Name: resourceName(b)}
	err := r.Get(ctx, key, &s)
	if apierrors.IsNotFound(err) {
		s.ObjectMeta = metadata(b, b.Namespace)
		s.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(b, graft.GroupVersion.WithKind("DatabaseBranch"))}
		err = r.Create(ctx, &s)
	}
	if err != nil {
		return err
	}
	if s.UID == "" || s.ResourceVersion == "" || !metav1.IsControlledBy(&s, b) ||
		s.Labels[ownerLabel] != string(b.UID) || !s.DeletionTimestamp.IsZero() {
		return fmt.Errorf("%w: unexpected client secret", errConflict)
	}
	if s.Immutable != nil || len(s.Data) != 0 {
		if s.Immutable == nil || !*s.Immutable || !maps.EqualFunc(s.Data, data, bytes.Equal) {
			return fmt.Errorf("%w: unexpected client credentials", errConflict)
		}
		return nil
	}

	// Create only an empty Secret. Publish by UID and resource version so a delayed
	// write cannot copy credentials into a recreated namespace or replacement Secret.
	source, _, _, err := r.resolveSource(ctx, b)
	if err != nil {
		return err
	}
	if source == nil {
		return fmt.Errorf("%w: source changed before credential publication", errConflict)
	}
	var current graft.DatabaseBranch
	if err := r.Get(ctx, client.ObjectKeyFromObject(b), &current); err != nil {
		return err
	}
	if current.UID != b.UID || !current.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(&current, branchFinalizer) {
		return fmt.Errorf("%w: branch changed before credential publication", errConflict)
	}
	s.Immutable, s.Data = new(true), data
	return r.Update(ctx, &s)
}

func networkPolicy(b *graft.DatabaseBranch, namespace string) *networking.NetworkPolicy {
	return &networking.NetworkPolicy{ObjectMeta: metadata(b, namespace), Spec: networking.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{ownerLabel: string(b.UID)}},
		PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress, networking.PolicyTypeEgress},
		Ingress: []networking.NetworkPolicyIngressRule{{
			From: []networking.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: b.Namespace}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{clientLabel: string(b.UID)}},
			}},
			Ports: []networking.NetworkPolicyPort{{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromInt32(port))}},
		}},
	}}
}

func databasePod(b *graft.DatabaseBranch, ns string) *corev1.Pod {
	const uid = postgres.UserID
	name := resourceName(b)
	return &corev1.Pod{ObjectMeta: metadata(b, ns), Spec: corev1.PodSpec{
		AutomountServiceAccountToken: new(false),
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot: new(true), RunAsUser: new(uid), RunAsGroup: new(uid), FSGroup: new(uid),
			FSGroupChangePolicy: new(corev1.FSGroupChangeOnRootMismatch),
			SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Containers: []corev1.Container{{
			Name: "postgres", Image: postgres.Image, ImagePullPolicy: corev1.PullIfNotPresent,
			Command: []string{"/bin/sh", "-ec", postgres.StartScript},
			Env:     []corev1.EnvVar{{Name: "PGDATA", Value: postgres.DataDirectory}},
			SecurityContext: &corev1.SecurityContext{
				ReadOnlyRootFilesystem: new(true), AllowPrivilegeEscalation: new(false),
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("1Gi")},
			},
			ReadinessProbe: &corev1.Probe{
				ProbeHandler:  corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"/bin/sh", "-ec", postgres.ReadinessScript}}},
				PeriodSeconds: 2, TimeoutSeconds: 2, SuccessThreshold: 1, FailureThreshold: 2,
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "data", MountPath: postgres.DataMount},
				{Name: "identity", MountPath: "/run/graft/credentials", ReadOnly: true},
				{Name: "work", MountPath: "/run/graft/work"},
			},
		}},
		Volumes: []corev1.Volume{
			{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}}},
			{Name: "identity", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: name, DefaultMode: new(int32(0440))}}},
			{Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
		},
	}}
}
