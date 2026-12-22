package alerts

import (
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// apply is what SaveAlertChanges does to the tracked set, in memory.
func apply(prev []store.AlertState, ch store.AlertChanges) []store.AlertState {
	m := map[string]store.AlertState{}
	for _, s := range prev {
		m[s.Key] = s
	}
	for _, s := range ch.Upsert {
		m[s.Key] = s
	}
	for _, k := range ch.Forget {
		delete(m, k)
	}
	for _, k := range ch.Resolve {
		delete(m, k)
	}
	out := make([]store.AlertState, 0, len(m))
	for _, s := range m {
		out = append(out, s)
	}
	return out
}

func kinds(evs []event) string {
	var b []string
	for _, e := range evs {
		b = append(b, e.Kind+":"+e.Alert.Key)
	}
	return strings.Join(b, ",")
}

func TestAdvanceDebounceRemindResolve(t *testing.T) {
	opt := debounceOptions{Confirm: 2, Remind: 24 * time.Hour}
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	p := problem{Key: "service:samba:stopped", Source: "services", Level: "critical", Message: "Samba is stopped"}
	found := gathered{problems: []problem{p}}
	none := gathered{}

	var st []store.AlertState
	step := func(g gathered, d time.Duration) string {
		at = at.Add(d)
		ch, evs := advance(st, g, at, opt)
		st = apply(st, ch)
		return kinds(evs)
	}

	if got := step(found, 0); got != "" {
		t.Fatalf("first sighting must not raise: %q", got)
	}
	if got := step(none, time.Minute); got != "" || len(st) != 0 {
		t.Fatalf("a blip must be forgotten silently: %q %+v", got, st)
	}
	step(found, time.Minute)
	if got := step(found, time.Minute); got != "raised:service:samba:stopped" {
		t.Fatalf("second consecutive sighting must raise: %q", got)
	}
	if got := step(found, time.Hour); got != "" {
		t.Fatalf("no reminder before 24h: %q", got)
	}
	if got := step(found, 23*time.Hour); got != "reminder:service:samba:stopped" {
		t.Fatalf("reminder after 24h: %q", got)
	}
	if got := step(none, time.Minute); got != "" {
		t.Fatalf("one miss must not resolve: %q", got)
	}
	if got := step(found, time.Minute); got != "" {
		t.Fatalf("back again after one miss is no event: %q", got)
	}
	step(none, time.Minute)
	if got := step(none, time.Minute); got != "resolved:service:samba:stopped" {
		t.Fatalf("two misses must resolve: %q", got)
	}
	if len(st) != 0 {
		t.Fatalf("resolved problem still tracked: %+v", st)
	}
}

func TestAdvanceRemindersOff(t *testing.T) {
	at := time.Now()
	st := []store.AlertState{{ActiveAlert: domain.ActiveAlert{Key: "k", Source: "jobs", Level: "warning", Message: "m"}, Raised: true, LastAnnounced: at.Add(-1000 * time.Hour).Format(time.RFC3339Nano)}}
	_, evs := advance(st, gathered{problems: []problem{{Key: "k", Source: "jobs", Level: "warning", Message: "m"}}}, at, debounceOptions{Confirm: 2})
	if len(evs) != 0 {
		t.Fatalf("remind 0 must turn reminders off: %s", kinds(evs))
	}
}

func TestAdvanceEscalationAnnouncesAgain(t *testing.T) {
	at := time.Now()
	st := []store.AlertState{{ActiveAlert: domain.ActiveAlert{Key: "pool:zfs:tank:space", Source: "storage", Level: "warning", Message: "90%"}, Raised: true, LastAnnounced: at.Format(time.RFC3339Nano)}}
	_, evs := advance(st, gathered{problems: []problem{{Key: "pool:zfs:tank:space", Source: "storage", Level: "critical", Message: "96%"}}}, at, debounceOptions{Confirm: 2, Remind: time.Hour})
	if kinds(evs) != "raised:pool:zfs:tank:space" || evs[0].Alert.Level != "critical" {
		t.Fatalf("warning that became critical must be raised again at critical: %s %+v", kinds(evs), evs)
	}
}

// A source that could not be read holds its problems: they are neither
// resolved nor forgotten, however many evaluations fail.
func TestAdvanceFailedInspectionNeverResolves(t *testing.T) {
	at := time.Now()
	raised := store.AlertState{ActiveAlert: domain.ActiveAlert{Key: "disk:sda:failing", Source: "storage", Level: "critical", Message: "m"}, Raised: true, LastAnnounced: at.Format(time.RFC3339Nano)}
	pending := store.AlertState{ActiveAlert: domain.ActiveAlert{Key: "pool:zfs:tank:state", Source: "storage", Level: "critical", Message: "m"}, Seen: 1}
	other := store.AlertState{ActiveAlert: domain.ActiveAlert{Key: "job:j:failed", Source: "jobs", Level: "warning", Message: "m"}, Raised: true, LastAnnounced: at.Format(time.RFC3339Nano)}
	st := []store.AlertState{raised, pending, other}
	g := gathered{failed: map[string]bool{"storage": true}}
	for i := 0; i < 5; i++ {
		ch, evs := advance(st, g, at.Add(time.Duration(i)*time.Minute), debounceOptions{Confirm: 2})
		for _, e := range evs {
			if e.Alert.Source == "storage" {
				t.Fatalf("storage alert changed while storage could not be read: %s", kinds(evs))
			}
		}
		st = apply(st, ch)
	}
	keys := map[string]bool{}
	for _, s := range st {
		keys[s.Key] = true
	}
	if !keys["disk:sda:failing"] || !keys["pool:zfs:tank:state"] || keys["job:j:failed"] {
		t.Fatalf("held=%v (storage kept, readable jobs source resolved)", keys)
	}

	// A disk whose SMART could not be read this time holds its own alerts.
	g = gathered{heldPrefixes: []string{"disk:sda:"}}
	st = []store.AlertState{raised}
	for i := 0; i < 3; i++ {
		ch, evs := advance(st, g, at, debounceOptions{Confirm: 2})
		if len(evs) != 0 {
			t.Fatalf("asleep disk resolved its alert: %s", kinds(evs))
		}
		st = apply(st, ch)
	}
}

func TestFirstRunOverdue(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)
	j := domain.Job{ID: "j", Enabled: true, Schedule: "0 2 * * *", CreatedAt: created.UTC().Format(time.RFC3339Nano)}
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{
		{created.Add(time.Minute), false},                        // just created
		{time.Date(2026, 12, 2, 2, 30, 0, 0, time.Local), false}, // first run only just due
		{time.Date(2026, 12, 3, 1, 59, 0, 0, time.Local), false}, // within one interval of grace
		{time.Date(2026, 12, 3, 2, 1, 0, 0, time.Local), true},   // first run missed by a full day
	} {
		if got := firstRunOverdue(j, tc.now); got != tc.want {
			t.Errorf("now=%s got %v want %v", tc.now, got, tc.want)
		}
	}
	// Every 5 minutes: at least two hours of grace.
	f := domain.Job{ID: "f", Enabled: true, Schedule: "*/5 * * * *", CreatedAt: created.UTC().Format(time.RFC3339Nano)}
	if firstRunOverdue(f, created.Add(time.Hour)) || !firstRunOverdue(f, created.Add(2*time.Hour+10*time.Minute)) {
		t.Error("frequent schedule grace wrong")
	}
	if firstRunOverdue(domain.Job{Enabled: true, Schedule: "0 2 * * *"}, time.Now()) {
		t.Error("job without a creation time must not be reported")
	}
}

func TestPoolConditions(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	keys := func(p domain.Pool) map[string]string {
		var g gathered
		poolProblems(p, now, domain.DefaultAlertLimits(), nil, &g)
		out := map[string]string{}
		for _, pr := range g.problems {
			out[strings.TrimPrefix(pr.Key, "pool:"+p.Kind+":"+p.Name+":")] = pr.Level
		}
		return out
	}
	healthy := domain.Pool{Kind: "zfs", Name: "tank", State: "online", CanScrub: true, SizeBytes: 100, UsedBytes: 50, FreeBytes: 50,
		LastScrub: "scrub repaired 0B in 00:00:01 with 0 errors on Sun Dec  6 00:24:01 2026"}
	if got := keys(healthy); len(got) != 0 {
		t.Fatalf("healthy pool raised %v", got)
	}
	p := healthy
	p.LastScrub = "scrub repaired 12K in 00:00:01 with 3 errors on Sun Dec  6 00:24:01 2026"
	if keys(p)["scrub-errors"] != "warning" {
		t.Fatalf("scrub errors not raised: %v", keys(p))
	}
	p.LastScrub = "scrub repaired 0B in 00:00:01 with 0 errors on Sun Oct  4 00:24:01 2026"
	if _, ok := keys(p)["scrub-overdue"]; !ok {
		t.Fatalf("stale scrub not raised: %v", keys(p))
	}
	p.LastScrub = "resilvered 1G in 00:01:00 with 0 errors on Sun Oct  4 00:24:01 2026"
	if _, ok := keys(p)["scrub-overdue"]; ok {
		t.Error("a resilver date cannot establish that a scrub is overdue")
	}
	p.LastScrub = "scrub canceled on Sun Dec  6 00:24:01 2026"
	if _, ok := keys(p)["scrub-canceled"]; !ok {
		t.Fatalf("canceled scrub not raised: %v", keys(p))
	}
	p.LastScrub = ""
	if _, ok := keys(p)["scrub-never"]; !ok {
		t.Fatalf("never scrubbed zfs not raised: %v", keys(p))
	}
	b := domain.Pool{Kind: "btrfs", Name: "data", State: "online", CanScrub: true}
	if _, ok := keys(b)["scrub-never"]; ok {
		t.Fatal("btrfs reports no scrub history; never-scrubbed must not be guessed")
	}
	p = healthy
	p.UsedBytes, p.FreeBytes = 92, 8
	if keys(p)["space"] != "warning" {
		t.Fatalf("90%% full not a warning: %v", keys(p))
	}
	p.UsedBytes, p.FreeBytes = 97, 3
	if keys(p)["space"] != "critical" {
		t.Fatalf("95%% full not critical: %v", keys(p))
	}
	v := domain.Pool{Kind: "lvm", Name: "vg0", State: "online", SizeBytes: 100, UsedBytes: 99}
	if _, ok := keys(v)["space"]; ok {
		t.Fatal("an allocated LVM volume group is not a full filesystem")
	}
	p = healthy
	p.Members = []domain.PoolMember{{Name: "sdb", State: "online", CksumErr: 4}}
	if keys(p)["device-errors"] != "warning" {
		t.Fatalf("member errors not raised: %v", keys(p))
	}
}

func TestCleanTextOneLine(t *testing.T) {
	if got := cleanText("restic: fatal\nerror\r\x00 here", "k"); got != "restic: fatal error here" {
		t.Fatalf("got %q", got)
	}
	if got := cleanText(" \n", "fallback"); got != "fallback" {
		t.Fatalf("got %q", got)
	}
}

func TestRetryDelay(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}
	for i, w := range want {
		if got := retryDelay(i + 1); got != w {
			t.Errorf("attempt %d: %s want %s", i+1, got, w)
		}
	}
	if retryDelay(50) != retryMax {
		t.Error("delay must be capped")
	}
}
