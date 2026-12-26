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
CREATE TABLE public.people (id integer PRIMARY KEY, name text UNIQUE, note text);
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
	    INSERT INTO people SELECT n, '敏感-' || n, 'private' FROM generate_series(1,10000) n;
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
	for name, change := range map[string]string{
		"collision":   strings.Replace(rules, `"action":"hmac","domain":"person"`, `"action":"constant","value":"dupe"`, 1),
		"foreign key": strings.Replace(rules, `"domain":"person"`, `"domain":"other"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			err := Import(ctx, reader, dst, []byte(change), []byte(fixture))
			if err == nil || err.Error() != "copy or constraint validation failed" {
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
