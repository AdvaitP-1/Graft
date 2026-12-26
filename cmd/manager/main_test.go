package main

import "testing"

func TestValidateNamespaces(t *testing.T) {
	if err := validateNamespaces("graft-preview", "graft-db", "graft-system"); err != nil {
		t.Fatal(err)
	}
	for _, ns := range [][3]string{
		{"same", "same", "system"},
		{"preview", "runtime", "preview"},
		{"preview", "runtime", "runtime"},
		{"", "runtime", "system"},
		{"preview", "", "system"},
		{"preview", "runtime", ""},
		{"invalid.name", "runtime", "system"},
		{"preview", "Invalid", "system"},
		{"preview", "runtime", "system-"},
	} {
		if err := validateNamespaces(ns[0], ns[1], ns[2]); err == nil {
			t.Errorf("accepted namespaces %q", ns)
		}
	}
}
