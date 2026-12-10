package repl

import (
	"strings"
	"testing"
	"time"

	"diskyard/internal/system"
)

func zs(ds, sep, name, guid string, txg uint64) ZSnap {
	return ZSnap{Full: ds + sep + name, Name: name, Bookmark: sep == "#", GUID: guid, TXG: txg}
}

const (
	s1 = "diskyard-daily_2026-12-01_00.00.00Z"
	s2 = "diskyard-daily_2026-12-02_00.00.00Z"
	s3 = "diskyard-daily_2026-12-03_00.00.00Z"
	s4 = "diskyard-daily_2026-12-04_00.00.00Z"
)

func steps(p ZPlan) string {
	var out []string
	for _, s := range p.Steps {
		base := "full"
		if s.Base != "" {
			base = s.Base[strings.IndexAny(s.Base, "@#"):]
		}
		out = append(out, base+">"+s.Snap.Name[len("diskyard-daily_2026-12-"):len("diskyard-daily_2026-12-")+2])
	}
	return strings.Join(out, " ")
}

func TestPlanFirstRun(t *testing.T) {
	src := []ZSnap{zs("tank/m", "@", s1, "11", 1), zs("tank/m", "@", "sanoid_x", "99", 2), zs("tank/m", "@", s2, "22", 3), zs("tank/m", "@", s3, "33", 4)}
	p := PlanZFS("tank/c", src, nil, false)
	if p.Diverged != "" || p.Common != nil {
		t.Fatalf("%+v", p)
	}
	// Full of the oldest, then one -i each; another tool's snapshot is
	// never sent.
	if got := steps(p); got != "full>01 @"+s1+">02 @"+s2+">03" {
		t.Errorf("steps %s", got)
	}
}

func TestPlanIncrementalByGUID(t *testing.T) {
	src := []ZSnap{zs("tank/m", "@", s1, "11", 1), zs("tank/m", "@", s2, "22", 3), zs("tank/m", "@", s3, "33", 4), zs("tank/m", "@", s4, "44", 5)}
	// The copy has s2 under another name: the guid decides.
	far := []ZSnap{zs("tank/c", "@", s1, "11", 7), zs("tank/c", "@", "renamed", "22", 9)}
	p := PlanZFS("tank/c", src, far, true)
	if p.Diverged != "" || p.Common == nil || p.Common.GUID != "22" {
		t.Fatalf("%+v", p)
	}
	if got := steps(p); got != "@"+s2+">03 @"+s3+">04" {
		t.Errorf("steps %s", got)
	}
}

func TestPlanFromBookmark(t *testing.T) {
	// The pruner deleted s2, the last one sent; its bookmark is kept.
	src := []ZSnap{zs("tank/m", "#", s2, "22", 3), zs("tank/m", "@", s3, "33", 4)}
	far := []ZSnap{zs("tank/c", "@", s1, "11", 1), zs("tank/c", "@", s2, "22", 2)}
	p := PlanZFS("tank/c", src, far, true)
	if p.Diverged != "" || p.Common == nil || !p.Common.Bookmark {
		t.Fatalf("%+v", p)
	}
	if got := steps(p); got != "#"+s2+">03" {
		t.Errorf("steps %s", got)
	}
	// With the snapshot still there, the snapshot is the base.
	src = append([]ZSnap{zs("tank/m", "@", s2, "22", 3)}, src...)
	if p := PlanZFS("tank/c", src, far, true); p.Common == nil || p.Common.Bookmark {
		t.Errorf("snapshot not preferred: %+v", p.Common)
	}
}

func TestPlanUpToDate(t *testing.T) {
	src := []ZSnap{zs("tank/m", "@", s1, "11", 1)}
	far := []ZSnap{zs("tank/c", "@", s1, "11", 1)}
	p := PlanZFS("tank/c", src, far, true)
	if p.Diverged != "" || len(p.Steps) != 0 {
		t.Errorf("%+v", p)
	}
}

func TestPlanDiverged(t *testing.T) {
	src := []ZSnap{zs("tank/m", "@", s1, "11", 1), zs("tank/m", "@", s2, "22", 3)}
	// The copy has a snapshot of its own after the common one.
	far := []ZSnap{zs("tank/c", "@", s1, "11", 1), zs("tank/c", "@", "made-there", "77", 2)}
	if p := PlanZFS("tank/c", src, far, true); !strings.Contains(p.Diverged, "made-there") || len(p.Steps) != 0 {
		t.Errorf("newer snapshot there: %+v", p)
	}
	// Nothing in common.
	if p := PlanZFS("tank/c", src, []ZSnap{zs("tank/c", "@", "x", "5", 1)}, true); !strings.Contains(p.Diverged, "shares no snapshot") {
		t.Errorf("no common: %+v", p)
	}
	// It exists and is empty.
	if p := PlanZFS("tank/c", src, nil, true); !strings.Contains(p.Diverged, "already exists") {
		t.Errorf("empty: %+v", p)
	}
}

func TestParseZFSList(t *testing.T) {
	out := "tank/m@" + s2 + "\t22\t30\t1764633600\ntank/m#" + s1 + "\t11\t20\t1764547200\n"
	list, err := ParseZFSList("tank/m", out)
	if err != nil || len(list) != 2 || !list[0].Bookmark || list[1].GUID != "22" || list[0].TXG != 20 {
		t.Fatalf("%+v %v", list, err)
	}
	if _, err := ParseZFSList("tank/m", "tank/other@x\t1\t1\t1\n"); err == nil {
		t.Error("a line of another dataset read")
	}
	if _, err := ParseZFSList("tank/m", "tank/m@x\tnotanumber\t1\t1\n"); err == nil {
		t.Error("a bad guid read")
	}
}

func TestParseProbeAndBtrfsShow(t *testing.T) {
	if tok, err := ParseProbe("tank/c\t-\n"); err != nil || tok != "" {
		t.Errorf("%q %v", tok, err)
	}
	if tok, err := ParseProbe("tank/c\t1-e3f7b2a1c-c8-789c63\n"); err != nil || tok != "1-e3f7b2a1c-c8-789c63" {
		t.Errorf("%q %v", tok, err)
	}
	if _, err := ParseProbe("tank/c\t$(id)\n"); err == nil {
		t.Error("bad token read")
	}
	info := ParseBtrfsShow("/srv/c/x\n\tName: \t\t\tx\n\tUUID: \t\t\tabc\n\tReceived UUID: \t\tdef\n\tFlags: \t\t\treadonly\n")
	if info.UUID != "abc" || info.ReceivedUUID != "def" || !info.ReadOnly {
		t.Errorf("%+v", info)
	}
	if info := ParseBtrfsShow("\tReceived UUID: \t\t-\n\tFlags: \t\t\t-\n"); info.ReceivedUUID != "" || info.ReadOnly {
		t.Errorf("%+v", info)
	}
}

func TestPruneCopy(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var sent []Sent
	on := map[string]bool{}
	for d := 1; d <= 9; d++ {
		n := time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC).Format("diskyard-daily_2006-01-02_15.04.05Z")
		id := string(rune('a' + d))
		sent = append(sent, Sent{Name: n, ID: id})
		on[id] = true
	}
	delete(on, "c") // already gone from the copy
	remove, refused := PruneCopy(system.SnapshotKeep{Daily: 3}, sent, on, sent[8].Name, now)
	if refused != "" {
		t.Fatal(refused)
	}
	if len(remove) != 5 || remove[0].Name != sent[0].Name {
		t.Errorf("remove %+v", remove)
	}
	for _, r := range remove {
		if r.ID == "c" || r.Name == sent[8].Name {
			t.Errorf("removed %+v", r)
		}
	}
	// Keep 1 and the newest common is never removed.
	remove, _ = PruneCopy(system.SnapshotKeep{Daily: 1}, sent[:3], map[string]bool{"b": true, "c": true, "d": true}, sent[1].Name, now)
	for _, r := range remove {
		if r.Name == sent[1].Name {
			t.Error("the newest common snapshot was removed")
		}
	}
}
