package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, path, value string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func save(t *testing.T, path string, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return write(t, path, string(b))
}

func testInventory() inventory {
	return inventory{
		Source: "asset register", Kubernetes: "1.36", CNI: "flannel test", Longhorn: "1.13.1",
		Control: host{Node: "c", UID: "c0", PhysicalID: "c1"},
		Writer:  host{"a", "a0", "a1", "a2", "a3"},
		Standby: host{"b", "b0", "b1", "b2", "b3"},
	}
}

func TestCheckpoints(t *testing.T) {
	for _, target := range []host{testInventory().Writer, testInventory().Standby} {
		t.Run(target.Node, func(t *testing.T) {
			dir := t.TempDir()
			o, install := lab(t, dir)
			healthy, err := o.check()
			if err != nil || healthy.Phase != "healthy" {
				t.Fatalf("healthy: %v", err)
			}
			healthy.ObservedAt = time.Now().Add(-time.Minute)
			o.inventory = ""
			o.previous = save(t, filepath.Join(dir, "healthy"), healthy)
			if _, err = o.check(); err == nil {
				t.Fatal("accepted missing fence")
			}
			power := fence{target.Node, target.UID, target.PhysicalID, "off", "BMC log", time.Now().Add(-time.Second)}
			o.fence = save(t, filepath.Join(dir, "power"), power)
			if _, err = o.check(); err == nil {
				t.Fatal("accepted live node")
			}
			writer := "a"
			if target.Node == "a" {
				writer = "b"
			}
			install(writer, target.Node)
			if _, err = o.check(); err == nil {
				t.Fatal("accepted no new writes")
			}
			for _, path := range []string{o.ack, o.rows} {
				write(t, path, "1,-5\n2,5\n3,7\n4,-7\n")
			}
			degraded, err := o.check()
			if err != nil || degraded.Phase != "degraded" {
				t.Fatalf("degraded: %v", err)
			}
			o.fence = ""
			o.previous = save(t, filepath.Join(dir, "degraded"), degraded)
			install(writer, "")
			rebuilt, err := o.check()
			if err != nil || rebuilt.Phase != "rebuilt" {
				t.Fatalf("rebuilt: %v", err)
			}
			if rebuilt.Identity != healthy.Identity || rebuilt.WriterNode != writer || rebuilt.WriterUID != degraded.WriterUID {
				t.Fatal("identity mismatch")
			}
			write(t, filepath.Join(dir, "pvc-graft-br"), `{"metadata":{"uid":"new"},"spec":{"volumeName":"pv1"},"status":{"phase":"Bound"}}`)
			if _, err = o.check(); err == nil {
				t.Fatal("accepted a replacement PVC")
			}
		})
	}
}

func TestInvalidEvidence(t *testing.T) {
	dir := t.TempDir()
	o, _ := lab(t, dir)
	for _, change := range []func(*inventory){
		func(i *inventory) { i.Standby.PhysicalID = i.Writer.PhysicalID },
		func(i *inventory) { i.Standby.PhysicalID = " " + i.Writer.PhysicalID },
		func(i *inventory) { i.Writer.DeviceID = i.Standby.DeviceID },
		func(i *inventory) { i.Standby.DeviceID = "  " },
		func(i *inventory) { i.Standby.DiskID = "other" },
	} {
		i := testInventory()
		change(&i)
		save(t, o.inventory, i)
		if _, err := o.check(); err == nil {
			t.Fatalf("accepted invalid inventory %+v", i)
		}
	}
	write(t, filepath.Join(dir, "nodes"), `{"items":[{},{}]}`)
	if _, err := o.check(); err == nil || !strings.Contains(err.Error(), "three independent hosts") {
		t.Fatalf("two node preflight: %v", err)
	}

	now := time.Now()
	p := checkpoint{Phase: "healthy", Inventory: testInventory(), ObservedAt: now.Add(-time.Minute), WriterUID: "pod-a", WriterNode: "a", Transfers: []int64{1, -1}}
	valid := fence{"a", "a0", "a1", "off", "power log", now}
	if _, err := p.advance(&valid, now); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*checkpoint){
		func(p *checkpoint) { p.Fence = &valid },
		func(p *checkpoint) { p.ObservedAt = time.Time{} },
		func(p *checkpoint) { p.Transfers = nil },
		func(p *checkpoint) { p.Transfers = []int64{1} },
		func(p *checkpoint) { p.WriterUID = "" },
		func(p *checkpoint) { p.WriterNode = "b" },
	} {
		bad := p
		change(&bad)
		if _, err := bad.advance(&valid, now); err == nil {
			t.Fatalf("accepted invalid prior checkpoint %+v", bad)
		}
	}
	for _, change := range []func(*fence){
		func(f *fence) { f.Source = "" },
		func(f *fence) { f.Node = "c" },
		func(f *fence) { f.UID = "other" },
		func(f *fence) { f.PhysicalID = "b1" },
		func(f *fence) { f.PowerState = "unknown" },
		func(f *fence) { f.ObservedAt = p.ObservedAt },
		func(f *fence) { f.ObservedAt = now.Add(time.Hour) },
	} {
		f := valid
		change(&f)
		if _, err := p.advance(&f, now); err == nil {
			t.Fatalf("accepted invalid fence %+v", f)
		}
	}
}

func TestRejectBadLedger(t *testing.T) {
	dir := t.TempDir()
	ack := write(t, filepath.Join(dir, "ack"), "1,3\n2,-3\n")
	rows := filepath.Join(dir, "rows")
	for _, bad := range []string{"", "1,3\n", "1,3\n2,-2\n", "1,3\n1,-3\n", "1,6\n2,-6\n", "1,0\n2,0\n"} {
		write(t, rows, bad)
		if _, err := ledger(ack, rows, nil, "healthy"); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	write(t, rows, "1,3\n2,-3\n")
	if _, err := ledger(ack, rows, []int64{5, -5}, "rebuilt"); err == nil {
		t.Fatal("accepted modified history")
	}
	if _, err := ledger(ack, ack, nil, "healthy"); err == nil {
		t.Fatal("compared ledger to itself")
	}
}

func TestRejectDuplicateResources(t *testing.T) {
	dir := t.TempDir()
	o, install := lab(t, dir)
	for _, tc := range []struct {
		file, reason string
		change       func(*state) any
	}{
		{"pods", "one ready consumer", func(s *state) any {
			s.pods.Items = append(s.pods.Items, s.pods.Items[0])
			return s.pods
		}},
		{"volumeattachments.storage.k8s.io", "one volume attachment", func(s *state) any {
			s.attachments.Items = append(s.attachments.Items, s.attachments.Items[0])
			return s.attachments
		}},
		{"replicas.longhorn.io", "unexpected running replica", func(s *state) any {
			s.replicas.Items = append(s.replicas.Items, s.replicas.Items[0])
			return s.replicas
		}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			install("a", "")
			_, s := placement("a", "")
			save(t, filepath.Join(dir, tc.file), tc.change(&s))
			if _, err := o.check(); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("duplicate %s: %v", tc.file, err)
			}
		})
	}
}

func TestRebuildRequiresOriginalFence(t *testing.T) {
	now := time.Now()
	p := checkpoint{
		Phase: "degraded", Inventory: testInventory(), ObservedAt: now,
		WriterNode: "a", WriterUID: "pod-a", Transfers: []int64{5, -5},
	}
	f := fence{"b", "b0", "b1", "off", "power log", now}
	recovery := now.Add(time.Minute)
	if _, err := p.advance(&f, recovery); err == nil {
		t.Fatal("accepted new outage evidence at recovery")
	}
	if _, err := p.advance(nil, recovery); err == nil {
		t.Fatal("accepted a missing prior fence")
	}
	p.Fence = &f
	if _, err := p.advance(nil, recovery); err != nil {
		t.Fatal(err)
	}
	f.ObservedAt = now.Add(time.Second)
	if _, err := p.advance(nil, recovery); err == nil {
		t.Fatal("accepted evidence collected after the degraded checkpoint")
	}
}
