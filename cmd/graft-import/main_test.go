package main

import (
	"strings"
	"testing"
)

func TestValidSource(t *testing.T) {
	const prefix = "postgresql://reader:p%23ss@source.example:5432/postgres?"
	for _, options := range []string{"sslmode=verify-full", "sslmode=verify-full&sslrootcert=/input/ca.crt"} {
		if !validSource(prefix + options) {
			t.Errorf("rejected %s", options)
		}
	}
	for _, dsn := range []string{
		prefix,
		prefix + "sslmode=verify-full#fragment",
		prefix + "sslmode=verify-full&host=other",
		prefix + "sslmode=verify-full&sslrootcert=/input/ca.crt&sslrootcert=/input/ca.crt",
		prefix + "sslmode=verify-full&invalid=%",
		prefix + "sslmode=prefer",
		prefix + "sslmode=disable",
		prefix + "sslmode=verify-full&sslrootcert=/etc/other",
		prefix + "sslmode=verify-full&sslmode=disable",
		prefix + "sslmode=disable&options=log_statement",
		prefix + "sslmode=verify-full&sslrootcert=",
		"postgresql://host/postgres?sslmode=disable",
		"postgresql://reader@/postgres?sslmode=disable",
		"host=source sslmode=disable",
	} {
		if validSource(dsn) {
			t.Errorf("accepted %s", dsn)
		}
	}
}

func TestRejectArguments(t *testing.T) {
	err := run([]string{"--install", "private"})
	if err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("expected generic usage error")
	}
}
