package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/AdvaitP-1/Graft/internal/transform"
	"github.com/jackc/pgx/v5"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "graft-import:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "--install" {
		return install()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(args) == 1 && args[0] == "--probe" {
		return probe(ctx)
	}
	if len(args) != 0 {
		return errors.New("usage: graft-import [--install|--probe]")
	}

	dsn, err := os.ReadFile("/input/source.dsn")
	if err != nil {
		return errors.New("cannot read source configuration")
	}
	sourceURL := strings.TrimSpace(string(dsn))
	if !validSource(sourceURL) {
		return errors.New("invalid source URL or TLS mode")
	}
	rules, err := os.ReadFile("/rules/policy.json")
	if err != nil {
		return errors.New("cannot read policy")
	}
	schema, err := os.ReadFile("/rules/schema.sql")
	if err != nil {
		return errors.New("cannot read destination schema")
	}

	source, err := pgx.Connect(ctx, sourceURL)
	if err != nil {
		return errors.New("cannot connect to source")
	}
	defer source.Close(ctx)
	destination, err := pgx.Connect(ctx, "host=/work port=5432 user=postgres dbname=postgres sslmode=disable")
	if err != nil {
		return errors.New("cannot connect to local destination")
	}
	defer destination.Close(ctx)
	return transform.Import(ctx, source, destination, rules, schema)
}

func validSource(dsn string) bool {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgresql" && u.Scheme != "postgres") || u.Hostname() == "" || u.User.Username() == "" || u.Fragment != "" {
		return false
	}
	return validTLSOptions(u.RawQuery)
}

func validTLSOptions(query string) bool {
	q, err := url.ParseQuery(query)
	if err != nil || len(q["sslmode"]) != 1 {
		return false
	}
	if q.Get("sslmode") != "verify-full" {
		return false
	}
	return len(q) == 1 || len(q) == 2 && len(q["sslrootcert"]) == 1 && q.Get("sslrootcert") == "/input/ca.crt"
}

func install() error {
	in, err := os.Open("/proc/self/exe")
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile("/tools/graft-import", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0555)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}
