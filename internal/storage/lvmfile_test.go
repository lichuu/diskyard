package storage

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"diskyard/internal/system"
)

func hideSdj1(p string) bool { return p == "/dev/sdj1" }

func lvmCalls(r *fakeRunner) []string {
	var out []string
	for _, c := range r.calls {
		if strings.HasPrefix(c, "vgs") || strings.HasPrefix(c, "pvs") || strings.HasPrefix(c, "lvs") {
			out = append(out, c)
		}
	}
	return out
}

// TestLVMFileRoundTrip: what the reader writes parses back strictly, and a
// probe that cannot see the physical volume gives, through it, the same
// report as a direct read: the same pools, volumes, mount points, disks and
// problems. The reader runs only lsblk and the three fixed LVM commands.
func TestLVMFileRoundTrip(t *testing.T) {
	r, fsys := stackHost(t)
	_, lf := ReadHealth(context.Background(), r, func(string) error { return nil }, func() time.Time { return testNow })
	want := []string{cmdLsblk, cmdLVM("vgs", vgColumns), cmdLVM("pvs", pvColumns), cmdLVM("lvs", lvColumns)}
	if !slices.Equal(r.calls, want) {
		t.Fatalf("calls %q", r.calls)
	}
	data, err := json.Marshal(lf)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseLVMFile(data, testNow)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, data)
	}
	if got.Version != 1 || !got.ReadAt.Equal(testNow) || !slices.Equal(got.Devices, []string{"/dev/sdj1"}) || len(got.VGs) != 1 || got.Note != "" || got.Error != "" {
		t.Fatalf("%+v", got)
	}

	// A thin pool past its threshold, so a problem goes through the file too.
	lvs := strings.Replace(fixture(t, "lvm_lvs.json"), `"data_percent":"62.18"`, `"data_percent":"96.00"`, 1)
	r.results[cmdLVM("lvs", lvColumns)] = system.Result{Stdout: lvs}
	_, lf = ReadHealth(context.Background(), r, nil, func() time.Time { return testNow })
	data, _ = json.Marshal(lf)
	if got, err = ParseLVMFile(data, testNow); err != nil {
		t.Fatal(err)
	}

	direct := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	r.calls = nil
	var asked []string
	via := probe(context.Background(), r, fsys, Options{Hidden: hideSdj1,
		LVM: func(_ context.Context, devs []string) (*LVMFile, string, error) {
			asked = devs
			return &got, "", nil
		}}, testNow, time.UTC)
	if len(lvmCalls(r)) != 0 || !slices.Equal(asked, []string{"/dev/sdj1"}) {
		t.Errorf("ran %q, asked for %q", lvmCalls(r), asked)
	}
	a, _ := json.Marshal(direct)
	b, _ := json.Marshal(via)
	if string(a) != string(b) {
		t.Errorf("through the report differs from direct:\n%s\n%s", a, b)
	}
	if !slices.ContainsFunc(via.Alerts, func(al Alert) bool { return al.Key == "pool:lvm:vg0:data:thin-data-full" }) {
		t.Errorf("alerts %+v", via.Alerts)
	}
}

// TestLVMFileReaderRules: the reader keeps the direct read's rules. A
// physical volume's disk asleep: no LVM command, the asleep note. A
// physical volume its sandbox does not let it open: no LVM command, an
// error naming the device, never a missing physical volume. vgs failing:
// its error, no volume groups.
func TestLVMFileReaderRules(t *testing.T) {
	now := func() time.Time { return testNow }
	r, _ := stackHost(t)
	delete(r.missing, "smartctl")
	r.results[cmdSmart("/dev/sdj")] = system.Result{Stdout: fixture(t, "smartctl_standby.json"), Code: 2}
	_, lf := ReadHealth(context.Background(), r, nil, now)
	if len(lvmCalls(r)) != 0 || lf.VGs != nil || !strings.Contains(lf.Note, "while sdj is asleep") {
		t.Errorf("asleep: ran %q, %+v", lvmCalls(r), lf)
	}

	r, _ = stackHost(t)
	refuse := func(p string) error {
		return &fs.PathError{Op: "open", Path: p, Err: syscall.EPERM}
	}
	_, lf = ReadHealth(context.Background(), r, refuse, now)
	if len(lvmCalls(r)) != 0 || lf.VGs != nil || lf.Error != "diskyard-smart.service can't open /dev/sdj1: operation not permitted" {
		t.Errorf("refused: ran %q, %+v", lvmCalls(r), lf)
	}

	r, _ = stackHost(t)
	r.results[cmdLVM("vgs", vgColumns)] = system.Result{Code: 5, Stderr: "  Unrecognised option --devices\n"}
	_, lf = ReadHealth(context.Background(), r, nil, now)
	if lf.VGs != nil || !strings.Contains(lf.Error, "vgs failed (exit 5)") {
		t.Errorf("vgs failed: %+v", lf)
	}
	data, _ := json.Marshal(lf)
	got, err := ParseLVMFile(data, testNow)
	if err != nil {
		t.Fatal(err)
	}
	r2, fsys := stackHost(t)
	rep := probe(context.Background(), r2, fsys, Options{Hidden: hideSdj1, LVM: func(context.Context, []string) (*LVMFile, string, error) {
		return &got, "", nil
	}}, testNow, time.UTC)
	if s := rep.Sources[7]; !strings.Contains(s.Error, "vgs failed (exit 5)") || slices.ContainsFunc(rep.Pools, func(p Pool) bool { return p.Kind == "lvm" }) {
		t.Errorf("source %+v pools %+v", s, rep.Pools)
	}
}

// TestProbeLVMWithoutAReport: no report to use is said in the lvm source,
// with no pools and no LVM command run here; a report about other physical
// volumes is not used.
func TestProbeLVMWithoutAReport(t *testing.T) {
	cases := []struct {
		name      string
		f         *LVMFile
		note, err string
		wantNote  string
		wantError string
	}{
		{name: "note", note: "LVM isn't shown: diskyard-smart.service hasn't reported.", wantNote: "LVM isn't shown: diskyard-smart.service hasn't reported."},
		{name: "unreadable", err: "couldn't read the LVM report", wantError: "couldn't read the LVM report"},
		{name: "other devices", f: &LVMFile{Version: 1, ReadAt: testNow, Devices: []string{"/dev/sdz1"},
			VGs: []map[string]string{{"vg_name": "vg0"}}, PVs: []map[string]string{}, LVs: []map[string]string{}}, wantNote: lvmChangedNote},
	}
	for _, c := range cases {
		r, fsys := stackHost(t)
		rep := probe(context.Background(), r, fsys, Options{Hidden: hideSdj1, LVM: func(context.Context, []string) (*LVMFile, string, error) {
			var err error
			if c.err != "" {
				err = errors.New(c.err)
			}
			return c.f, c.note, err
		}}, testNow, time.UTC)
		s := rep.Sources[7]
		if s.Name != "lvm" || !s.Available || s.Note != c.wantNote || s.Error != c.wantError {
			t.Errorf("%s: source %+v", c.name, s)
		}
		if len(lvmCalls(r)) != 0 || slices.ContainsFunc(rep.Pools, func(p Pool) bool { return p.Kind == "lvm" }) {
			t.Errorf("%s: ran %q, pools %+v", c.name, lvmCalls(r), rep.Pools)
		}
	}
}

// TestParseLVMFileStrict: the report is input to a root daemon; anything
// out of shape is refused whole.
func TestParseLVMFileStrict(t *testing.T) {
	good := func() map[string]any {
		return map[string]any{"version": 1, "readAt": testNow.Format(time.RFC3339), "devices": []string{"/dev/sdj1"},
			"note": "", "error": "",
			"vgs": []map[string]string{{"vg_name": "vg0", "vg_size": "100"}},
			"pvs": []map[string]string{{"pv_name": "/dev/sdj1", "vg_name": "vg0"}},
			"lvs": []map[string]string{{"vg_name": "vg0", "lv_name": "data", "pool_lv": "[fast_cvol]"}}}
	}
	enc := func(m map[string]any) []byte { b, _ := json.Marshal(m); return b }
	if _, err := ParseLVMFile(enc(good()), testNow); err != nil {
		t.Fatalf("good report refused: %v", err)
	}
	bad := map[string]func(m map[string]any){
		"version":           func(m map[string]any) { m["version"] = 2 },
		"no read time":      func(m map[string]any) { delete(m, "readAt") },
		"future":            func(m map[string]any) { m["readAt"] = testNow.Add(6 * time.Minute).Format(time.RFC3339) },
		"unknown field":     func(m map[string]any) { m["extra"] = true },
		"device path":       func(m map[string]any) { m["devices"] = []string{"/dev/sdj1;rm"} },
		"device twice":      func(m map[string]any) { m["devices"] = []string{"/dev/sdj1", "/dev/sdj1"} },
		"control character": func(m map[string]any) { m["vgs"] = []map[string]string{{"vg_name": "vg0", "vg_attr": "wz\x1b"}} },
		"long note":         func(m map[string]any) { m["note"] = strings.Repeat("x", 2001) },
		"unknown column":    func(m map[string]any) { m["pvs"] = []map[string]string{{"pv_name": "/dev/sdj1", "lv_name": "x"}} },
		"vg name":           func(m map[string]any) { m["vgs"] = []map[string]string{{"vg_name": "-vg0"}} },
		"lv name":           func(m map[string]any) { m["lvs"] = []map[string]string{{"vg_name": "vg0", "lv_name": "a/b"}} },
		"no groups, no why": func(m map[string]any) { m["vgs"], m["pvs"], m["lvs"] = nil, nil, nil },
		"volumes, no groups": func(m map[string]any) {
			m["vgs"], m["note"] = nil, "LVM isn't read while sdj is asleep."
		},
		"too many rows": func(m map[string]any) {
			rows := make([]map[string]string, maxLVMRows+1)
			for i := range rows {
				rows[i] = map[string]string{}
			}
			m["lvs"] = rows
		},
	}
	for name, change := range bad {
		m := good()
		change(m)
		if _, err := ParseLVMFile(enc(m), testNow); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ParseLVMFile(append(enc(good()), []byte(" {}")...), testNow); err == nil {
		t.Error("data after the report accepted")
	}
	if _, err := ParseLVMFile(make([]byte, MaxLVMFile+1), testNow); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("too large: %v", err)
	}
	// A report that read nothing says why, and may then hold no rows.
	m := good()
	m["vgs"], m["pvs"], m["lvs"], m["note"] = nil, nil, nil, "LVM isn't read while sdj is asleep."
	if _, err := ParseLVMFile(enc(m), testNow); err != nil {
		t.Errorf("asleep report refused: %v", err)
	}
}
