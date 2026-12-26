package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPostgresAuthentication(t *testing.T) {
	const secret = "must-not-leave-the-container"
	t.Setenv("POSTGRES_PASSWORD", secret)

	check := func(args []string) {
		t.Helper()
		cmd := strings.Join(args, " ")
		if strings.Contains(cmd, secret) {
			t.Fatal("password leaked to command arguments")
		}
		for _, required := range []string{"-h 127.0.0.1", "PGREQUIREAUTH=scram-sha-256", "ON_ERROR_STOP=1"} {
			if !strings.Contains(cmd, required) {
				t.Errorf("missing psql setting %q", required)
			}
		}
	}

	db := postgres{
		run: func(_ context.Context, args ...string) (string, error) {
			check(args)
			return "1\n", nil
		},
		input: func(_ context.Context, sql string, args ...string) (string, error) {
			check(args)
			if sql == "" || strings.Contains(sql, secret) {
				t.Error("expected SQL without a password on stdin")
			}
			return "", nil
		},
	}
	if err := db.waitReady(t.Context(), "source"); err != nil {
		t.Fatal(err)
	}
	if err := db.seed(t.Context(), "source", 100); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresWaitReadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	db := postgres{run: func(context.Context, ...string) (string, error) {
		t.Fatal("attempted a connection after cancellation")
		return "", nil
	}}
	if err := db.waitReady(ctx, "clone"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestPostgresWaitReadyRetriesStartupErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		db := postgres{run: func(context.Context, ...string) (string, error) {
			attempts++
			if attempts < 3 {
				return "", errors.New("connection refused")
			}
			return "1\n", nil
		}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := db.waitReady(ctx, "source"); err != nil {
			t.Fatal(err)
		}
		if attempts != 3 {
			t.Fatalf("readiness took %d attempts, want 3", attempts)
		}
	})
}

func TestPostgresWaitReadyDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		db := postgres{run: func(context.Context, ...string) (string, error) {
			attempts++
			return "", errors.New("authentication failed")
		}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		err := db.waitReady(ctx, "clone")
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "authentication failed") {
			t.Fatalf("expected deadline with last connection error, got %v", err)
		}
		if attempts != 1 {
			t.Fatalf("expected cancellation during retry delay, got %d attempts", attempts)
		}
	})
}

func TestPostgresRejectsAmbiguousResults(t *testing.T) {
	for _, result := range []string{"", "f", "1\n1", "t\nf"} {
		db := postgres{run: func(context.Context, ...string) (string, error) {
			return result, nil
		}}
		if err := db.waitReady(t.Context(), "source"); err == nil {
			t.Errorf("readiness accepted %q", result)
		}
		if err := db.verify(t.Context(), "sibling", 10); err == nil {
			t.Errorf("unmodified fixture accepted %q", result)
		}
		if err := db.verifyMigrated(t.Context(), "clone", 10); err == nil {
			t.Errorf("migrated fixture accepted %q", result)
		}
	}
}

func TestPostgresCommandFailureOverridesOutput(t *testing.T) {
	failed := errors.New("SQL error")
	db := postgres{
		input: func(context.Context, string, ...string) (string, error) { return "", failed },
		run:   func(context.Context, ...string) (string, error) { return "t\n", failed },
	}
	if err := db.seed(t.Context(), "source", 1); !errors.Is(err, failed) {
		t.Fatalf("seed lost SQL error: %v", err)
	}
	if err := db.migrate(t.Context(), "clone"); !errors.Is(err, failed) {
		t.Fatalf("migration lost SQL error: %v", err)
	}
	if err := db.verifyMigrated(t.Context(), "clone", 1); !errors.Is(err, failed) {
		t.Fatalf("verification lost SQL error: %v", err)
	}
	if _, err := db.size(t.Context(), "clone"); !errors.Is(err, failed) {
		t.Fatalf("size lost SQL error: %v", err)
	}
}

func TestPostgresRejectsEmptyFixture(t *testing.T) {
	for _, rows := range []int{-1, 0} {
		if err := (postgres{}).seed(t.Context(), "source", rows); err == nil {
			t.Errorf("accepted %d rows", rows)
		}
	}
}

func TestPostgresSize(t *testing.T) {
	for _, tc := range []struct {
		output  string
		want    uint64
		wantErr bool
	}{
		{"5368709120\n", 5 << 30, false},
		{"-1", 0, true},
		{"18446744073709551616", 0, true},
		{"100\n101", 0, true},
	} {
		db := postgres{run: func(context.Context, ...string) (string, error) {
			return tc.output, nil
		}}
		size, err := db.size(t.Context(), "source")
		if size != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("size %q returned (%d, %v), want %d, wantErr=%t", tc.output, size, err, tc.want, tc.wantErr)
		}
	}
}
