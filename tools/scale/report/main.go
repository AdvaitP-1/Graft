// Command report checks a captured scale lab run and summarizes its measurements.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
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
	file, err := os.Open(flag.Arg(0))
	if err != nil {
		log.Fatal(err)
	}
	defer file.Close()
	r, err := summarize(file, *gib)
	if err != nil {
		log.Fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
		log.Fatal(err)
	}
}

func parseClone(line string, minBytes, maxBytes, sourceBytes int64) (name, origin string, used int64, err error) {
	fields := strings.Fields(line)
	if len(fields) != 4 {
		return "", "", 0, fmt.Errorf("expected four ZFS fields")
	}
	used, usedErr := strconv.ParseInt(fields[1], 10, 64)
	referenced, refErr := strconv.ParseInt(fields[2], 10, 64)
	if usedErr != nil || refErr != nil || used < 0 || used > referenced || referenced < minBytes || referenced > maxBytes {
		return "", "", 0, fmt.Errorf("invalid ZFS allocation")
	}
	if used >= sourceBytes {
		return "", "", 0, fmt.Errorf("%s allocated %d bytes for a %d byte database", fields[0], used, sourceBytes)
	}
	source, snapshot, _ := strings.Cut(fields[3], "@")
	if !strings.HasPrefix(source, "graft/pvc-") || snapshot == "" || source == fields[0] {
		return "", "", 0, fmt.Errorf("invalid snapshot origin")
	}
	return fields[0], fields[3], used, nil
}

type scaleRun struct {
	report
	minBytes, maxBytes            int64
	sizeLine                      int
	origin                        string
	clones, probes                map[string]bool
	admitted, isolated, reclaimed bool
}

func summarize(input io.Reader, gib int64) (report, error) {
	run := scaleRun{
		report:   report{PayloadGiB: gib},
		minBytes: gib << 30,
		maxBytes: (gib + gib/4 + 2) << 30, // PVC capacity in tools/m1/seed.sh
		clones:   make(map[string]bool),
		probes:   make(map[string]bool),
	}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(nil, 1024*1024)
	for number := 1; scanner.Scan(); number++ {
		if err := run.record(number, strings.TrimSpace(scanner.Text())); err != nil {
			return run.report, err
		}
	}
	if err := scanner.Err(); err != nil {
		return run.report, fmt.Errorf("read scale log: %w", err)
	}
	return run.report, run.validate()
}

func (r *scaleRun) record(number int, line string) error {
	switch {
	case number == r.sizeLine:
		return r.recordSize(line)
	case line == "source_bytes":
		if r.sizeLine != 0 {
			return fmt.Errorf("expected one source size")
		}
		r.sizeLine = number + 2
	case line == "100 requests, 10 admitted, 90 rejected by quota":
		r.admitted = true
	case strings.HasPrefix(line, timingPrefix):
		return r.recordTimings(strings.TrimPrefix(line, timingPrefix))
	case strings.HasPrefix(line, "graft/pvc-"):
		return r.recordClone(number, line)
	case strings.HasPrefix(line, "pod/probe-") && strings.HasSuffix(line, " condition met"):
		return r.recordProbe(number, line)
	case line == "All ten TLS queries passed. Cross-namespace probe denied.":
		r.isolated = true
	case line == "Scale, quota reuse, namespace isolation and cleanup passed":
		r.reclaimed = true
	}
	return nil
}

func (r *scaleRun) recordSize(line string) error {
	size, err := strconv.ParseInt(line, 10, 64)
	if err != nil || size < r.minBytes || size > r.maxBytes {
		return fmt.Errorf("source size incompatible with %d GiB payload", r.PayloadGiB)
	}
	r.DatabaseBytes = size
	return nil
}

func (r *scaleRun) recordTimings(raw string) error {
	if r.ReadySeconds != nil {
		return fmt.Errorf("duplicate readiness measurements")
	}
	var times []float64
	if strings.Contains(raw, "null") || json.Unmarshal([]byte(raw), &times) != nil || len(times) != branches || !slices.IsSorted(times) {
		return fmt.Errorf("expected ten ordered readiness times")
	}
	for _, t := range times {
		if t < 0 || math.Trunc(t) != t {
			return fmt.Errorf("readiness must be a nonnegative whole number of seconds, got %v", t)
		}
	}
	r.ReadySeconds = times
	return nil
}

func (r *scaleRun) recordClone(number int, line string) error {
	name, parent, used, err := parseClone(line, r.minBytes, r.maxBytes, r.DatabaseBytes)
	if err != nil {
		return fmt.Errorf("line %d: %w", number, err)
	}
	if len(r.clones) >= branches || r.clones[name] || (r.origin != "" && parent != r.origin) {
		return fmt.Errorf("unexpected clone on line %d", number)
	}
	r.origin = parent
	r.clones[name] = true
	r.CloneUsedBytes += used
	return nil
}

func (r *scaleRun) recordProbe(number int, line string) error {
	if len(r.probes) >= branches || r.probes[line] {
		return fmt.Errorf("unexpected probe on line %d", number)
	}
	r.probes[line] = true
	return nil
}

func (r *scaleRun) validate() error {
	if !r.admitted || !r.isolated || !r.reclaimed {
		return fmt.Errorf("incomplete scale run: quota=%t, isolation=%t, cleanup=%t", r.admitted, r.isolated, r.reclaimed)
	}
	if r.DatabaseBytes == 0 || r.ReadySeconds == nil || len(r.clones) != branches || len(r.probes) != branches {
		return fmt.Errorf("missing measurements: %d source bytes, %d timings, %d clones, %d probes", r.DatabaseBytes, len(r.ReadySeconds), len(r.clones), len(r.probes))
	}
	return nil
}
