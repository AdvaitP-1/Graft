package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type cluster string

func (c cluster) get(namespace, resource string, dst any, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := []string{"--context", string(c), "--request-timeout=15s", "get", resource, "-o", "json"}
	if namespace != "" {
		cmd = append(cmd, "-n", namespace)
	}
	data, err := exec.CommandContext(ctx, "kubectl", append(cmd, args...)...).Output()
	if err != nil {
		return fmt.Errorf("kubectl get %s: %w", resource, err)
	}
	return json.Unmarshal(data, dst)
}

func (c cluster) nodes() (map[string]core.Node, error) {
	var list core.NodeList
	if err := c.get("", "nodes", &list); err != nil {
		return nil, err
	}
	if len(list.Items) < 3 {
		return nil, errors.New("need at least three independent hosts for the control plane and two storage workers")
	}
	nodes := make(map[string]core.Node)
	for _, node := range list.Items {
		nodes[node.Name] = node
	}
	return nodes, nil
}

func validID(s string) bool { return s != "" && strings.TrimSpace(s) == s }

func (p checkpoint) checkNodes(nodes map[string]core.Node) error {
	i := p.Inventory
	if err := i.checkVersions(); err != nil {
		return err
	}
	if p.Phase == "degraded" && p.Fence == nil {
		return errors.New("missing power-off evidence")
	}
	seen := make(map[string]bool)
	for index, h := range []host{i.Control, i.Writer, i.Standby} {
		node, ok := nodes[h.Node]
		id := strings.ToLower(h.PhysicalID)
		if !ok || !h.matches(&node) || seen[id] {
			return fmt.Errorf("missing, replaced or colocated physical host for %q", h.Node)
		}
		seen[id] = true
		_, control := node.Labels["node-role.kubernetes.io/control-plane"]
		if control != (index == 0) {
			return fmt.Errorf("unexpected control plane placement on %s", h.Node)
		}
		offline := p.Phase == "degraded" && p.Fence.Node == h.Node
		if !expectedReadiness(&node, offline) {
			return fmt.Errorf("unexpected readiness on %s", h.Node)
		}
	}
	return i.checkDisks()
}

func (h host) matches(node *core.Node) bool {
	return h.UID != "" && string(node.UID) == h.UID && node.DeletionTimestamp == nil && validID(h.PhysicalID)
}

func expectedReadiness(node *core.Node, offline bool) bool {
	var status core.ConditionStatus
	for _, condition := range node.Status.Conditions {
		if condition.Type == core.NodeReady {
			status = condition.Status
		}
	}
	if offline {
		return status == core.ConditionUnknown || status == core.ConditionFalse
	}
	return status == core.ConditionTrue
}

func (i inventory) checkVersions() error {
	for _, v := range []string{i.Source, i.Kubernetes, i.CNI, i.Longhorn} {
		if strings.TrimSpace(v) == "" {
			return errors.New("missing host evidence or component versions")
		}
	}
	return nil
}

func (i inventory) checkDisks() error {
	a, b := i.Writer, i.Standby
	if a.Node == b.Node || !validID(a.DiskID) || !validID(b.DiskID) || strings.EqualFold(a.DiskID, b.DiskID) ||
		!validID(a.DeviceID) || !validID(b.DeviceID) || strings.EqualFold(a.DeviceID, b.DeviceID) {
		return errors.New("need separate physical devices and Longhorn disk IDs")
	}
	return nil
}

type volume struct {
	Metadata metav1.ObjectMeta
	Spec     struct{ NumberOfReplicas int }
	Status   struct{ CurrentNodeID, Robustness, State string }
}

type replica struct {
	Metadata metav1.ObjectMeta
	Spec     struct{ VolumeName, NodeID, DiskID, FailedAt string }
	Status   struct{ CurrentState string }
}

type state struct {
	branch      graft.DatabaseBranch
	pods        core.PodList
	client      core.Pod
	claim       core.PersistentVolumeClaim
	pv          core.PersistentVolume
	attachments storage.VolumeAttachmentList
	volume      volume
	replicas    struct{ Items []replica }
}

func (c cluster) observe(p *checkpoint, prior checkpoint) error {
	var s state
	if err := c.get("graft-preview", "databasebranches.graft.dev/"+p.Branch, &s.branch); err != nil {
		return err
	}
	if s.branch.UID == "" || s.branch.DeletionTimestamp != nil || s.branch.Status.Phase != "Ready" {
		return errors.New("branch is not ready")
	}
	name := "graft-" + string(s.branch.UID)
	if err := c.get("graft-preview", "pod/client", &s.client); err != nil {
		return err
	}
	if err := c.get("graft-db", "pods", &s.pods); err != nil {
		return err
	}
	if err := c.observeStorage(name, &s); err != nil {
		return err
	}
	return s.check(p, prior)
}

func (c cluster) observeStorage(name string, s *state) error {
	if err := c.get("graft-db", "pvc/"+name, &s.claim); err != nil {
		return err
	}
	if s.claim.Spec.VolumeName == "" {
		return errors.New("unbound claim")
	}
	if err := c.get("", "pv/"+s.claim.Spec.VolumeName, &s.pv); err != nil {
		return err
	}
	if err := c.get("", "volumeattachments.storage.k8s.io", &s.attachments); err != nil {
		return err
	}
	csi := s.pv.Spec.CSI
	if csi == nil || csi.Driver != "driver.longhorn.io" || csi.VolumeHandle == "" {
		return errors.New("expected Longhorn CSI volume")
	}
	if err := c.get("longhorn-system", "volumes.longhorn.io/"+csi.VolumeHandle, &s.volume); err != nil {
		return err
	}
	return c.get("longhorn-system", "replicas.longhorn.io", &s.replicas, "-l", "longhornvolume="+csi.VolumeHandle)
}

func ready(p *core.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == core.PodReady && c.Status == core.ConditionTrue {
			return p.UID != "" && p.DeletionTimestamp == nil
		}
	}
	return false
}

func (s *state) soleConsumer(claim string) *core.Pod {
	var consumer *core.Pod
	for i := range s.pods.Items {
		pod := &s.pods.Items[i]
		for _, v := range pod.Spec.Volumes {
			if v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != claim {
				continue
			}
			if consumer != nil {
				return nil
			}
			consumer = pod
			break
		}
	}
	return consumer
}

func (s *state) check(p *checkpoint, prior checkpoint) error {
	uid := string(s.branch.UID)
	name := "graft-" + uid
	if !ready(&s.client) || s.client.Spec.NodeName != p.Inventory.Control.Node || s.client.Labels["graft.dev/client"] != uid {
		return errors.New("expected a ready branch client on the surviving control host")
	}
	consumer := s.soleConsumer(name)
	if consumer == nil || consumer.Name != name || !ready(consumer) {
		return errors.New("expected one ready consumer of the branch claim")
	}
	p.WriterNode = consumer.Spec.NodeName
	p.WriterUID = string(consumer.UID)
	writer := p.expectedWriter()
	expectReplacement := writer != p.Inventory.Writer && p.Phase == "degraded"
	replaced := prior.Phase != "" && p.WriterUID != prior.WriterUID
	if p.WriterNode != writer.Node || replaced != expectReplacement {
		return errors.New("unexpected writer identity or placement")
	}
	return s.storage(p, prior, writer)
}

func (s *state) storage(p *checkpoint, prior checkpoint, writer host) error {
	uid := string(s.branch.UID)
	name := "graft-" + uid
	if err := s.checkBinding(name); err != nil {
		return err
	}
	p.Identity = identity{
		BranchUID: uid, ClientUID: string(s.client.UID), ClaimUID: string(s.claim.UID), PVUID: string(s.pv.UID),
		Handle: s.pv.Spec.CSI.VolumeHandle, VolumeUID: string(s.volume.Metadata.UID),
	}
	if p.Identity.VolumeUID == "" || s.volume.Metadata.DeletionTimestamp != nil || (prior.Phase != "" && prior.Identity != p.Identity) {
		return errors.New("branch, client or storage identity changed")
	}
	if err := s.checkAttachment(writer); err != nil {
		return err
	}
	return s.checkReplicas(p, writer)
}

func (s *state) checkBinding(name string) error {
	ref := s.pv.Spec.ClaimRef
	if s.claim.UID == "" || s.claim.DeletionTimestamp != nil || s.pv.UID == "" || s.pv.DeletionTimestamp != nil ||
		s.claim.Status.Phase != core.ClaimBound || s.pv.Status.Phase != core.VolumeBound || s.claim.Spec.VolumeName != s.pv.Name ||
		ref == nil || ref.UID != s.claim.UID || ref.Name != name || ref.Namespace != "graft-db" {
		return errors.New("invalid claim binding")
	}
	return nil
}

func (s *state) checkAttachment(writer host) error {
	count := 0
	for i := range s.attachments.Items {
		a := &s.attachments.Items[i]
		if pv := a.Spec.Source.PersistentVolumeName; pv != nil && *pv == s.pv.Name {
			count++
			if a.Spec.Attacher != "driver.longhorn.io" || a.Spec.NodeName != writer.Node || !a.Status.Attached || a.DeletionTimestamp != nil {
				return errors.New("unexpected volume attachment")
			}
		}
	}
	if count != 1 {
		return errors.New("expected one volume attachment")
	}
	return nil
}

func (s *state) checkReplicas(p *checkpoint, writer host) error {
	health := "healthy"
	a, b := p.Inventory.Writer, p.Inventory.Standby
	expected := map[string]string{a.Node: a.DiskID, b.Node: b.DiskID}
	if p.Phase == "degraded" {
		health = "degraded"
		delete(expected, p.Fence.Node)
	}
	if err := s.volume.checkPlacement(writer, health); err != nil {
		return err
	}
	for _, r := range s.replicas.Items {
		if r.Status.CurrentState != "running" || r.Spec.FailedAt != "" {
			continue
		}
		host, ok := expected[r.Spec.NodeID]
		if !ok || host != r.Spec.DiskID || r.Metadata.DeletionTimestamp != nil || r.Spec.VolumeName != p.Identity.Handle {
			return errors.New("unexpected running replica")
		}
		delete(expected, r.Spec.NodeID)
	}
	if len(expected) > 0 {
		return errors.New("missing running replica")
	}
	return nil
}

func (v volume) checkPlacement(writer host, health string) error {
	if v.Spec.NumberOfReplicas != 2 || v.Status.CurrentNodeID != writer.Node || v.Status.State != "attached" || v.Status.Robustness != health {
		return fmt.Errorf("expected a %s two-replica volume on %s", health, writer.Node)
	}
	return nil
}
