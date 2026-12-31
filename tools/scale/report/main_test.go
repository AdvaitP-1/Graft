package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func scaleLog() string {
	var log strings.Builder
	log.WriteString(` source_bytes
--------------
  62500000000
(1 row)
100 requests, 10 admitted, 90 rejected by quota
Seconds from creation to Ready, sorted (whole seconds): [2.0, 2.0, 2.0, 3.0, 3.0, 3.0, 4.0, 4.0, 4.0, 5.0]
`)
	for i := range 10 {
		fmt.Fprintf(&log, "graft/pvc-%d\t%d\t64000000000\tgraft/pvc-seed@published\n", i, 100+i)
		fmt.Fprintf(&log, "pod/probe-%d condition met\n", i)
	}
	log.WriteString("All ten TLS queries passed. Cross-namespace probe denied.\n")
	log.WriteString("Scale, quota reuse, namespace isolation and cleanup passed\n")
	return log.String()
}

func TestSummarize(t *testing.T) {
	r, err := summarize(strings.NewReader(scaleLog()), 50)
	if err != nil {
		t.Fatal(err)
	}
	if r.DatabaseBytes != 62500000000 || r.CloneUsedBytes != 1045 || r.PayloadGiB != 50 ||
		len(r.ReadySeconds) != 10 || r.ReadySeconds[0] != 2 || r.ReadySeconds[9] != 5 {
		t.Fatalf("unexpected report: %+v", r)
	}
}

func TestRejectIncompleteMeasurements(t *testing.T) {
	log := scaleLog()
	for _, tc := range []struct{ name, from, to string }{
		{"undersized database", "62500000000", "12500000000"},
		{"negative time", "2.0", "-1.0"},
		{"fractional time", "2.0", "1.5"},
		{"out of order", "2.0", "3.0"},
		{"missing time", "2.0, ", ""},
		{"null time", "2.0", "null"},
		{"missing clone", "graft/pvc-1", "other/data-1"},
		{"duplicate clone", "graft/pvc-1", "graft/pvc-2"},
		{"invalid allocation", "\t100\t", "\tbad\t"},
		{"negative allocation", "\t100\t", "\t-1\t"},
		{"full copy", "\t100\t", "\t62500000000\t"},
		{"copy larger than source", "\t100\t", "\t62500000001\t"},
		{"missing payload", "64000000000", "1000000"},
		{"different origin", "@published", "@previous"},
		{"missing probe", "probe-1", "other-1"},
		{"duplicate probe", "probe-1", "probe-2"},
		{"quota", "90 rejected", "80 rejected"},
		{"isolation", "denied.", "allowed."},
		{"cleanup", "cleanup passed", "cleanup failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := strings.Replace(log, tc.from, tc.to, 1)
			if _, err := summarize(strings.NewReader(bad), 50); err == nil {
				t.Fatal("accepted invalid measurements")
			}
		})
	}
	if _, err := summarize(strings.NewReader(log+log), 50); err == nil {
		t.Fatal("accepted duplicate runs")
	}
	if _, err := summarize(strings.NewReader(log), 10); err == nil {
		t.Fatal("accepted unexpected payload size")
	}
}

func TestRejectReadErrorAfterValidSummary(t *testing.T) {
	errRead := errors.New("lost log stream")
	stream := io.MultiReader(strings.NewReader(scaleLog()), iotest.ErrReader(errRead))
	if _, err := summarize(stream, 50); !errors.Is(err, errRead) {
		t.Fatalf("expected read failure, got %v", err)
	}
}

func TestRejectExtraMeasurementsAfterCleanup(t *testing.T) {
	for _, tc := range []struct{ line, reason string }{
		{"source_bytes", "expected one source size"},
		{timingPrefix + "[1,2,3,4,5,6,7,8,9,10]", "duplicate readiness"},
		{"pod/probe-10 condition met", "unexpected probe"},
		{"graft/pvc-10 110 64000000000 graft/pvc-seed@published", "unexpected clone"},
	} {
		_, err := summarize(strings.NewReader(scaleLog()+tc.line), 50)
		if err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("line %q: expected %q, got %v", tc.line, tc.reason, err)
		}
	}
}
