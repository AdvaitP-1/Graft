package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Exercise kubectl's JSON boundary without using the host kubeconfig.
func lab(t *testing.T, dir string) (options, func(string, string)) {
	t.Helper()
	t.Setenv("PATH", dir)
	t.Setenv("LAB", dir)
	mock := write(t, filepath.Join(dir, "kubectl"), `#!/bin/sh
set -eu
test "$1 $2 $3 $4 $6 $7" = "--context lab --request-timeout=15s get -o json"
case "$5" in
    */*) file=${5%/*}-${5#*/} ;;
    *) file=$5 ;;
esac
exec /bin/cat "$LAB/$file"
`)
	if err := os.Chmod(mock, 0700); err != nil {
		t.Fatal(err)
	}
	o := options{
		context: "lab", branch: "trial",
		inventory: save(t, filepath.Join(dir, "inventory"), testInventory()),
		ack:       write(t, filepath.Join(dir, "ack"), "1,-5\n2,5\n"),
		rows:      write(t, filepath.Join(dir, "rows"), "1,-5\n2,5\n"),
	}
	for resource, data := range map[string]string{
		"databasebranches.graft.dev-trial": `{"metadata":{"uid":"br"},"status":{"phase":"Ready"}}`,
		"pod-client": `{
			"metadata":{"uid":"cl","labels":{"graft.dev/client":"br"}},
			"spec":{"nodeName":"c"},"status":{"conditions":[{"type":"Ready","status":"True"}]}
		}`,
		"pvc-graft-br": `{"metadata":{"uid":"cl1"},"spec":{"volumeName":"pv1"},"status":{"phase":"Bound"}}`,
		"pv-pv1": `{
			"metadata":{"name":"pv1","uid":"vol"},
			"spec":{"claimRef":{"name":"graft-br","namespace":"graft-db","uid":"cl1"},
				"csi":{"driver":"driver.longhorn.io","volumeHandle":"h"}},
			"status":{"phase":"Bound"}
		}`,
	} {
		write(t, filepath.Join(dir, resource), data)
	}
	install := func(writer, down string) {
		nodes, s := placement(writer, down)
		save(t, filepath.Join(dir, "nodes"), nodes)
		save(t, filepath.Join(dir, "replicas.longhorn.io"), s.replicas)
		save(t, filepath.Join(dir, "volumes.longhorn.io-h"), s.volume)
		save(t, filepath.Join(dir, "volumeattachments.storage.k8s.io"), s.attachments)
		save(t, filepath.Join(dir, "pods"), s.pods)
	}
	install("a", "")
	return o, install
}

func placement(writer, down string) (core.NodeList, state) {
	var nodes core.NodeList
	var s state
	s.volume.Metadata.UID = "lh"
	s.volume.Spec.NumberOfReplicas = 2
	s.volume.Status.CurrentNodeID = writer
	s.volume.Status.State = "attached"
	s.volume.Status.Robustness = "healthy"
	for _, name := range []string{"a", "b", "c"} {
		var node core.Node
		node.Name, node.UID = name, types.UID(name+"0")
		status := core.ConditionTrue
		switch name {
		case "c":
			node.Labels = map[string]string{"node-role.kubernetes.io/control-plane": ""}
		case down:
			status = core.ConditionUnknown
			s.volume.Status.Robustness = "degraded"
		default:
			var r replica
			r.Spec.VolumeName, r.Spec.NodeID, r.Spec.DiskID = "h", name, name+"2"
			r.Status.CurrentState = "running"
			s.replicas.Items = append(s.replicas.Items, r)
		}
		node.Status.Conditions = []core.NodeCondition{{Type: core.NodeReady, Status: status}}
		nodes.Items = append(nodes.Items, node)
	}
	var attachment storage.VolumeAttachment
	attachment.Spec.NodeName, attachment.Spec.Attacher = writer, "driver.longhorn.io"
	attachment.Spec.Source.PersistentVolumeName = new("pv1")
	attachment.Status.Attached = true
	s.attachments.Items = []storage.VolumeAttachment{attachment}

	var pod core.Pod
	pod.Name, pod.UID = "graft-br", types.UID("pod-"+writer)
	pod.Spec.NodeName = writer
	pod.Spec.Volumes = []core.Volume{{VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: pod.Name}}}}
	pod.Status.Conditions = []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}
	s.pods.Items = []core.Pod{pod}
	return nodes, s
}

func TestOfflineNodeStatus(t *testing.T) {
	list, _ := placement("b", "a")
	nodes := make(map[string]core.Node)
	for _, node := range list.Items {
		nodes[node.Name] = node
	}
	p := checkpoint{Phase: "degraded", Inventory: testInventory()}
	if p.checkNodes(nodes) == nil {
		t.Fatal("accepted missing fence")
	}
	p.Fence = &fence{"a", "a0", "a1", "off", "BMC", time.Now()}
	for _, status := range []core.ConditionStatus{core.ConditionUnknown, core.ConditionFalse, core.ConditionTrue, "", "Invalid"} {
		nodes["a"].Status.Conditions[0].Status = status
		want := status == core.ConditionUnknown || status == core.ConditionFalse
		if got := p.checkNodes(nodes) == nil; got != want {
			t.Errorf("Ready status %q accepted = %t", status, got)
		}
	}
}
