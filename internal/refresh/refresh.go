// Package refresh builds and checks a clean PostgreSQL snapshot before publishing it.
package refresh

import (
	"context"
	"errors"
	"fmt"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/publication"
	snapshot "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const buildLimit = 20 * time.Minute

type Runner struct {
	client.Client
	Template         client.ObjectKey
	PreviewNamespace string
	Size             resource.Quantity
	SnapshotClass    string
	ZFSNamespace     string
	SourceSecret     string
	Policy           string
	Checks           string
	ImportImage      string
	FreshFor         time.Duration
}

type build struct {
	Runner
	template             *graft.DatabaseTemplate
	name                 string
	baseUID, restoreUID  string
	importUID, verifyUID string
	snapshotUID          string
}

func (r Runner) template(ctx context.Context) (*graft.DatabaseTemplate, error) {
	var t graft.DatabaseTemplate
	if err := r.Get(ctx, r.Template, &t); err != nil {
		return nil, err
	}
	if !t.Spec.Managed || t.UID == "" || !t.DeletionTimestamp.IsZero() || t.Spec.Engine != "postgres" {
		return nil, errors.New("expected a live managed PostgreSQL template")
	}
	return &t, nil
}

func (r Runner) Run(ctx context.Context) error {
	if r.Size.Sign() <= 0 || r.FreshFor <= 0 || r.SnapshotClass == "" || r.SourceSecret == "" || r.Policy == "" || r.ImportImage == "" {
		return errors.New("missing refresh configuration")
	}
	if err := r.Collect(ctx); err != nil {
		return fmt.Errorf("collect old generations: %w", err)
	}
	t, err := r.template(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, buildLimit)
	defer cancel()
	b := build{Runner: r, template: t, name: "graft-gen-" + string(uuid.NewUUID())}
	return b.run(ctx)
}

func (b *build) run(ctx context.Context) (err error) {
	base := b.claim(nil)
	if err = b.Create(ctx, base); err != nil {
		return fmt.Errorf("allocate clean volume: %w", err)
	}
	b.baseUID = string(base.UID)
	uncertain := false
	defer func() {
		// After an ambiguous API response only a later, independent read may authorize cleanup.
		if err != nil && !uncertain {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
			defer stop()
			err = errors.Join(err, b.destroy(cleanup))
		}
	}()
	if err = b.runPod(ctx, false); err != nil {
		return fmt.Errorf("import: %w", err)
	}
	snap, err := b.capture(ctx)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	if err = b.verify(ctx, snap); err != nil {
		return err
	}
	err = publication.Publish(ctx, b.Client, b.template, snap, time.Now().Add(b.FreshFor))
	if apierrors.IsConflict(err) {
		return fmt.Errorf("template publication conflict: %w", err)
	}
	uncertain = errors.Is(err, publication.ErrUncertain)
	return err
}

func (b *build) verify(ctx context.Context, snap *snapshot.VolumeSnapshot) error {
	restored := b.claim(snap)
	if err := b.Create(ctx, restored); err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	b.restoreUID = string(restored.UID)
	if err := b.runPod(ctx, true); err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	return b.remove(ctx, &core.PersistentVolumeClaim{}, true, b.restoreUID)
}

func (b *build) runPod(ctx context.Context, check bool) error {
	pod := b.pod(check)
	if err := b.Create(ctx, pod); err != nil {
		return err
	}
	if check {
		b.verifyUID = string(pod.UID)
	} else {
		b.importUID = string(pod.UID)
	}
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		var current core.Pod
		if err := b.Get(ctx, client.ObjectKeyFromObject(pod), &current); err != nil {
			return false, err
		}
		if current.UID != pod.UID || !current.DeletionTimestamp.IsZero() {
			return false, errors.New("worker changed during refresh")
		}
		if current.Status.Phase == core.PodFailed {
			return false, errors.New("worker failed")
		}
		return current.Status.Phase == core.PodSucceeded, nil
	})
	if err != nil {
		return err
	}
	return b.remove(ctx, &core.Pod{}, check, string(pod.UID))
}

func (b *build) capture(ctx context.Context) (*snapshot.VolumeSnapshot, error) {
	snap := b.snapshot()
	if err := b.Create(ctx, snap); err != nil {
		return nil, err
	}
	b.snapshotUID = string(snap.UID)
	var ready snapshot.VolumeSnapshot
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		var current snapshot.VolumeSnapshot
		if err := b.Get(ctx, client.ObjectKeyFromObject(snap), &current); err != nil {
			return false, err
		}
		if current.UID != snap.UID || !current.DeletionTimestamp.IsZero() {
			return false, errors.New("snapshot changed during refresh")
		}
		if ok, err := snapshotReady(current.Status); !ok {
			return false, err
		}
		ready = current
		return true, nil
	})
	return &ready, err
}

func snapshotReady(s *snapshot.VolumeSnapshotStatus) (bool, error) {
	if s == nil {
		return false, nil
	}
	if s.Error != nil {
		return false, errors.New("snapshot controller reported failure")
	}
	if s.ReadyToUse == nil || !*s.ReadyToUse {
		return false, nil
	}
	if s.RestoreSize == nil || s.RestoreSize.Sign() <= 0 || s.BoundVolumeSnapshotContentName == nil || *s.BoundVolumeSnapshotContentName == "" {
		return false, errors.New("snapshot missing size or content binding")
	}
	return true, nil
}
