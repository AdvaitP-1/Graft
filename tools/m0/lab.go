package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"
)

//go:embed pod.yaml
var podManifest string

const (
	namespace = "graft-m0"
	image     = "docker.io/library/postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579"
)

func run(ctx context.Context, args ...string) (string, error) {
	return input(ctx, "", args...)
}

func input(ctx context.Context, stdin string, args ...string) (string, error) {
	var out strings.Builder
	err := stream(ctx, strings.NewReader(stdin), &out, args...)
	return out.String(), err
}

func stream(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	if args[0] == "kubectl" {
		args = append([]string{"kubectl", "--namespace", namespace}, args[1:]...)
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var stderr strings.Builder
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func dump(ctx context.Context, pod string, archive *os.File) error {
	return stream(ctx, nil, archive, "kubectl", "exec", pod, "--", "pg_dump",
		"-U", "postgres", "-Fc", "-Z0", "postgres")
}

func restore(ctx context.Context, pod string, archive *os.File) error {
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return stream(ctx, archive, io.Discard, "kubectl", "exec", "-i", pod, "--",
		"pg_restore", "-U", "postgres", "-d", "postgres", "--exit-on-error")
}

type lab struct {
	disk storage
	db   postgres
}

func (s storage) retireParent(ctx context.Context, dataset string) error {
	if _, err := s.run(ctx, "kubectl", "delete", "pvc/cold-seed", "--timeout=60s"); err != nil {
		return err
	}
	// OpenEBS checks this annotation only when deleting the last snapshot.
	const marked = `--for=jsonpath={.metadata.annotations.openebs\.io/marked-for-deletion}=true`
	if _, err := s.run(ctx, "kubectl", "-n", "openebs", "wait", "zfsvolume/"+path.Base(dataset), marked, "--timeout=60s"); err != nil {
		return fmt.Errorf("wait for OpenEBS to mark parent for deletion: %w", err)
	}
	_, err := s.run(ctx, "kubectl", "delete", "volumesnapshot/golden", "--wait=false")
	return err
}

func (l lab) start(ctx context.Context, name string) error {
	if _, err := input(ctx, fmt.Sprintf(podManifest, name, image), "kubectl", "create", "-f", "-"); err != nil {
		return err
	}
	ready, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := l.db.waitReady(ready, name); err != nil {
		events, _ := run(ctx, "kubectl", "get", "events", "--field-selector=involvedObject.name="+name)
		return fmt.Errorf("%w\n%s", err, events)
	}
	return nil
}

func stop(ctx context.Context, name string) error {
	// A successful exit of PID 1 distinguishes a clean stop from forced Pod deletion.
	if _, err := run(ctx, "kubectl", "exec", name, "--", "sh", "-ec", "kill -INT 1"); err != nil {
		return err
	}
	if _, err := run(ctx, "kubectl", "wait", "pod/"+name, "--for=jsonpath={.status.phase}=Succeeded", "--timeout=60s"); err != nil {
		return err
	}
	_, err := run(ctx, "kubectl", "delete", "pod/"+name, "--timeout=60s")
	return err
}

func (l lab) measure(ctx context.Context, name string) (datasetStat, error) {
	if _, err := run(ctx, "zpool", "sync", l.disk.pool); err != nil {
		return datasetStat{}, err
	}
	return l.disk.dataset(ctx, name)
}

func (l lab) benchmark(ctx context.Context, r *report) (err error) {
	if _, err = run(ctx, "kubectl", "create", "namespace", namespace); err != nil {
		return err
	}
	defer func() {
		log.Print("reclaiming all resources")
		start := time.Now()
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		_, deleteErr := run(cleanup, "kubectl", "delete", "namespace", namespace, "--timeout=120s")
		reclaimErr := l.waitReclaimed(cleanup)
		r.ReclaimMS = time.Since(start).Milliseconds()
		err = errors.Join(err, deleteErr, reclaimErr)
		if err == nil {
			r.Final, err = l.disk.inventory(cleanup)
		}
	}()
	if _, err = input(ctx, rand.Text(), "kubectl", "create", "secret", "generic", "fixture", "--from-file=password=/dev/stdin"); err != nil {
		return err
	}
	return l.probe(ctx, r)
}

func (l lab) waitReclaimed(ctx context.Context) error {
	for {
		objects, err := l.disk.run(ctx, "kubectl", "get", "pv,volumesnapshotcontents,zfsvolumes,zfssnapshots", "-A", "-o", "name")
		if err != nil {
			return err
		}
		datasets, err := l.disk.inventory(ctx)
		if err != nil {
			return err
		}
		if objects == "" && len(datasets) == 1 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("remaining objects %q, ZFS datasets %v: %w", objects, datasets[1:], ctx.Err())
		case <-time.After(time.Second):
		}
	}
}
