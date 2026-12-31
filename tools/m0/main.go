package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	pg "github.com/AdvaitP-1/Graft/internal/postgres"
)

const rows = 100_000

type trial struct {
	Name          string      `json:"name"`
	BeforeBoot    datasetStat `json:"before_boot"`
	AfterLoad     datasetStat `json:"after_load"`
	BoundMS       int64       `json:"bound_ms"`
	FirstQueryMS  int64       `json:"first_query_ms"`
	PopulatedMS   int64       `json:"populated_ms"`
	VerifiedMS    int64       `json:"verified_ms"`
	DatabaseBytes uint64      `json:"database_bytes"`
}

type report struct {
	Image          string        `json:"image"`
	Postgres       string        `json:"postgres_version"`
	Rows           int           `json:"rows"`
	Initial        []datasetStat `json:"initial"`
	Trials         []trial       `json:"trials"`
	DumpMS         int64         `json:"dump_ms"`
	SnapshotMS     int64         `json:"snapshot_ms"`
	MigrationMS    int64         `json:"migration_ms"`
	AfterMigration datasetStat   `json:"after_migration"`
	ParentDelete   []datasetStat `json:"after_parent_delete_request"`
	ReclaimMS      int64         `json:"reclaim_ms"`
	Final          []datasetStat `json:"final"`
}

func main() {
	if err := execute(); err != nil {
		log.Fatal(err)
	}
}

func execute() error {
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	if !strings.HasPrefix(host, "lima-graft-m0-") {
		return fmt.Errorf("use make m0 in a disposable lab")
	}
	if err := os.Setenv("KUBECONFIG", "/etc/rancher/k3s/k3s.yaml"); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	l := lab{disk: storage{run: run, input: input, pool: "graft"}, db: postgres{run: run, input: input}}
	r := report{Image: pg.Image, Rows: rows}
	r.Initial, err = l.disk.inventory(ctx)
	if err != nil {
		return err
	}
	if len(r.Initial) != 1 {
		return fmt.Errorf("expected an empty lab pool, got %v", r.Initial)
	}
	if err := l.benchmark(ctx, &r); err != nil {
		return err
	}
	if err := r.validate(); err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(r)
}

func (r report) validate() error {
	if len(r.Final) != 1 || len(r.Initial) != 1 || r.Initial[0].Name != r.Final[0].Name {
		return fmt.Errorf("pool inventory was not restored: %v", r.Final)
	}
	measurements, err := r.measurements()
	if err != nil {
		return err
	}
	cold, warm := measurements["cold-clone"], measurements["warm-clone"]
	if cold.Origin == "" || cold.Origin == "-" || cold.Origin != warm.Origin {
		return fmt.Errorf("clones did not share the same origin: %q, %q", cold.Origin, warm.Origin)
	}
	if warm.Name != r.AfterMigration.Name || warm.Used >= r.AfterMigration.Used {
		return fmt.Errorf("expected private allocation to increase on %s: %d -> %d", warm.Name, warm.Used, r.AfterMigration.Used)
	}
	return nil
}

func (r report) measurements() (map[string]datasetStat, error) {
	datasets := make(map[string]bool)
	measurements := make(map[string]datasetStat)
	for _, t := range r.Trials {
		if t.AfterLoad.Name == "" || datasets[t.AfterLoad.Name] || t.BeforeBoot.Name != t.AfterLoad.Name {
			return nil, fmt.Errorf("unexpected dataset identity for %s: %q", t.Name, t.AfterLoad.Name)
		}
		datasets[t.AfterLoad.Name] = true
		measurements[t.Name] = t.AfterLoad
	}
	for _, name := range []string{"cold-seed", "warm-seed", "warm-restore", "cold-clone", "warm-clone"} {
		if _, ok := measurements[name]; !ok {
			return nil, fmt.Errorf("missing measurement for %s", name)
		}
	}
	return measurements, nil
}

type source struct {
	base    string
	archive *os.File
}

func (l lab) provision(ctx context.Context, r *report, name string, from source) error {
	log.Printf("provisioning %s", name)
	t := trial{Name: name}
	snapshot := ""
	if from.base != "" {
		snapshot = "golden"
	}
	start := time.Now()
	if err := l.disk.claim(ctx, name, snapshot); err != nil {
		return err
	}
	t.BoundMS = time.Since(start).Milliseconds()
	var err error
	t.BeforeBoot, err = l.measure(ctx, name)
	if err != nil {
		return err
	}
	if from.base != "" {
		if err := verifyClone(from.base, t.BeforeBoot); err != nil {
			return err
		}
	}
	if err := l.start(ctx, name); err != nil {
		return err
	}
	t.FirstQueryMS = time.Since(start).Milliseconds()
	if err := l.populate(ctx, name, from); err != nil {
		return err
	}
	t.PopulatedMS = time.Since(start).Milliseconds()
	if err := l.db.verify(ctx, name, rows); err != nil {
		return err
	}
	t.VerifiedMS = time.Since(start).Milliseconds()
	t.DatabaseBytes, err = l.db.size(ctx, name)
	if err != nil {
		return err
	}
	t.AfterLoad, err = l.measure(ctx, name)
	if err != nil {
		return err
	}
	r.Trials = append(r.Trials, t)
	log.Printf("%s populated in %dms, verified in %dms", name, t.PopulatedMS, t.VerifiedMS)
	return nil
}

func (l lab) populate(ctx context.Context, name string, from source) error {
	switch {
	case from.archive != nil:
		if err := restore(ctx, name, from.archive); err != nil {
			return err
		}
	case from.base == "":
		if err := l.db.seed(ctx, name, rows); err != nil {
			return err
		}
	}
	marker, err := l.db.scalar(ctx, name, "SELECT subscribed FROM preferences WHERE customer_id = 2")
	if err != nil {
		return err
	}
	if marker != "t" {
		return fmt.Errorf("missing dataset marker on %s", name)
	}
	return nil
}

func (l lab) baselines(ctx context.Context, r *report) error {
	archive, err := os.CreateTemp("", "graft-*.dump")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	for _, name := range []string{"cold-seed", "warm-seed", "warm-restore"} {
		var from source
		if name == "warm-restore" {
			from.archive = archive
		}
		if err := l.provision(ctx, r, name, from); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if name == "cold-seed" {
			r.Postgres, err = l.db.scalar(ctx, name, "SHOW server_version")
			if err != nil {
				return err
			}
			start := time.Now()
			if err := dump(ctx, name, archive); err != nil {
				return fmt.Errorf("export fixture: %w", err)
			}
			r.DumpMS = time.Since(start).Milliseconds()
		}
		if err := stop(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

func (l lab) probe(ctx context.Context, r *report) error {
	if err := l.baselines(ctx, r); err != nil {
		return err
	}
	parent, err := l.disk.dataset(ctx, "cold-seed")
	if err != nil {
		return err
	}
	base := parent.Name
	start := time.Now()
	if err := l.disk.snapshot(ctx, "golden", "cold-seed"); err != nil {
		return err
	}
	r.SnapshotMS = time.Since(start).Milliseconds()
	if _, err := run(ctx, "k3s", "crictl", "rmi", pg.Image); err != nil {
		return err
	}

	for _, name := range []string{"cold-clone", "warm-clone"} {
		if err := l.provision(ctx, r, name, source{base: base}); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}

	if err := l.verifyIsolation(ctx, r); err != nil {
		return err
	}

	log.Print("requesting parent deletion with both children live")
	if err := l.disk.retireParent(ctx, base); err != nil {
		return err
	}
	if err := l.db.verify(ctx, "cold-clone", rows); err != nil {
		return err
	}
	if err := l.db.verifyMigrated(ctx, "warm-clone", rows); err != nil {
		return err
	}
	r.ParentDelete, err = l.disk.inventory(ctx)
	return err
}

func (l lab) verifyIsolation(ctx context.Context, r *report) error {
	log.Print("checking destructive migration and source isolation")
	start := time.Now()
	if err := l.db.migrate(ctx, "warm-clone"); err != nil {
		return err
	}
	r.MigrationMS = time.Since(start).Milliseconds()
	var err error
	r.AfterMigration, err = l.measure(ctx, "warm-clone")
	if err != nil {
		return err
	}
	if err := l.db.verifyMigrated(ctx, "warm-clone", rows); err != nil {
		return err
	}
	if err := l.start(ctx, "cold-seed"); err != nil {
		return err
	}
	if err := l.db.verify(ctx, "cold-seed", rows); err != nil {
		return err
	}
	return stop(ctx, "cold-seed")
}
