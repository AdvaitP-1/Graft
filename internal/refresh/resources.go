package refresh

import (
	_ "embed"

	"github.com/AdvaitP-1/Graft/internal/postgres"
	snapshot "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

//go:embed database.sh
var databaseScript string

const (
	templateLabel = "graft.dev/template-uid"
	stageLabel    = "graft.dev/refresh-stage"
	checkSuffix   = "-check"
)

func (b build) metadata(check bool) metav1.ObjectMeta {
	name, stage := b.name, "build"
	if check {
		name, stage = name+checkSuffix, "verify"
	}
	return metav1.ObjectMeta{
		Namespace: b.template.Namespace, Name: name,
		Labels: map[string]string{templateLabel: string(b.template.UID), stageLabel: stage},
	}
}

func (b build) claim(source *snapshot.VolumeSnapshot) *core.PersistentVolumeClaim {
	size := b.Size
	spec := core.PersistentVolumeClaimSpec{
		StorageClassName: &b.template.Spec.StorageClassName, AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
	}
	if source != nil {
		size = source.Status.RestoreSize.DeepCopy()
		spec.DataSource = &core.TypedLocalObjectReference{APIGroup: new("snapshot.storage.k8s.io"), Kind: "VolumeSnapshot", Name: source.Name}
	}
	spec.Resources.Requests = core.ResourceList{core.ResourceStorage: size}
	return &core.PersistentVolumeClaim{ObjectMeta: b.metadata(source != nil), Spec: spec}
}

func (b build) snapshot() *snapshot.VolumeSnapshot {
	return &snapshot.VolumeSnapshot{ObjectMeta: b.metadata(false), Spec: snapshot.VolumeSnapshotSpec{
		VolumeSnapshotClassName: &b.SnapshotClass,
		Source:                  snapshot.VolumeSnapshotSource{PersistentVolumeClaimName: &b.name},
	}}
}

func (b build) pod(check bool) *core.Pod {
	meta := b.metadata(check)
	security := &core.SecurityContext{
		ReadOnlyRootFilesystem: new(true), AllowPrivilegeEscalation: new(false),
		Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}},
	}
	limits := core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("100m"), core.ResourceMemory: resource.MustParse("256Mi")},
		Limits:   core.ResourceList{core.ResourceCPU: resource.MustParse("2"), core.ResourceMemory: resource.MustParse("1Gi")},
	}
	db := core.Container{
		Name: "postgres", Image: postgres.Image, ImagePullPolicy: core.PullIfNotPresent,
		Command:   []string{"/bin/sh", "-ec", databaseScript, "database", meta.Labels[stageLabel]},
		Env:       []core.EnvVar{{Name: "PGDATA", Value: postgres.DataDirectory}},
		Resources: limits, SecurityContext: security,
		VolumeMounts: []core.VolumeMount{{Name: "data", MountPath: postgres.DataMount}, {Name: "work", MountPath: "/work"}},
	}
	spec := core.PodSpec{
		AutomountServiceAccountToken: new(false), RestartPolicy: core.RestartPolicyNever,
		ActiveDeadlineSeconds: new(int64(buildLimit.Seconds())),
		SecurityContext: &core.PodSecurityContext{
			RunAsNonRoot: new(true), RunAsUser: new(postgres.UserID), RunAsGroup: new(postgres.UserID), FSGroup: new(postgres.UserID),
			FSGroupChangePolicy: new(core.FSGroupChangeOnRootMismatch),
			SeccompProfile:      &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault},
		},
		Volumes: []core.Volume{
			{Name: "data", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: meta.Name}}},
			{Name: "work", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{Medium: core.StorageMediumMemory}}},
		},
	}
	mount := func(name, path string, src core.VolumeSource) {
		spec.Volumes = append(spec.Volumes, core.Volume{Name: name, VolumeSource: src})
		db.VolumeMounts = append(db.VolumeMounts, core.VolumeMount{Name: name, MountPath: path, ReadOnly: true})
	}
	if check {
		db.VolumeMounts = append(db.VolumeMounts, core.VolumeMount{Name: "work", MountPath: "/run/graft"})
		if b.Checks != "" {
			db.Command = append(db.Command, "checks")
			mount("checks", "/checks", core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{
				LocalObjectReference: core.LocalObjectReference{Name: b.Checks}, Items: []core.KeyToPath{{Key: "canary", Path: "canary"}},
			}})
		}
	} else {
		mount("input", "/input", core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: b.SourceSecret, DefaultMode: new(int32(0440))}})
		mount("rules", "/rules", core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: b.Policy}}})
	}
	mount("tools", "/tools", core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}})
	spec.InitContainers = []core.Container{{
		Name: "install", Image: b.ImportImage, ImagePullPolicy: core.PullIfNotPresent,
		Command: []string{"/graft-import", "--install"}, VolumeMounts: []core.VolumeMount{{Name: "tools", MountPath: "/tools"}},
		SecurityContext: security, Resources: limits,
	}}
	spec.Containers = []core.Container{db}
	return &core.Pod{ObjectMeta: meta, Spec: spec}
}
