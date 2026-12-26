package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type storage struct {
	run   func(context.Context, ...string) (string, error)
	input func(context.Context, string, ...string) (string, error)
	pool  string
}

type datasetStat struct {
	Name       string `json:"name"`
	Origin     string `json:"origin"`
	Used       uint64 `json:"used_bytes"`
	Referenced uint64 `json:"referenced_bytes"`
}

func (s storage) claim(ctx context.Context, name, snapshot string) error {
	spec := map[string]any{
		"storageClassName": "graft-zfs",
		"accessModes":      []string{"ReadWriteOnce"},
		"resources":        map[string]any{"requests": map[string]string{"storage": "2Gi"}},
	}
	if snapshot != "" {
		spec["dataSource"] = map[string]string{
			"apiGroup": "snapshot.storage.k8s.io",
			"kind":     "VolumeSnapshot",
			"name":     snapshot,
		}
	}
	return s.createAndWait(ctx, "v1", "PersistentVolumeClaim", name, spec, "{.status.phase}=Bound")
}

func (s storage) snapshot(ctx context.Context, name, claim string) error {
	spec := map[string]any{
		"volumeSnapshotClassName": "graft-zfs",
		"source":                  map[string]string{"persistentVolumeClaimName": claim},
	}
	return s.createAndWait(ctx, "snapshot.storage.k8s.io/v1", "VolumeSnapshot", name, spec, "{.status.readyToUse}=true")
}

func (s storage) createAndWait(ctx context.Context, version, kind, name string, spec map[string]any, condition string) error {
	manifest, err := json.Marshal(map[string]any{
		"apiVersion": version,
		"kind":       kind,
		"metadata":   map[string]string{"name": name},
		"spec":       spec,
	})
	if err != nil {
		return fmt.Errorf("encode %s/%s: %w", kind, name, err)
	}
	if _, err := s.input(ctx, string(manifest), "kubectl", "create", "-f", "-"); err != nil {
		return fmt.Errorf("create %s/%s: %w", kind, name, err)
	}
	if _, err := s.input(ctx, string(manifest), "kubectl", "wait", "-f", "-", "--for=jsonpath="+condition, "--timeout=120s"); err != nil {
		return fmt.Errorf("wait for %s/%s %s: %w", kind, name, condition, err)
	}
	return nil
}

func (s storage) dataset(ctx context.Context, claim string) (datasetStat, error) {
	pv, err := s.run(ctx, "kubectl", "get", "pvc/"+claim, "-o", "jsonpath={.spec.volumeName}")
	if err != nil {
		return datasetStat{}, fmt.Errorf("resolve volume for pvc/%s: %w", claim, err)
	}
	pv = strings.TrimSpace(pv)
	if !strings.HasPrefix(pv, "pvc-") || strings.ContainsAny(pv, "/@") {
		return datasetStat{}, fmt.Errorf("pvc/%s has unexpected volume name %q", claim, pv)
	}
	name := s.pool + "/" + pv
	datasets, err := s.inventory(ctx)
	if err != nil {
		return datasetStat{}, err
	}
	for _, dataset := range datasets {
		if dataset.Name == name {
			return dataset, nil
		}
	}
	return datasetStat{}, fmt.Errorf("pvc/%s has no ZFS dataset %q", claim, name)
}

func (s storage) inventory(ctx context.Context) ([]datasetStat, error) {
	out, err := s.run(ctx, "zfs", "list", "-H", "-p", "-r", "-t", "filesystem,volume,snapshot", "-o", "name,origin,used,referenced", s.pool)
	if err != nil {
		return nil, fmt.Errorf("list ZFS datasets in %q: %w", s.pool, err)
	}
	var datasets []datasetStat
	for line := range strings.Lines(out) {
		fields := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(fields) != 4 || fields[0] == "" || fields[1] == "" {
			return nil, fmt.Errorf("invalid ZFS inventory row %q", line)
		}
		used, err := strconv.ParseUint(fields[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("ZFS used bytes for %q: %w", fields[0], err)
		}
		referenced, err := strconv.ParseUint(fields[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("ZFS referenced bytes for %q: %w", fields[0], err)
		}
		datasets = append(datasets, datasetStat{
			Name: fields[0], Origin: fields[1], Used: used, Referenced: referenced,
		})
	}
	if len(datasets) == 0 || datasets[0].Name != s.pool {
		return nil, fmt.Errorf("missing root dataset %q in ZFS inventory", s.pool)
	}
	return datasets, nil
}

func verifyClone(base string, clone datasetStat) error {
	if clone.Name == base {
		return fmt.Errorf("dataset %q is the base itself", base)
	}
	parent, snapshot, _ := strings.Cut(clone.Origin, "@")
	if parent != base || snapshot == "" || strings.ContainsAny(snapshot, "/@") {
		return fmt.Errorf("dataset %q has origin %q, expected a snapshot of %q", clone.Name, clone.Origin, base)
	}
	if clone.Referenced == 0 {
		return fmt.Errorf("clone %q references no data", clone.Name)
	}
	if clone.Used > clone.Referenced/10 {
		return fmt.Errorf("clone %q uses %d of %d referenced bytes before boot, exceeding the 10%% limit", clone.Name, clone.Used, clone.Referenced)
	}
	return nil
}
