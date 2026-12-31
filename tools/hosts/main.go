// Command hosts checks a Longhorn recovery trial against operator supplied evidence.
package main

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

type host struct {
	Node, UID, PhysicalID, DiskID, DeviceID string
}

type inventory struct {
	Source, Kubernetes, CNI, Longhorn string
	Control, Writer, Standby          host
}

type fence struct {
	Node, UID, PhysicalID, PowerState, Source string
	ObservedAt                                time.Time
}

type identity struct {
	BranchUID, ClientUID, ClaimUID, PVUID, Handle, VolumeUID string
}

type checkpoint struct {
	Context, Branch, Phase string
	ObservedAt             time.Time
	Inventory              inventory
	Fence                  *fence
	Identity               identity
	WriterUID, WriterNode  string
	Transfers              []int64
}

type options struct {
	context, branch, inventory, previous, fence, ack, rows string
}

func main() {
	var o options
	flag.StringVar(&o.context, "context", "", "dedicated kubectl context")
	flag.StringVar(&o.branch, "branch", "", "branch in graft-preview")
	flag.StringVar(&o.inventory, "inventory", "", "physical inventory JSON for preflight")
	flag.StringVar(&o.previous, "previous", "", "prior checkpoint JSON for recovery")
	flag.StringVar(&o.fence, "fence", "", "independent power-off record JSON for degraded check")
	flag.StringVar(&o.ack, "ack", "", "external committed transfer ledger CSV")
	flag.StringVar(&o.rows, "rows", "", "fresh SQL readback CSV")
	flag.Parse()
	log.SetFlags(0)
	if flag.NArg() != 0 {
		log.Fatal("unexpected positional arguments")
	}
	result, err := o.check()
	if err != nil {
		log.Fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		log.Fatal(err)
	}
}

func (o options) check() (checkpoint, error) {
	if o.context == "" || len(validation.IsDNS1123Subdomain(o.branch)) != 0 {
		return checkpoint{}, errors.New("supply -context and -branch")
	}
	c := cluster(o.context)
	nodes, err := c.nodes()
	if err != nil {
		return checkpoint{}, err
	}
	prior, err := o.prior()
	if err != nil {
		return checkpoint{}, err
	}
	var power *fence
	if o.fence != "" {
		power = new(fence)
		if err := load(o.fence, power); err != nil {
			return checkpoint{}, err
		}
	}
	next, err := prior.advance(power, time.Now().UTC())
	if err != nil {
		return checkpoint{}, err
	}
	next.Context, next.Branch = o.context, o.branch
	if err := next.checkNodes(nodes); err != nil {
		return checkpoint{}, err
	}
	if err := c.observe(&next, prior); err != nil {
		return checkpoint{}, err
	}
	next.Transfers, err = ledger(o.ack, o.rows, prior.Transfers, next.Phase)
	return next, err
}

func (o options) prior() (checkpoint, error) {
	if (o.inventory == "") == (o.previous == "") {
		return checkpoint{}, errors.New("supply -inventory for preflight or -previous for recovery")
	}
	var prior checkpoint
	if o.previous != "" {
		if err := load(o.previous, &prior); err != nil {
			return checkpoint{}, err
		}
		if prior.Context != o.context || prior.Branch != o.branch || prior.Phase == "" {
			return checkpoint{}, errors.New("previous checkpoint is for a different trial or is incomplete")
		}
	} else if err := load(o.inventory, &prior.Inventory); err != nil {
		return checkpoint{}, err
	}
	return prior, nil
}

func load(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("%s: expected one JSON document", path)
	}
	return nil
}

func (p checkpoint) validatePrior(now time.Time) error {
	if p.Phase == "" {
		return nil
	}
	if p.ObservedAt.IsZero() || !now.After(p.ObservedAt) || len(p.Transfers) == 0 || len(p.Transfers)%2 != 0 || strings.TrimSpace(p.WriterUID) == "" {
		return errors.New("incomplete prior checkpoint")
	}
	if p.WriterNode != p.expectedWriter().Node || (p.Phase == "healthy" && p.Fence != nil) {
		return errors.New("inconsistent prior placement or fencing evidence")
	}
	return nil
}

func (p checkpoint) advance(power *fence, now time.Time) (checkpoint, error) {
	if err := p.validatePrior(now); err != nil {
		return checkpoint{}, err
	}
	if p.Phase != "healthy" && power != nil {
		return checkpoint{}, errors.New("power-off evidence is only accepted at the degraded checkpoint")
	}
	n := p
	n.ObservedAt = now
	switch p.Phase {
	case "":
		n.Phase = "healthy"
	case "healthy":
		if !power.confirmedAfter(p, now) {
			return checkpoint{}, errors.New("need independent power-off evidence for one worker after preflight")
		}
		n.Phase, n.Fence = "degraded", power
	case "degraded":
		if p.Fence == nil || !p.Fence.matches(p.Inventory) || p.Fence.ObservedAt.After(p.ObservedAt) {
			return checkpoint{}, errors.New("missing prior outage evidence")
		}
		n.Phase = "rebuilt"
	default:
		return checkpoint{}, errors.New("expected a healthy or degraded checkpoint")
	}
	return n, nil
}

func (p checkpoint) expectedWriter() host {
	if p.Fence != nil && p.Fence.Node == p.Inventory.Writer.Node {
		return p.Inventory.Standby
	}
	return p.Inventory.Writer
}

func (f *fence) confirmedAfter(p checkpoint, now time.Time) bool {
	return f != nil && f.matches(p.Inventory) && f.ObservedAt.After(p.ObservedAt) && !f.ObservedAt.After(now)
}

func (f fence) matches(i inventory) bool {
	if f.PowerState != "off" || strings.TrimSpace(f.Source) == "" || f.ObservedAt.IsZero() {
		return false
	}
	for _, h := range []host{i.Writer, i.Standby} {
		if f.Node == h.Node && f.UID == h.UID && f.PhysicalID == h.PhysicalID {
			return true
		}
	}
	return false
}

func readLedger(f *os.File) ([]int64, error) {
	r := csv.NewReader(f)
	r.FieldsPerRecord = 2
	records, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	var transfers []int64
	for i, pair := range records {
		delta, err := strconv.ParseInt(pair[1], 10, 32)
		if pair[0] != strconv.Itoa(i+1) || err != nil || delta == 0 {
			return nil, fmt.Errorf("invalid transfer ledger at row %d", i+1)
		}
		transfers = append(transfers, delta)
	}
	if len(transfers) == 0 || len(transfers)%2 != 0 {
		return nil, errors.New("expected at least one complete transfer")
	}
	for i := 0; i < len(transfers); i += 2 {
		if transfers[i]+transfers[i+1] != 0 {
			return nil, fmt.Errorf("unbalanced transfer at row %d", i+1)
		}
	}
	return transfers, nil
}

func ledger(ack, rows string, previous []int64, phase string) ([]int64, error) {
	if ack == "" || rows == "" {
		return nil, errors.New("supply both -ack and -rows")
	}
	committed, err := os.Open(ack)
	if err != nil {
		return nil, err
	}
	defer committed.Close()
	readback, err := os.Open(rows)
	if err != nil {
		return nil, err
	}
	defer readback.Close()
	a, err := committed.Stat()
	if err != nil {
		return nil, err
	}
	b, err := readback.Stat()
	if err != nil {
		return nil, err
	}
	if os.SameFile(a, b) {
		return nil, errors.New("supply independent ledger and SQL readback files")
	}
	expected, err := readLedger(committed)
	if err != nil {
		return nil, err
	}
	actual, err := readLedger(readback)
	if err != nil {
		return nil, err
	}
	return verifyTransfers(actual, expected, previous, phase)
}

func verifyTransfers(actual, expected, previous []int64, phase string) ([]int64, error) {
	if !slices.Equal(actual, expected) || len(previous) > len(actual) || !slices.Equal(previous, actual[:len(previous)]) {
		return nil, errors.New("readback must match the independent ledger and preserve all prior transfers")
	}
	if phase == "degraded" && len(actual) == len(previous) {
		return nil, errors.New("no new acknowledged transfers since preflight")
	}
	return actual, nil
}
