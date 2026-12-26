package main

import (
	"strings"
	"testing"
)

func TestInvalidInputRejectedBeforeClusterAccess(t *testing.T) {
	for _, input := range []string{"", `{"unknown":1}`, `{} {}`, `{} trailing`} {
		if _, err := readPlan(strings.NewReader(input)); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
}
