package storage

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"diskyard/internal/system"
)

func i64(v int64) *int64 { return &v }

func TestParseLsblk(t *testing.T) {
	for _, file := range []string{"lsblk.json", "lsblk_strings.json"} {
		t.Run(file, func(t *testing.T) {
			disks, err := parseLsblk(fixture(t, file))
			if err != nil {
				t.Fatal(err)
			}
			byName := map[string]Disk{}
			for _, d := range disks {
				byName[d.Name] = d
			}
			for _, skipped := range []string{"loop0", "sr0", "zd0", "zram0"} {
				if _, ok := byName[skipped]; ok {
					t.Errorf("%s should be skipped", skipped)
				}
			}
			sda := byName["sda"]
			if sda.Path != "/dev/sda" || *sda.SizeBytes != 4000787030016 || sda.Model != "WDC WD40EFRX-68N32N0" ||
				sda.Serial != "WD-TEST0000001" || sda.Rotational == nil || !*sda.Rotational || sda.Transport != "sata" {
				t.Errorf("sda = %+v", sda)
			}
			nvme := byName["nvme0n1"]
			if nvme.Model != "Samsung SSD 980 PRO 1TB" || nvme.Rotational == nil || *nvme.Rotational || nvme.Transport != "nvme" {
				t.Errorf("nvme0n1 = %+v", nvme)
			}
		})
	}
}

func TestParseLsblkBad(t *testing.T) {
	for _, in := range []string{"", "null", "{}", `{"blockdevices": 3}`, `{"blockdevices": [`, "lsblk: unknown column"} {
		if _, err := parseLsblk(in); err == nil {
			t.Errorf("parseLsblk(%q) should fail", in)
		}
	}
	disks, err := parseLsblk(`{"blockdevices":[{"name":"sda","type":"disk","size":"x","rota":null,"model":7}]}`)
	if err != nil || len(disks) != 1 || disks[0].SizeBytes != nil || disks[0].Rotational != nil || disks[0].Path != "/dev/sda" || disks[0].Model != "7" {
		t.Errorf("odd values: %+v, %v", disks, err)
	}
}

func TestParseSmart(t *testing.T) {
	tests := []struct {
		name string
		file string
		code int
		want Health
	}{
		{"sata ok", "smartctl_sata_ok.json", 0, Health{Status: "ok", TemperatureC: i64(34), PowerOnHours: i64(31234), ReallocatedSectors: i64(0), PendingSectors: i64(0)}},
		{"sata failing", "smartctl_sata_failing.json", 24, Health{Status: "failing", TemperatureC: i64(39), PowerOnHours: i64(45810), ReallocatedSectors: i64(1832), PendingSectors: i64(24)}},
		{"nvme", "smartctl_nvme.json", 0, Health{Status: "ok", TemperatureC: i64(41), PowerOnHours: i64(8123), PercentageUsed: i64(3), MediaErrors: i64(0)}},
		{"asleep", "smartctl_standby.json", 2, Health{Status: "asleep"}},
		{"permission", "smartctl_permission.json", 2, Health{Status: "unknown", Error: "smartctl could not open the disk: Smartctl open device: /dev/sda failed: Permission denied"}},
		// Bit 5 (an attribute was below threshold in the past) and bit 6 (the
		// error log has entries) do not make a passing disk failing.
		{"ok with history bits", "smartctl_sata_ok.json", 32 | 64, Health{Status: "ok", TemperatureC: i64(34), PowerOnHours: i64(31234), ReallocatedSectors: i64(0), PendingSectors: i64(0)}},
		// Bit 2 alone (some command failed) keeps what was read.
		{"command failed bit", "smartctl_nvme.json", 4, Health{Status: "ok", TemperatureC: i64(41), PowerOnHours: i64(8123), PercentageUsed: i64(3), MediaErrors: i64(0)}},
		// The exit status says failing even if the JSON were to disagree.
		{"failing by exit status", "smartctl_sata_ok.json", 8, Health{Status: "failing", TemperatureC: i64(34), PowerOnHours: i64(31234), ReallocatedSectors: i64(0), PendingSectors: i64(0)}},
		// A device without SMART (QEMU's SCSI disk): a definite answer, and
		// its temperature of 0 is dropped. Bit 2 (a command failed) does not
		// change it.
		{"scsi without SMART", "smartctl_scsi_no_smart.json", 0, Health{Status: "unsupported"}},
		{"scsi without SMART, bit 2", "smartctl_scsi_no_smart.json", 4, Health{Status: "unsupported"}},
		{"ata without SMART", "smartctl_ata_no_smart.json", 4, Health{Status: "unsupported"}},
		// SMART present but switched off is not "no SMART".
		{"sata SMART disabled", "smartctl_sata_disabled.json", 4, Health{Status: "unknown", Error: "smartctl gave no health verdict for this disk: SMART Disabled. Use option -s with argument 'on' to enable it.; A mandatory SMART command failed: exiting. To continue, add one or more '-T permissive' options."}},
		// The same "lacks SMART" answer behind a failed open, bad arguments
		// or a failing verdict does not count.
		{"no SMART but open failed", "smartctl_scsi_no_smart.json", 2, Health{Status: "unknown", Error: "smartctl could not open the disk"}},
		{"no SMART but bad arguments", "smartctl_scsi_no_smart.json", 1, Health{Status: "unknown", Error: "smartctl could not read this disk"}},
		{"no SMART but failing bits", "smartctl_scsi_no_smart.json", 8, Health{Status: "failing", TemperatureC: i64(0)}},
		// A virtio disk smartctl cannot classify: parseSmart alone does not
		// know the disk, so it stays unknown here (see TestDiskHealth).
		{"virtio, no disk known", "smartctl_virtio.json", 1, Health{Status: "unknown", Error: "smartctl could not read this disk: /dev/vda: Unable to detect device type"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseSmart(fixture(t, tt.file), "", tt.code)
			if !reflect.DeepEqual(got, tt.want) {
				a, _ := json.Marshal(got)
				b, _ := json.Marshal(tt.want)
				t.Errorf("got  %s\nwant %s", a, b)
			}
		})
	}
}

func TestParseSmartEdgeCases(t *testing.T) {
	// smartmontools 6 does not know --json and exits 1.
	h := parseSmart("", "=======> UNRECOGNIZED OPTION: json=c\n", 1)
	if h.Status != "unknown" || !strings.Contains(h.Error, "7.0 or later") {
		t.Errorf("old smartctl: %+v", h)
	}
	// Bit 0 with a message is smartctl failing to reach one disk, not an
	// old smartctl. A USB adapter it has no way through is no failed read:
	// the JSON is what smartctl 7.4 prints for a device it cannot reach
	// (its messages and exit status, as for /dev/null), with the message
	// of a real host's adapter.
	h = parseSmart(fixture(t, "smartctl_usb_unknown_bridge.json"), "", 1)
	if h.Status != "unsupported" || h.Error != "" || !strings.Contains(h.Note, "does not pass SMART on to smartctl (Unknown USB bridge [0x3346:0x1009 (0x510)])") {
		t.Errorf("USB bridge: %+v", h)
	}
	if p := diskProblems(Disk{Name: "sdi", Transport: "usb", Health: &h}); len(p) != 0 {
		t.Errorf("USB bridge problems: %q", p)
	}
	h = parseSmart(`{"smartctl":{"exit_status":1,"messages":[{"string":"/dev/sdj: Unsupported USB bridge [0x152d:0x2329 (0x100)]","severity":"error"}]}}`, "", 1)
	if h.Status != "unsupported" || !strings.Contains(h.Note, "Unsupported USB bridge [0x152d:0x2329 (0x100)]") {
		t.Errorf("unsupported USB bridge: %+v", h)
	}
	// One smartctl could reach if told how, or a real failure, stays unknown.
	h = parseSmart(`{"smartctl":{"exit_status":1,"messages":[{"string":"/dev/sdk: USB bridge [0x0bc2:0x2312 (0x100)] type is ambiguous: 'sat' or 'usbcypress'","severity":"error"}]}}`, "", 1)
	if h.Status != "unknown" || h.Note != "" || !strings.Contains(h.Error, "type is ambiguous") {
		t.Errorf("ambiguous USB bridge: %+v", h)
	}
	h = parseSmart(`{"smartctl":{"exit_status":2,"messages":[{"string":"Smartctl open device: /dev/sdi failed: No such device","severity":"error"}]}}`, "", 2)
	if h.Status != "unknown" || h.Note != "" {
		t.Errorf("USB disk that went away: %+v", h)
	}
	h = parseSmart(`{"smartctl":{"exit_status":1}}`, "", 1)
	if h.Error != "smartctl could not read this disk" {
		t.Errorf("bit 0 with JSON and no message: %+v", h)
	}
	// Bit 1 without a sleep message is an open failure, not sleep.
	h = parseSmart(`{"smartctl":{"exit_status":2}}`, "", 2)
	if h.Status != "unknown" {
		t.Errorf("open failure: %+v", h)
	}
	// A sleep message without bit 1 is not trusted either.
	h = parseSmart(`{"smartctl":{"messages":[{"string":"Device is in STANDBY mode, exit(2)"}]},"smart_status":{"passed":true}}`, "", 0)
	if h.Status != "ok" {
		t.Errorf("sleep message with exit 0: %+v", h)
	}
	// Sleep reported in plain text (as if JSON were ignored).
	h = parseSmart("Device is in SLEEP mode, exit(2)\n", "", 2)
	if h.Status != "asleep" {
		t.Errorf("plain text sleep: %+v", h)
	}
	// No verdict: a disk without SMART.
	h = parseSmart(`{"smartctl":{"messages":[{"string":"SMART support is: Unavailable - device lacks SMART capability.","severity":"information"}]}}`, "", 4)
	if h.Status != "unknown" || !strings.Contains(h.Error, "lacks SMART") {
		t.Errorf("no SMART: %+v", h)
	}
	// Not JSON.
	h = parseSmart("garbage", "", 0)
	if h.Status != "unknown" || h.Error == "" {
		t.Errorf("garbage: %+v", h)
	}
	// NVMe that is wearing out and has media errors, as smartctl reports a
	// critical warning: passed false.
	h = parseSmart(`{"smart_status":{"passed":false,"nvme":{"value":4}},"nvme_smart_health_information_log":{"critical_warning":4,"percentage_used":104,"media_errors":17,"temperature":50,"power_on_hours":40000}}`, "", 8)
	want := Health{Status: "failing", TemperatureC: i64(50), PowerOnHours: i64(40000), PercentageUsed: i64(104), MediaErrors: i64(17)}
	if !reflect.DeepEqual(h, want) {
		t.Errorf("worn NVMe: %+v", h)
	}
	probs := diskProblems(Disk{Name: "nvme0n1", Health: &h})
	if len(probs) != 3 {
		t.Errorf("worn NVMe problems: %q", probs)
	}
	// SCSI disks report a grown defect list instead of attribute 5.
	h = parseSmart(`{"smart_status":{"passed":true},"scsi_grown_defect_list":3,"temperature":{"current":30},"power_on_time":{"hours":100}}`, "", 0)
	if h.Status != "ok" || h.ReallocatedSectors == nil || *h.ReallocatedSectors != 3 {
		t.Errorf("SCSI: %+v", h)
	}
}

func TestDiskProblemsNone(t *testing.T) {
	for _, h := range []*Health{nil, {Status: "ok", ReallocatedSectors: i64(0), PendingSectors: i64(0)}, {Status: "asleep"}, {Status: "unknown", Error: "x"}} {
		if p := diskProblems(Disk{Name: "sda", Health: h}); len(p) != 0 {
			t.Errorf("health %+v gave problems %q", h, p)
		}
	}
	p := diskProblems(Disk{Name: "sda", Health: &Health{Status: "ok", PendingSectors: i64(1)}})
	if len(p) != 1 || !strings.Contains(p[0], "1 sector it could not read") || !strings.HasPrefix(p[0], "Disk sda has") {
		t.Errorf("one pending sector: %q", p)
	}
}

func TestProbeUSBBridgeIsNotAFault(t *testing.T) {
	r := &fakeRunner{missing: map[string]bool{"zpool": true}, results: map[string]system.Result{
		cmdLsblk:             {Stdout: `{"blockdevices":[{"name":"sdi","path":"/dev/sdi","type":"disk","tran":"usb","rota":false}]}`},
		cmdSmart("/dev/sdi"): {Code: 1, Stdout: `{"smartctl":{"exit_status":1,"messages":[{"string":"/dev/sdi: Unknown USB bridge [0x3346:0x1009 (0x510)]","severity":"error"}]}}`},
	}}
	rep := probe(context.Background(), r, MapFS{}, Options{}, testNow, time.UTC)
	if len(rep.Problems) != 0 {
		t.Errorf("problems: %q", rep.Problems)
	}
	if rep.Sources[1].Name != "smartctl" || rep.Sources[1].Error != "" {
		t.Errorf("smartctl source: %+v", rep.Sources[1])
	}
	if h := rep.Disks[0].Health; h == nil || h.Status != "unsupported" || !strings.Contains(h.Note, "Unknown USB bridge") {
		t.Errorf("health: %+v", h)
	}
}

// TestDiskHealth: the judgements that need the disk. A virtual disk or card
// reader smartctl cannot classify has no SMART; anything else it cannot
// classify, and a USB disk whose bridge shows no SMART, stays unknown.
func TestDiskHealth(t *testing.T) {
	virtio, noSmart := fixture(t, "smartctl_virtio.json"), fixture(t, "smartctl_scsi_no_smart.json")
	usbBridge := `{"smartctl":{"exit_status":1,"messages":[{"string":"/dev/sdi: Unknown USB bridge [0x3346:0x1009 (0x510)]","severity":"error"}]}}`
	for _, tc := range []struct {
		name, disk, tran, out string
		code                  int
		status, errHas        string
	}{
		{"virtio", "vda", "", virtio, 1, "unsupported", ""},
		{"xen", "xvda", "", strings.ReplaceAll(virtio, "/dev/vda", "/dev/xvda"), 1, "unsupported", ""},
		{"sd card", "mmcblk0", "", strings.ReplaceAll(virtio, "/dev/vda", "/dev/mmcblk0"), 1, "unsupported", ""},
		{"unclassified sd disk", "sdq", "sas", strings.ReplaceAll(virtio, "/dev/vda", "/dev/sdq"), 1, "unknown", "Unable to detect device type"},
		{"virtio, open failed", "vda", "", virtio, 2, "unknown", "could not open"},
		{"qemu scsi disk", "sda", "", noSmart, 0, "unsupported", ""},
		{"usb, bridge shows no SMART", "sdi", "usb", noSmart, 0, "unknown", "no health verdict"},
		{"usb, unknown bridge", "sdi", "usb", usbBridge, 1, "unsupported", ""},
		{"usb, unknown bridge, open failed too", "sdi", "usb", usbBridge, 3, "unknown", "Unknown USB bridge"},
	} {
		h := diskHealth(&Disk{Name: tc.disk, Path: "/dev/" + tc.disk, Transport: tc.tran}, tc.out, "", tc.code)
		if h.Status != tc.status || !strings.Contains(h.Error, tc.errHas) || (tc.errHas == "" && h.Error != "") {
			t.Errorf("%s: %+v", tc.name, h)
		}
	}
}

// TestProbeUnsupportedIsNotAFault: a disk without SMART is no failed read:
// the smartctl source has no error and there is no problem.
func TestProbeUnsupportedIsNotAFault(t *testing.T) {
	r := &fakeRunner{missing: map[string]bool{"zpool": true}, results: map[string]system.Result{
		cmdLsblk:             {Stdout: `{"blockdevices":[{"name":"sda","path":"/dev/sda","type":"disk","tran":null},{"name":"vda","path":"/dev/vda","type":"disk","tran":null}]}`},
		cmdSmart("/dev/sda"): {Code: 4, Stdout: fixture(t, "smartctl_scsi_no_smart.json")},
		cmdSmart("/dev/vda"): {Code: 1, Stdout: fixture(t, "smartctl_virtio.json")},
	}}
	rep := probe(context.Background(), r, MapFS{}, Options{}, testNow, time.UTC)
	if len(rep.Problems) != 0 || len(rep.Alerts) != 0 || rep.Sources[1].Error != "" {
		t.Errorf("problems %q, smartctl source %+v", rep.Problems, rep.Sources[1])
	}
	for _, d := range rep.Disks {
		if d.Health == nil || d.Health.Status != "unsupported" || d.Health.Error != "" || d.Health.TemperatureC != nil {
			t.Errorf("%s: %+v", d.Name, d.Health)
		}
	}
}
