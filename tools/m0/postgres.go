package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type postgres struct {
	run   func(context.Context, ...string) (string, error)
	input func(context.Context, string, ...string) (string, error)
}

// Expand the password inside the container. Requiring SCRAM rejects accidental trust authentication.
const psql = `
export PGPASSWORD="${POSTGRES_PASSWORD:?}" PGREQUIREAUTH=scram-sha-256 PGCONNECT_TIMEOUT=2
exec psql -XqAtw --set=ON_ERROR_STOP=1 -h 127.0.0.1 -U postgres -d postgres "$@"`

func (p postgres) scalar(ctx context.Context, pod, query string) (string, error) {
	out, err := p.run(ctx, "kubectl", "exec", pod, "--", "sh", "-ec", psql, "psql", "-c", query)
	return strings.TrimSpace(out), err
}

func (p postgres) script(ctx context.Context, pod, sql string) error {
	_, err := p.input(ctx, sql, "kubectl", "exec", "-i", pod, "--", "sh", "-ec", psql)
	return err
}

func (p postgres) waitReady(ctx context.Context, pod string) error {
	for ctx.Err() == nil {
		result, err := p.scalar(ctx, pod, "SELECT 1")
		if err == nil {
			if result != "1" {
				return fmt.Errorf("%s: unexpected readiness result %q", pod, result)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for PostgreSQL on %s: %w (last attempt: %v)", pod, ctx.Err(), err)
		case <-time.After(250 * time.Millisecond):
		}
	}
	return ctx.Err()
}

// Distinct 960-byte payloads keep storage compression from dominating the benchmark.
const payload = `(
	SELECT string_agg(sha256(int4send(id) || int4send(part)), ''::bytea ORDER BY part)
	FROM generate_series(1, 30) AS chunks(part)
)`

func (p postgres) seed(ctx context.Context, pod string, rows int) error {
	if rows < 1 {
		return fmt.Errorf("seed row count must be positive, got %d", rows)
	}
	return p.script(ctx, pod, fmt.Sprintf(`
BEGIN;
CREATE TABLE customers (
	id integer PRIMARY KEY,
	payload bytea NOT NULL,
	archived boolean NOT NULL DEFAULT false
);
INSERT INTO customers (id, payload)
SELECT id, `+payload+` FROM generate_series(1, %d) AS customers(id);
CREATE INDEX archived_customers ON customers (id) WHERE archived;

CREATE TABLE preferences (
	customer_id integer PRIMARY KEY REFERENCES customers,
	subscribed boolean NOT NULL
);
INSERT INTO preferences
SELECT id, mod(id, 2) = 0 FROM customers WHERE id <= 1000;
ANALYZE customers;
ANALYZE preferences;
COMMIT;
CHECKPOINT;
`, rows))
}

func (p postgres) migrate(ctx context.Context, pod string) error {
	return p.script(ctx, pod, `
BEGIN;
DROP TABLE preferences;
UPDATE customers SET archived = true WHERE mod(id, 100) = 1;
COMMIT;
CHECKPOINT;
`)
}

func (p postgres) verify(ctx context.Context, pod string, rows int) error {
	return p.checkFixture(ctx, pod, rows, false)
}

func (p postgres) verifyMigrated(ctx context.Context, pod string, rows int) error {
	return p.checkFixture(ctx, pod, rows, true)
}

func (p postgres) checkFixture(ctx context.Context, pod string, rows int, migrated bool) error {
	preferences := fmt.Sprintf(`(
		SELECT count(*) = %d AND bool_and(customer_id <= 1000 AND subscribed = (mod(customer_id, 2) = 0))
		FROM preferences
	)`, min(rows, 1000))
	if migrated {
		preferences = "to_regclass('public.preferences') IS NULL"
	}
	result, err := p.scalar(ctx, pod, fmt.Sprintf(`
SELECT count(*) = %[1]d
   AND bool_and(id BETWEEN 1 AND %[1]d
                AND archived = (%[2]t AND mod(id, 100) = 1)
                AND payload = `+payload+`)
   AND %[3]s
FROM customers`, rows, migrated, preferences))
	if err != nil {
		return fmt.Errorf("checking fixture on %s: %w", pod, err)
	}
	if result != "t" {
		return fmt.Errorf("%s: fixture mismatch (expected %d customers, migrated=%t)", pod, rows, migrated)
	}
	return nil
}

func (p postgres) size(ctx context.Context, pod string) (uint64, error) {
	result, err := p.scalar(ctx, pod, "SELECT pg_database_size(current_database())")
	if err != nil {
		return 0, err
	}
	size, err := strconv.ParseUint(result, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: parse database size: %w", pod, err)
	}
	return size, nil
}
