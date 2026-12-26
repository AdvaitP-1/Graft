//go:build postgres

package refresh

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoredCanaryScan(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "db")
	run := func(program string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), program, args...)
		cmd.Env = append(os.Environ(), "PGHOST="+dir, "PGUSER=postgres", "PGDATA="+data)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", program, err, out)
		}
	}
	run("initdb", "-U", "postgres", "--auth-local=trust", "--auth-host=reject", "--no-locale", "-E", "UTF8")
	run("pg_ctl", "-l", dir+"/log", "-o", "-h '' -k "+dir, "-w", "start")
	t.Cleanup(func() {
		if _, err := os.Stat(data + "/postmaster.pid"); err == nil {
			_ = exec.Command("pg_ctl", "-D", data, "-w", "stop").Run()
		}
	})
	run("psql", "-Xqw", "-v", "ON_ERROR_STOP=1", "-c", `
CREATE TABLE public.graft_marker(id integer);
INSERT INTO graft_marker VALUES (1);
CREATE TABLE public.payload(body text);
INSERT INTO payload VALUES (repeat('z', 100000));`)
	run("pg_ctl", "-w", "stop")

	script := strings.NewReplacer("/work", dir, "/checks/canary", dir+"/input", "/tools/graft-import", "true").Replace(databaseScript)
	compressed := strings.Repeat("z", 128)
	for _, tc := range []struct {
		name  string
		input string
		pass  bool
	}{
		{"empty", "", false},
		{"blank line", "clean\n\n", false},
		{"bad character", "unsafe/marker", false},
		{"physical hit", "graft_marker", false},
		{"logical hit", "another_marker\n" + compressed + "\n", false},
		{"clean", "first_marker\nsecond-marker\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(dir+"/input", []byte(tc.input), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-ec", script, "database", "verify", "checks")
			cmd.Env = append(os.Environ(), "PGDATA="+data)
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.pass {
				t.Fatalf("unexpected scan result: %v: %s", err, out)
			}
			if tc.input != "" && bytes.Contains(out, []byte(tc.input)) {
				t.Fatal("logged marker")
			}
			if tc.name == "logical hit" {
				log, err := os.ReadFile(dir + "/canary.log")
				if err != nil || !bytes.Contains(log, []byte("canary detected")) {
					t.Fatalf("logical scan did not catch compressed marker: %v: %s", err, log)
				}
			}
		})
	}
}
