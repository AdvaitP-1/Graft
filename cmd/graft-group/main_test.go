package main

import (
	"strings"
	"testing"
)

func TestInvalidInputRejectedBeforeClusterAccess(t *testing.T) {
	for _, input := range []string{"", `{"unknown":1}`, `{} {}`, `{} trailing`,
		`{"Name":"unexpected-case"}`, `{"namespace":"a","namespace":"b"}`,
		`{"selector":{"cluster":"a","cluster":"b"}}`, `{"volumes":[{"uid":"1","uid":"2"}]}`,
		"{}" + strings.Repeat(" ", 1<<20), "{\xff}"} {
		if _, err := readPlan(strings.NewReader(input)); err == nil {
			t.Errorf("accepted invalid input starting with %.64q", input)
		}
	}
}

func TestReadPlan(t *testing.T) {
	p, err := readPlan(strings.NewReader(`{"namespace":"ingest","volumes":[{"source":"data","uid":"source-1","target":"copy"}]}`))
	if err != nil || p.Namespace != "ingest" || len(p.Volumes) != 1 || p.Volumes[0].UID != "source-1" {
		t.Fatalf("unexpected plan: %+v %v", p, err)
	}
}
