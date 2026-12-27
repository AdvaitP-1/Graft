// Command report checks a captured scale lab run and summarizes its measurements.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
)

const (
	branches     = 10
	timingPrefix = "Seconds from creation to Ready, sorted (whole seconds): "
)

type report struct {
	PayloadGiB     int64     `json:"payload_gib"`
	DatabaseBytes  int64     `json:"database_bytes"`
	ReadySeconds   []float64 `json:"ready_seconds"`
	CloneUsedBytes int64     `json:"clone_used_bytes"`
}

func main() {
	log.SetFlags(0)
	gib := flag.Int64("gib", 0, "expected payload in GiB (1, 10 or 50)")
	flag.Parse()
	if flag.NArg() != 1 || (*gib != 1 && *gib != 10 && *gib != 50) {
		log.Fatal("usage: report -gib SIZE scale.log")
	}
	data, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		log.Fatal(err)
	}
	r, err := summarize(string(data), *gib)
	if err != nil {
		log.Fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
		log.Fatal(err)
	}
}

func parseTimings(raw string) ([]float64, error) {
	var times []float64
	if strings.Contains(raw, "null") || json.Unmarshal([]byte(raw), &times) != nil || len(times) != branches || !slices.IsSorted(times) {
		return nil, fmt.Errorf("expected ten ordered readiness times")
	}
	for _, t := range times {
		if t < 0 || math.Trunc(t) != t {
			return nil, fmt.Errorf("readiness must be a nonnegative whole number of seconds, got %v", t)
		}
	}
	return times, nil
}

func summarize(data string, gib int64) (report, error) {
	r := report{PayloadGiB: gib}
	minBytes := gib << 30
	maxBytes := (gib + gib/4 + 2) << 30 // PVC capacity in tools/m1/seed.sh
	var origin string
	clones := make(map[string]bool)
	probes := make(map[string]bool)
	var admitted, isolated, reclaimed bool
	lines := strings.Split(data, "\n")
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		switch {
		case line == "source_bytes":
			if r.DatabaseBytes != 0 || i+2 >= len(lines) {
				return r, fmt.Errorf("expected one source size")
			}
			size, err := strconv.ParseInt(strings.TrimSpace(lines[i+2]), 10, 64)
			if err != nil || size < minBytes || size > maxBytes {
				return r, fmt.Errorf("source size incompatible with %d GiB payload", gib)
			}
			r.DatabaseBytes = size
		case line == "100 requests, 10 admitted, 90 rejected by quota":
			admitted = true
		case strings.HasPrefix(line, timingPrefix):
			if r.ReadySeconds != nil {
				return r, fmt.Errorf("duplicate readiness measurements")
			}
			times, err := parseTimings(strings.TrimPrefix(line, timingPrefix))
			if err != nil {
				return r, err
			}
			r.ReadySeconds = times
		case strings.HasPrefix(line, "graft/pvc-"):
			fields := strings.Fields(line)
			if len(fields) != 4 || clones[fields[0]] {
				return r, fmt.Errorf("invalid or duplicate clone on line %d", i+1)
			}
			used, usedErr := strconv.ParseInt(fields[1], 10, 64)
			referenced, refErr := strconv.ParseInt(fields[2], 10, 64)
			if usedErr != nil || refErr != nil || used < 0 || used > referenced ||
				referenced < minBytes || referenced > maxBytes {
				return r, fmt.Errorf("invalid ZFS allocation on line %d", i+1)
			}
			if used >= r.DatabaseBytes {
				return r, fmt.Errorf("%s allocated %d bytes for a %d byte database", fields[0], used, r.DatabaseBytes)
			}
			source, snapshot, _ := strings.Cut(fields[3], "@")
			if !strings.HasPrefix(source, "graft/pvc-") || snapshot == "" || source == fields[0] || (origin != "" && fields[3] != origin) {
				return r, fmt.Errorf("inconsistent snapshot origin on line %d", i+1)
			}
			origin = fields[3]
			clones[fields[0]] = true
			r.CloneUsedBytes += used
		case strings.HasPrefix(line, "pod/probe-") && strings.HasSuffix(line, " condition met"):
			if probes[line] {
				return r, fmt.Errorf("duplicate probe on line %d", i+1)
			}
			probes[line] = true
		case line == "All ten TLS queries passed. Cross-namespace probe denied.":
			isolated = true
		case line == "Scale, quota reuse, namespace isolation and cleanup passed":
			reclaimed = true
		}
	}
	if !admitted || !isolated || !reclaimed {
		return r, fmt.Errorf("incomplete scale run: quota=%t, isolation=%t, cleanup=%t", admitted, isolated, reclaimed)
	}
	if r.DatabaseBytes == 0 || r.ReadySeconds == nil || len(clones) != branches || len(probes) != branches {
		return r, fmt.Errorf("missing measurements: %d source bytes, %d timings, %d clones, %d probes", r.DatabaseBytes, len(r.ReadySeconds), len(clones), len(probes))
	}
	return r, nil
}
