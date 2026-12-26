//go:build postgres

package transform

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

const fixture = `
CREATE TABLE public.people (id integer PRIMARY KEY, name text UNIQUE, note text UNIQUE);
CREATE TABLE public.orders ("person ""name" text REFERENCES public.people(name));`

const rules = `{"tables":[
  {"name":"people","columns":[
    {"name":"id","type":"integer","action":"keep"},
    {"name":"name","type":"text","action":"hmac","domain":"person"},
    {"name":"note","type":"text","action":"nullify"}]},
  {"name":"orders","columns":[
    {"name":"person \"name","type":"text","action":"hmac","domain":"person"}]}]}`

func TestImport(t *testing.T) {
	ctx := t.Context()
	cluster := startCluster(t)
	admin := connect(t, cluster, "postgres", "postgres")
	execSQL(t, admin, "CREATE ROLE reader LOGIN")
	execSQL(t, admin, fixture+`
	    INSERT INTO people SELECT n, '敏感-' || n, 'private-' || n FROM generate_series(1,10000) n;
	    INSERT INTO people VALUES (10001, NULL, NULL);
	    INSERT INTO orders SELECT name FROM people;
	    GRANT SELECT ON ALL TABLES IN SCHEMA public TO reader;`)
	reader := connect(t, cluster, "postgres", "reader")
	var previous string
	for i := range 2 {
		db := fmt.Sprintf("clean%d", i)
		execSQL(t, admin, "CREATE DATABASE "+db)
		dst := connect(t, cluster, db, "postgres")
		if err := Import(ctx, reader, dst, []byte(rules), []byte(fixture)); err != nil {
			t.Fatal(err)
		}
		var name string
		err := dst.QueryRow(ctx, `
		    SELECT name FROM people WHERE id = 1
		      AND (SELECT count(*) FROM people JOIN orders o ON name = o."person ""name") = 10000
		      AND (SELECT count(*) FROM people WHERE name IS NULL) = 1
		      AND NOT EXISTS (SELECT FROM people WHERE note IS NOT NULL OR name !~ '^[a-f0-9]{64}$')
		      AND (SELECT id FROM graft_marker) = 1`).Scan(&name)
		if err != nil || name == previous {
			t.Fatalf("invalid transformed data or repeated key: %v", err)
		}
		previous = name
		if err := Import(ctx, reader, dst, []byte(rules), []byte(fixture)); err == nil {
			t.Fatal("imported over an existing database")
		}
	}
	execSQL(t, admin, "CREATE DATABASE clean")
	dst := connect(t, cluster, "clean", "postgres")
	weaker := strings.Replace(fixture, "REFERENCES public.people(name)", "", 1)
	if err := Import(ctx, reader, dst, []byte(rules), []byte(weaker)); err == nil {
		t.Fatal("accepted missing foreign key")
	}
	for _, tc := range []struct{ name, change, want string }{
		{"collision", strings.Replace(rules, `"action":"nullify"`, `"action":"constant","value":"dupe"`, 1), "copy or constraint validation failed"},
		{"foreign key", strings.Replace(rules, `"domain":"person"`, `"domain":"other"`, 1), "incompatible foreign key transformations"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Import(ctx, reader, dst, []byte(tc.change), []byte(fixture))
			if err == nil || err.Error() != tc.want {
				t.Fatalf("expected sanitized constraint error, got %v", err)
			}
			var empty bool
			if err := dst.QueryRow(ctx, "SELECT to_regclass('public.people') IS NULL").Scan(&empty); err != nil || !empty {
				t.Fatalf("partial import: %v", err)
			}
		})
	}
	execSQL(t, admin, "ALTER TABLE people ADD COLUMN secret text")
	if err := Import(ctx, reader, dst, []byte(rules), []byte(fixture)); err == nil {
		t.Fatal("accepted unclassified column")
	}
}

func startCluster(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(cmd string, args ...string) {
		t.Helper()
		if out, err := exec.Command(cmd, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", cmd, err, out)
		}
	}
	run("initdb", "-D", dir+"/db", "-U", "postgres", "--auth-local=trust", "--auth-host=reject", "-E", "UTF8", "--no-locale")
	run("pg_ctl", "-D", dir+"/db", "-l", dir+"/log", "-o", "-h '' -k "+dir, "-w", "start")
	t.Cleanup(func() { run("pg_ctl", "-D", dir+"/db", "-w", "stop") })
	return dir
}

func connect(t *testing.T, dir, db, user string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), fmt.Sprintf("host=%s dbname=%s user=%s", dir, db, user))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func execSQL(t *testing.T, conn *pgx.Conn, sql string) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}

const typedDDL = `
CREATE TABLE public.customer (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    external_id uuid NOT NULL,
    balance numeric(12,2) CHECK (balance>=0),
    born date, edited timestamp(3), created timestamptz,
    active boolean, details jsonb, tags text[], codes integer[],
    UNIQUE(id,external_id)
);
CREATE TABLE public.order_item (
    id serial PRIMARY KEY, buyer bigint, ref uuid,
    FOREIGN KEY (buyer,ref) REFERENCES public.customer(id,external_id)
);`

const typedPolicy = `{"tables":[
    {"name":"customer","columns":[
        {"name":"id","type":"bigint","action":"keep"},
        {"name":"external_id","type":"uuid","action":"hmac","domain":"id"},
        {"name":"balance","type":"numeric(12,2)","action":"constant","value":"42.13"},
        {"name":"born","type":"date","action":"constant","value":"2001-01-01"},
        {"name":"edited","type":"timestamp(3) without time zone","action":"constant","value":"2010-01-02 03:04:05.123"},
        {"name":"created","type":"timestamp with time zone","action":"constant","value":"2009-03-04 10:11:12+00"},
        {"name":"active","type":"boolean","action":"keep"},
        {"name":"details","type":"jsonb","action":"constant","value":"{}"},
        {"name":"tags","type":"text[]","action":"constant","value":"{redacted}"},
        {"name":"codes","type":"integer[]","action":"nullify"}]},
    {"name":"order_item","columns":[
        {"name":"id","type":"integer","action":"keep"},
        {"name":"buyer","type":"bigint","action":"keep"},
        {"name":"ref","type":"uuid","action":"hmac","domain":"id"}]}
]}`

func TestTypedImport(t *testing.T) {
	cluster := startCluster(t)
	admin := connect(t, cluster, "postgres", "postgres")
	execSQL(t, admin, typedDDL+`
        CREATE USER reader;
        GRANT SELECT ON ALL TABLES IN SCHEMA public TO reader;`)
	reader := connect(t, cluster, "postgres", "reader")
	execSQL(t, admin, "CREATE DATABASE clean")
	dst := connect(t, cluster, "clean", "postgres")
	for _, tc := range []struct{ name, rules, ddl string }{
		{"mismatched composite key", strings.Replace(typedPolicy, `"domain":"id"`, `"domain":"other"`, 1), typedDDL},
		{"invalid date", strings.Replace(typedPolicy, "2001-01-01", "not-a-date", 1), typedDDL},
		{"numeric overflow", strings.Replace(typedPolicy, "42.13", "1234567890123456", 1), typedDDL},
		{"missing check", typedPolicy, strings.Replace(typedDDL, " CHECK (balance>=0)", "", 1)},
		{"missing identity", typedPolicy, strings.Replace(typedDDL, " GENERATED ALWAYS AS IDENTITY", "", 1)},
		{"missing non-null", typedPolicy, strings.Replace(typedDDL, " NOT NULL", "", 1)},
		{"standalone sequence", typedPolicy, typedDDL + " CREATE SEQUENCE unapproved"},
		{"cyclic sequence", typedPolicy, typedDDL + " ALTER SEQUENCE order_item_id_seq CYCLE"},
		{"unrelated default", typedPolicy, typedDDL + " ALTER TABLE order_item ALTER COLUMN id SET DEFAULT 5"},
		{"mismatched precision", typedPolicy, strings.Replace(typedDDL, "12,2", "12,3", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := Import(t.Context(), reader, dst, []byte(tc.rules), []byte(tc.ddl)); err == nil {
				t.Fatal("accepted incompatible policy or destination on empty database")
			}
		})
	}
	execSQL(t, admin, `
        INSERT INTO customer OVERRIDING SYSTEM VALUE VALUES
        (42,'12345678-1234-1234-1234-123456789abc',1.01,'1990-01-01',now(),now(),true,'{"raw":"secret"}','{secret}', '{123}'),
        (43,gen_random_uuid(),NULL,NULL,NULL,NULL,false,'null',NULL,NULL),
        (44,gen_random_uuid(),NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL);
        INSERT INTO order_item SELECT 31,id,external_id FROM customer WHERE id=42;`)
	if err := Import(t.Context(), reader, dst, []byte(typedPolicy), []byte(typedDDL)); err != nil {
		t.Fatal(err)
	}
	var valid bool
	err := dst.QueryRow(t.Context(), `
        SELECT external_id <> '12345678-1234-1234-1234-123456789abc'
           AND balance=42.13 AND born='2001-01-01' AND edited='2010-01-02 03:04:05.123'
           AND created='2009-03-04 10:11:12+00' AND active
           AND details='{}'::jsonb AND tags='{redacted}' AND codes IS NULL
           AND (SELECT details='{}'::jsonb AND NOT active AND tags IS NULL FROM customer WHERE id=43)
           AND (SELECT details IS NULL FROM customer WHERE id=44)
           AND nextval('customer_id_seq')=45 AND nextval('order_item_id_seq')=32
        FROM customer c JOIN order_item o ON (o.buyer,o.ref)=(c.id,c.external_id)
        WHERE c.id=42`).Scan(&valid)
	if err != nil || !valid {
		t.Fatalf("invalid typed import: %v", err)
	}
}
