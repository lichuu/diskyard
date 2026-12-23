package alerts_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
)

type diskHost struct {
	*mutableStorageHost
	disks []domain.Disk
}

func (h *diskHost) InspectStorage(context.Context) (domain.StorageReport, error) {
	return domain.StorageReport{Disks: h.disks}, nil
}

func TestAlertLimitsAndGrowingDiskErrors(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	temp := func(c int) *int { return &c }
	count := func(n int64) *int64 { return &n }
	host := &diskHost{mutableStorageHost: newMutableHost()}
	eng := alerts.NewEngine(st, host, nil)
	eng.Confirm = 1
	disk := func(a domain.ActiveAlert) bool { return strings.HasPrefix(a.Key, "disk:") }
	check := func(step string, want map[string]string) {
		t.Helper()
		active, err := eng.Evaluate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, a := range active {
			if disk(a) {
				got[a.Key] = a.Level
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%s: got %v, want %v", step, got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("%s: got %v, want %v", step, got, want)
			}
		}
	}

	hdd := domain.Disk{Name: "sda", Serial: "S1", Rotational: true, Health: "ok", TempC: temp(56), UncorrectableErrors: count(214), LinkErrors: count(1)}
	ssd := domain.Disk{Name: "nvme0n1", Serial: "S2", Health: "ok", TempC: temp(56)}
	host.disks = []domain.Disk{hdd, ssd}
	check("defaults: 56 °C is warm for a hard disk only, old errors are no alert", map[string]string{"disk:sda:temp": "warning"})

	l := domain.DefaultAlertLimits()
	l.HDDWarnC, l.HDDCriticalC, l.SSDWarnC = 45, 50, 56
	if err := st.SaveAlertSettings(ctx, domain.AlertSettings{RemindHours: 24, Limits: &l}); err != nil {
		t.Fatal(err)
	}
	check("lower limits", map[string]string{"disk:sda:temp": "critical", "disk:nvme0n1:temp": "warning"})

	// An NVMe drive that states its limits is held to those, not to 56 °C.
	host.disks[1].TempWarnC, host.disks[1].TempCriticalC = temp(84), temp(88)
	check("the drive's own limits", map[string]string{"disk:sda:temp": "critical"})
	host.disks[1].TempC = temp(84)
	check("at its warning limit", map[string]string{"disk:sda:temp": "critical", "disk:nvme0n1:temp": "warning"})
	host.disks[1].TempC = temp(88)
	check("at its critical limit", map[string]string{"disk:sda:temp": "critical", "disk:nvme0n1:temp": "critical"})

	l.HDDWarnC, l.HDDCriticalC, l.SSDWarnC, l.SSDCriticalC = 0, 0, 0, 0
	if err := st.SaveAlertSettings(ctx, domain.AlertSettings{RemindHours: 24, Limits: &l}); err != nil {
		t.Fatal(err)
	}
	check("off", nil)

	host.disks[0].UncorrectableErrors = count(215)
	check("new errors", map[string]string{"disk:sda:uncorrectable-errors": "warning"})
	host.disks[0].Health = "asleep"
	host.disks[0].UncorrectableErrors = nil
	check("asleep holds it", map[string]string{"disk:sda:uncorrectable-errors": "warning"})
}

func TestDiskTempLimits(t *testing.T) {
	deg := func(v int) *int { return &v }
	nvme := func(w, c int) domain.Disk { return domain.Disk{TempWarnC: deg(w), TempCriticalC: deg(c)} }
	def := domain.DefaultAlertLimits()
	shared, warnOff := def, def
	shared.NVMeOwnLimits = false
	warnOff.SSDWarnC = 0
	for _, tc := range []struct {
		name           string
		l              domain.AlertLimits
		d              domain.Disk
		warn, critical int
	}{
		{"hard disk", def, domain.Disk{Rotational: true}, 55, 60},
		{"SATA SSD", def, domain.Disk{}, 70, 80},
		{"NVMe", def, nvme(84, 88), 84, 88},
		{"NVMe with one limit for both", def, nvme(85, 85), 85, 85},
		{"switched off", shared, nvme(84, 88), 70, 80},
		{"warnings off", warnOff, nvme(84, 88), 0, 88},
		{"no limits stated", def, nvme(0, 0), 70, 80},
		{"in kelvin by mistake", def, nvme(357, 361), 70, 80},
		{"the wrong way round", def, nvme(88, 84), 70, 80},
	} {
		if w, c := tc.l.DiskTemp(tc.d); w != tc.warn || c != tc.critical {
			t.Errorf("%s: %d/%d, want %d/%d", tc.name, w, c, tc.warn, tc.critical)
		}
	}
}

// Settings saved before the switch existed: untouched SSD limits give way to
// the drive's own, limits someone chose stay.
func TestStoredLimitsWithoutNVMeOwnLimits(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"ssdWarnC":70,"ssdCriticalC":80}`:                       true,
		`{"ssdWarnC":60,"ssdCriticalC":80}`:                       false,
		`{"ssdWarnC":0,"ssdCriticalC":0}`:                         false,
		`{"ssdWarnC":60,"ssdCriticalC":75,"nvmeOwnLimits":true}`:  true,
		`{"ssdWarnC":70,"ssdCriticalC":80,"nvmeOwnLimits":false}`: false,
	} {
		var l domain.AlertLimits
		if err := json.Unmarshal([]byte(raw), &l); err != nil || l.NVMeOwnLimits != want {
			t.Errorf("%s: %v (%v), want %v", raw, l.NVMeOwnLimits, err, want)
		}
	}
}

func TestAlertLimitsValidate(t *testing.T) {
	ok := domain.DefaultAlertLimits()
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*domain.AlertLimits){
		func(l *domain.AlertLimits) { l.HDDCriticalC = l.HDDWarnC },
		func(l *domain.AlertLimits) { l.SSDWarnC = 5 },
		func(l *domain.AlertLimits) { l.PoolCriticalPct = 101 },
		func(l *domain.AlertLimits) { l.ScrubDays = -1 },
	} {
		l := domain.DefaultAlertLimits()
		change(&l)
		if l.Validate() == nil {
			t.Fatalf("accepted %+v", l)
		}
	}
}

// A drive whose only warning sign is its uncorrectable error count shows as a
// warning, but the unchanged count is no alert, however often it is checked;
// its growth is.
func TestUncorrectableErrorsWarningIsNoAlert(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	count := func(n int64) *int64 { return &n }
	host := &diskHost{mutableStorageHost: newMutableHost()}
	eng := alerts.NewEngine(st, host, nil)
	eng.Confirm = 1
	judged := func(d domain.Disk) domain.Disk {
		domain.JudgeUncorrectableErrors(&d, nil)
		return d
	}
	keys := func(step string, want ...string) {
		t.Helper()
		active, err := eng.Evaluate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, a := range active {
			if strings.HasPrefix(a.Key, "disk:") {
				got = append(got, a.Key)
			}
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("%s: alerts %v, want %v", step, got, want)
		}
	}
	host.disks = []domain.Disk{judged(domain.Disk{Name: "sdh", Serial: "S1", Rotational: true, Health: "ok", UncorrectableErrors: count(214)})}
	if host.disks[0].Health != "warning" {
		t.Fatalf("health %q", host.disks[0].Health)
	}
	for i := range 3 {
		keys("unchanged count, check " + string(rune('1'+i)))
	}
	host.disks = []domain.Disk{judged(domain.Disk{Name: "sdh", Serial: "S1", Rotational: true, Health: "ok", UncorrectableErrors: count(215)})}
	keys("growth", "disk:sdh:uncorrectable-errors")

	// Other signs still raise the health alert, with the count in its words.
	host.disks = []domain.Disk{judged(domain.Disk{Name: "sdh", Serial: "S1", Rotational: true, Health: "warning", HealthNote: "8 reallocated sectors", ReallocatedSectors: count(8), UncorrectableErrors: count(215)})}
	active, err := eng.Evaluate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range active {
		if a.Key == "disk:sdh:warning" {
			if !strings.Contains(a.Message, "8 reallocated sectors; 215 reported uncorrectable errors") {
				t.Fatalf("message %q", a.Message)
			}
			return
		}
	}
	t.Fatalf("no health alert in %v", active)
}
