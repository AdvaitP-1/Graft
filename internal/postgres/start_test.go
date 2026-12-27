package postgres

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBranchIdentityDurability(t *testing.T) {
	for _, tc := range []struct {
		failAt, trace, retry string
	}{
		{"file", "file", "file pending bootstrap ready listen"},
		{"pending", "file pending", "pending bootstrap ready listen"},
		{"ready", "file pending bootstrap ready", "ready listen"},
	} {
		t.Run(tc.failAt, func(t *testing.T) {
			start := branchStartup(t, t.TempDir())
			trace, err := start(tc.failAt)
			if err == nil || trace != tc.trace {
				t.Fatalf("failed flush produced %q, %v", trace, err)
			}
			trace, err = start("")
			if err != nil || trace != tc.retry {
				t.Fatalf("retry produced %q, %v", trace, err)
			}
		})
	}
}

func TestCorruptBranchIdentityStopsStartup(t *testing.T) {
	for _, marker := range []string{".graft-pending", ".graft-ready"} {
		t.Run(marker, func(t *testing.T) {
			dir := t.TempDir()
			start := branchStartup(t, dir)
			if err := os.WriteFile(filepath.Join(dir, marker), nil, 0600); err != nil {
				t.Fatal(err)
			}
			trace, err := start("")
			if err == nil || trace != "graft: wrong branch identity" {
				t.Fatalf("corrupt identity produced %q, %v", trace, err)
			}
		})
	}
}

func branchStartup(t *testing.T, dir string) func(string) (string, error) {
	t.Helper()
	for _, name := range []string{"pg_tblspc", "pg_wal", "credentials", "work", "bin"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, data := range map[string]string{
		"PG_VERSION":           "18",
		"postgresql.auto.conf": "",
		"credentials/ca.crt":   "identity",
		"credentials/tls.key":  "test",
		"bin/pg_controldata":   "#!/bin/sh\necho 'Database cluster state: shut down'",
		"bin/pg_ctl":           "#!/bin/sh\nexit 0",
		"bin/psql":             "#!/bin/sh\necho bootstrap",
		"bin/postgres":         "#!/bin/sh\necho listen",
		"bin/sync": `#!/bin/sh
case "$1" in
    .graft-new) stage=file ;;
    .) if [ -e .graft-ready ]; then stage=ready; else stage=pending; fi ;;
    *) exit 2 ;;
esac
echo "$stage"
test "$stage" != "$FAIL_AT"
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.ReplaceAll(StartScript, "/run/graft", "$PGDATA")
	return func(failAt string) (string, error) {
		cmd := exec.Command("/bin/sh", "-ec", script)
		cmd.Env = []string{"PGDATA=" + dir, "PATH=" + filepath.Join(dir, "bin") + ":/bin:/usr/bin", "FAIL_AT=" + failAt}
		out, err := cmd.CombinedOutput()
		return strings.Join(strings.Fields(string(out)), " "), err
	}
}
