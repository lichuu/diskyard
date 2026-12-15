package alerts_test

import (
	"context"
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
