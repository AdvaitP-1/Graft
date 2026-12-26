package main

import "testing"

func TestValidateNamespaces(t *testing.T) {
	if err := validateNamespaces("graft-preview", "graft-db"); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{
		{"same", "same"},
		{"", "runtime"},
		{"preview", ""},
		{"invalid.name", "runtime"},
		{"preview", "Invalid"},
	} {
		err := validateNamespaces(pair[0], pair[1])
		if err == nil {
			t.Errorf("accepted namespace pair %q", pair)
		}
	}
}
