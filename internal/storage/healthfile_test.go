package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestReadHealthRoundTrip: what the disk health reader writes parses back
// strictly, and fills in the same health a direct probe reads.
func TestReadHealthRoundTrip(t *testing.T) {
	r, fsys := fullHost(t)
	f, lf := ReadHealth(context.Background(), r, nil, func() time.Time { return testNow })
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseHealthFile(data, testNow)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, data)
	}
	if got.Version != 1 || !got.ReadAt.Equal(testNow) || !got.SmartctlInstalled || got.SmartctlError != "" || len(got.Disks) != 4 {
		t.Fatalf("%+v", got)
	}
	// The reader runs exactly lsblk and smartctl per disk, as Probe does;
	// this host has no physical volume, so no LVM command runs and the LVM
	// report says there are no volume groups.
	want := []string{cmdLsblk, cmdSmart("/dev/sda"), cmdSmart("/dev/sdb"), cmdSmart("/dev/sdc"), cmdSmart("/dev/nvme0n1")}
	if !slices.Equal(r.calls, want) {
		t.Errorf("calls %q", r.calls)
	}
	if lf.Version != 1 || !lf.ReadAt.Equal(testNow) || lf.VGs == nil || len(lf.VGs) != 0 || lf.Error != "" || len(lf.Devices) != 0 {
		t.Errorf("lvm report %+v", lf)
	}

	direct := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	via := probe(context.Background(), r, fsys, Options{
		Hidden: func(string) bool { return true },
		Elsewhere: func(_ context.Context, disks []*Disk) Elsewhere {
			if missing := got.Fill(disks); len(missing) != 0 {
				t.Errorf("missing %v", missing)
			}
			return Elsewhere{}
		},
	}, testNow, time.UTC)
	a, _ := json.Marshal(direct)
	b, _ := json.Marshal(via)
	if string(a) != string(b) {
		t.Errorf("through the report differs from direct:\n%s\n%s", a, b)
	}
}

// TestProbeHiddenDisks is the decision: a disk whose node is visible is
// read here, a hidden one is not run through smartctl at all and goes to
// Elsewhere, whose notes and problems join the report.
func TestProbeHiddenDisks(t *testing.T) {
	r, fsys := fullHost(t)
	var asked []string
	rep := probe(context.Background(), r, fsys, Options{
		Hidden: func(p string) bool { return p == "/dev/sdb" || p == "/dev/nvme0n1" },
		Elsewhere: func(_ context.Context, disks []*Disk) Elsewhere {
			for _, d := range disks {
				asked = append(asked, d.Path)
				d.Health = &Health{Status: "unknown", Error: "Not read: test"}
			}
			return Elsewhere{Notes: []string{"the reader said so"}, Alerts: []Alert{{Key: "storage:smart-reader:stale", Text: "Reader stale."}}}
		},
	}, testNow, time.UTC)
	if !slices.Equal(asked, []string{"/dev/sdb", "/dev/nvme0n1"}) {
		t.Errorf("asked for %q", asked)
	}
	for _, c := range r.calls {
		if c == cmdSmart("/dev/sdb") || c == cmdSmart("/dev/nvme0n1") {
			t.Errorf("ran %q for a hidden disk", c)
		}
	}
	if rep.Disks[0].Health.Status != "ok" || rep.Disks[1].Health.Error != "Not read: test" {
		t.Errorf("disks %+v %+v", rep.Disks[0].Health, rep.Disks[1].Health)
	}
	if e := rep.Sources[1].Error; e != "the reader said so; couldn't read the health of 2 of 4 disks" {
		t.Errorf("smartctl source %q", e)
	}
	if rep.Alerts[0].Key != "storage:smart-reader:stale" || rep.Problems[0] != "Reader stale." {
		t.Errorf("alerts %+v", rep.Alerts)
	}
	// Without Elsewhere nothing is hidden.
	r2, _ := fullHost(t)
	rep = probe(context.Background(), r2, fsys, Options{Hidden: func(string) bool { return true }}, testNow, time.UTC)
	if len(r2.calls) == 0 || rep.Disks[0].Health == nil || rep.Disks[0].Health.Status != "ok" {
		t.Errorf("Hidden alone changed the probe: %+v", rep.Disks[0].Health)
	}
}

func validReport() HealthFile {
	return HealthFile{Version: 1, ReadAt: testNow, SmartctlInstalled: true, Disks: []HealthFileDisk{
		{Name: "sda", Path: "/dev/sda", Serial: "S1", Health: &Health{Status: "ok", TemperatureC: i64(30)}},
		{Name: "sdb", Path: "/dev/sdb", Serial: "S2", Health: &Health{Status: "unknown", Error: "smartctl gave no health verdict for this disk"}},
		{Name: "sdc", Path: "/dev/sdc", Serial: "", Health: nil},
		{Name: "vda", Path: "/dev/vda", Serial: "", Health: &Health{Status: "unsupported"}},
	}}
}

// TestParseHealthFileStrict: anything but a well-formed report of this
// version is refused, with a reason.
func TestParseHealthFileStrict(t *testing.T) {
	good, _ := json.Marshal(validReport())
	if _, err := ParseHealthFile(good, testNow); err != nil {
		t.Fatalf("valid report refused: %v", err)
	}
	edit := func(f func(*HealthFile)) string {
		h := validReport()
		f(&h)
		b, _ := json.Marshal(h)
		return string(b)
	}
	many := validReport()
	for i := range 257 {
		many.Disks = append(many.Disks, HealthFileDisk{Name: fmt.Sprintf("d%d", i), Path: fmt.Sprintf("/dev/d%d", i)})
	}
	manyJSON, _ := json.Marshal(many)
	for name, tc := range map[string]struct{ in, want string }{
		"unknown field":      {strings.Replace(string(good), `"version":1`, `"version":1,"extra":true`, 1), "unknown field"},
		"unknown disk field": {strings.Replace(string(good), `"name":"sda"`, `"name":"sda","model":"x"`, 1), "unknown field"},
		"unknown health key": {strings.Replace(string(good), `"status":"ok"`, `"status":"ok","x":1`, 1), "unknown field"},
		"trailing data":      {string(good) + "{}", "data after"},
		"not JSON":           {"hello", "isn't a valid report"},
		"empty":              {"", "isn't a valid report"},
		"array":              {"[]", "isn't a valid report"},
		"wrong type":         {strings.Replace(string(good), `"version":1`, `"version":"1"`, 1), "isn't a valid report"},
		"version":            {edit(func(h *HealthFile) { h.Version = 2 }), "version 2"},
		"no time":            {edit(func(h *HealthFile) { h.ReadAt = time.Time{} }), "when it was read"},
		"future":             {edit(func(h *HealthFile) { h.ReadAt = testNow.Add(time.Hour) }), "in the future"},
		"bad path":           {edit(func(h *HealthFile) { h.Disks[0].Path = "/dev/sda; rm -rf /" }), "unexpected path"},
		"relative path":      {edit(func(h *HealthFile) { h.Disks[0].Path = "sda" }), "unexpected path"},
		"twice":              {edit(func(h *HealthFile) { h.Disks[1].Path = "/dev/sda" }), "twice"},
		"no name":            {edit(func(h *HealthFile) { h.Disks[0].Name = "" }), "name or serial"},
		"control in serial":  {edit(func(h *HealthFile) { h.Disks[0].Serial = "S\n1" }), "name or serial"},
		"long name":          {edit(func(h *HealthFile) { h.Disks[0].Name = strings.Repeat("a", 256) }), "name or serial"},
		"status":             {edit(func(h *HealthFile) { h.Disks[0].Health.Status = "great" }), "unknown status"},
		"control in error":   {edit(func(h *HealthFile) { h.Disks[1].Health.Error = "a\x1b[31mb" }), "health error"},
		"long error":         {edit(func(h *HealthFile) { h.Disks[1].Health.Error = strings.Repeat("e", 2001) }), "health error"},
		"long note":          {edit(func(h *HealthFile) { h.LsblkError = strings.Repeat("e", 2001) }), "note"},
		"health, no tool":    {edit(func(h *HealthFile) { h.SmartctlInstalled = false }), "isn't installed"},
		"too many disks":     {string(manyJSON), "more than 256 disks"},
		"too large":          {strings.Repeat(" ", MaxHealthFile) + string(good), "larger than"},
	} {
		_, err := ParseHealthFile([]byte(tc.in), testNow)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error with %q", name, err, tc.want)
		}
	}
}

// TestFillOnlyListedDisks: the report can only give health to a disk this
// process listed itself, and only to the same disk (path, name and serial).
func TestFillOnlyListedDisks(t *testing.T) {
	f := validReport()
	f.Disks = append(f.Disks, HealthFileDisk{Name: "sdz", Path: "/dev/sdz", Health: &Health{Status: "failing"}})
	disks := []*Disk{
		{Name: "sda", Path: "/dev/sda", Serial: "S1"},
		{Name: "sdb", Path: "/dev/sdb", Serial: "OTHER"}, // swapped since the report
		{Name: "sdd", Path: "/dev/sdd"},                  // not in the report
		{Name: "sdc", Path: "/dev/sdc"},                  // listed, health not read
	}
	missing := f.Fill(disks)
	if len(missing) != 2 || missing[0].Name != "sdb" || missing[1].Name != "sdd" {
		t.Errorf("missing %+v", missing)
	}
	if disks[0].Health == nil || disks[0].Health.Status != "ok" || disks[1].Health != nil || disks[3].Health != nil {
		t.Errorf("filled %+v %+v %+v", disks[0].Health, disks[1].Health, disks[3].Health)
	}
	// The report's own copy is not shared.
	disks[0].Health.Status = "changed"
	if f.Disks[0].Health.Status != "ok" {
		t.Error("Fill shares the report's Health")
	}
}

// FuzzParseHealthFile: no input panics, and whatever is accepted is a report
// a second parse accepts unchanged.
func FuzzParseHealthFile(f *testing.F) {
	good, _ := json.Marshal(validReport())
	f.Add(good)
	f.Add([]byte(`{"version":1,"readAt":"2025-11-20T12:00:00Z","disks":null}`))
	f.Add([]byte(`{}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		h, err := ParseHealthFile(data, testNow)
		if err != nil {
			return
		}
		again, _ := json.Marshal(h)
		if _, err := ParseHealthFile(again, testNow); err != nil {
			t.Errorf("accepted %q, then refused its own encoding: %v", data, err)
		}
	})
}
