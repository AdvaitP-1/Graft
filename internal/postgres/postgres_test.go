package postgres

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const testHost = "graft-123.graft-db.svc"

func credentials(t *testing.T) map[string][]byte {
	t.Helper()
	data, err := NewCredentials(testHost)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestUniqueBranchCredentials(t *testing.T) {
	data, other := credentials(t), credentials(t)
	for key, want := range map[string]string{"username": "graft", "host": testHost, "port": "5432", "database": "postgres"} {
		if string(data[key]) != want {
			t.Errorf("unexpected %s", key)
		}
	}
	if len(data["password"]) < 26 {
		t.Error("short password")
	}
	for _, key := range []string{"password", "ca.crt", "tls.key", "tls.crt"} {
		if bytes.Equal(data[key], other[key]) {
			t.Errorf("reused %s", key)
		}
	}
	pair, err := tls.X509KeyPair(data["tls.crt"], data["tls.key"])
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, host string
		ca         []byte
		valid      bool
	}{
		{"matching service", testHost, data["ca.crt"], true},
		{"wrong identity", "sibling.graft-db.svc", data["ca.crt"], false},
		{"new branch with same name", testHost, other["ca.crt"], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM(tc.ca) {
				t.Fatal("invalid root certificate")
			}
			for _, now := range []time.Time{time.Now(), time.Now().Add(24 * time.Hour)} {
				_, err := pair.Leaf.Verify(x509.VerifyOptions{DNSName: tc.host, Roots: roots, CurrentTime: now})
				if (err == nil) != tc.valid {
					t.Fatalf("expected valid=%v: %v", tc.valid, err)
				}
			}
		})
	}
}

func TestRejectInvalidServiceNames(t *testing.T) {
	for _, host := range []string{"", "db", "x..svc", "*.graft.svc", "db.ns.svc:5432", "db.hello-.svc", strings.Repeat("z", 64) + ".svc", strings.Repeat("zz.", 85) + "svc"} {
		if data, err := NewCredentials(host); err == nil || data != nil {
			t.Errorf("accepted invalid service %q", host)
		}
	}
}

func TestScriptsParse(t *testing.T) {
	for _, script := range []string{StartScript, ReadinessScript} {
		if out, err := exec.Command("/bin/sh", "-nc", script).CombinedOutput(); err != nil {
			t.Fatalf("bad shell syntax: %v: %s", err, out)
		}
	}
}

func TestRejectUnsupportedDataBeforeBoot(t *testing.T) {
	for _, tc := range []struct{ name, file, value, reason string }{
		{"wrong major", "PG_VERSION", "17", "expected PostgreSQL 18"},
		{"standby", "standby.signal", "", "recovery configuration"},
		{"tablespace", "pg_tblspc/external", "", "external tablespaces"},
		{"inherited settings", "postgresql.auto.conf", "archive_mode = on", "ALTER SYSTEM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"pg_tblspc", "pg_wal"} {
				if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
					t.Fatal(err)
				}
			}
			files := map[string]string{"PG_VERSION": "18", "postgresql.auto.conf": "# generated\n"}
			files[tc.file] = tc.value
			for name, data := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("/bin/sh", "-ec", StartScript)
			cmd.Env = []string{"PGDATA=" + dir, "PATH=/bin:/usr/bin"}
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.reason) {
				t.Fatalf("expected %s, got %v: %s", tc.reason, err, out)
			}
		})
	}
}

func TestPinnedImage(t *testing.T) {
	if !regexp.MustCompile(`^docker[.]io/library/postgres@sha256:[0-9a-f]{64}$`).MatchString(Image) {
		t.Fatalf("expected a pinned PostgreSQL image, got %q", Image)
	}
}
