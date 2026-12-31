package controller

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"strconv"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/postgres"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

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
		!validServerCredentials(s.Data, endpoint(key.Name, key.Namespace)) {
		return nil, fmt.Errorf("%w: unexpected server secret", errConflict)
	}
	return s, nil
}

func validServerCredentials(data map[string][]byte, host string) bool {
	return string(data["host"]) == host && string(data["port"]) == strconv.Itoa(port) &&
		string(data["username"]) == postgres.Username && string(data["database"]) == postgres.Database &&
		len(data["password"]) > 0 && len(data["ca.crt"]) > 0 && len(data["tls.crt"]) > 0 && len(data["tls.key"]) > 0
}

func (r *Reconciler) publish(ctx context.Context, b *graft.DatabaseBranch, server *corev1.Secret) error {
	data := make(map[string][]byte)
	for _, key := range []string{"host", "port", "database", "username", "password", "ca.crt"} {
		if len(server.Data[key]) == 0 {
			return fmt.Errorf("%w: missing credential field %s", errConflict, key)
		}
		data[key] = server.Data[key]
	}

	s, err := r.reserveClientSecret(ctx, b)
	if err != nil {
		return err
	}
	if s.Immutable != nil || len(s.Data) != 0 {
		if s.Immutable == nil || !*s.Immutable || !maps.EqualFunc(s.Data, data, bytes.Equal) {
			return fmt.Errorf("%w: unexpected client credentials", errConflict)
		}
		return nil
	}

	if err := r.authorizePublication(ctx, b); err != nil {
		return err
	}
	s.Immutable, s.Data = new(true), data
	return r.Update(ctx, s)
}

// Create only an empty Secret. Publish by UID and resource version so a delayed
// write cannot copy credentials into a recreated namespace or replacement Secret.
func (r *Reconciler) reserveClientSecret(ctx context.Context, b *graft.DatabaseBranch) (*corev1.Secret, error) {
	var s corev1.Secret
	key := client.ObjectKey{Namespace: b.Namespace, Name: resourceName(b)}
	err := r.Get(ctx, key, &s)
	if apierrors.IsNotFound(err) {
		s.ObjectMeta = metadata(b, b.Namespace)
		s.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(b, graft.GroupVersion.WithKind("DatabaseBranch"))}
		err = r.Create(ctx, &s)
	}
	if err != nil {
		return nil, err
	}
	if s.UID == "" || s.ResourceVersion == "" || !metav1.IsControlledBy(&s, b) ||
		s.Labels[ownerLabel] != string(b.UID) || !s.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("%w: unexpected client secret", errConflict)
	}
	return &s, nil
}

func (r *Reconciler) authorizePublication(ctx context.Context, b *graft.DatabaseBranch) error {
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
	return nil
}
