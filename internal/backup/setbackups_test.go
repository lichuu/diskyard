package backup

import (
	"context"
	"strings"
	"testing"

	"diskyard/internal/system"
)

// SetBackups keeps the result of a backup that did not change, marks a new
// or changed one "Not checked yet.", and drops one that went; Try reads a
// backup not in the list and stores nothing.
func TestCheckerSetBackupsAndTry(t *testing.T) {
	f := newFake()
	f.results["restic"] = system.Result{Stdout: fixture(t, "restic_snapshots.json")}
	f.results["borg"] = system.Result{Stdout: fixture(t, "borg_list.json")}
	c, err := NewChecker([]Config{cfg(KindRestic), cfg(KindBorg)}, newProber(f, fixedNow))
	if err != nil {
		t.Fatal(err)
	}
	if !c.CheckOnce(context.Background()) {
		t.Fatal("not checked")
	}
	before := c.Current()
	changed := cfg(KindBorg)
	changed.MaxAgeHours = 48
	added := Config{Name: "new", Kind: KindRestic, Repository: "/srv/new", MaxAgeHours: 24}
	fresh, err := c.SetBackups([]Config{cfg(KindRestic), changed, added})
	if err != nil || strings.Join(fresh, ",") != "b-borg,new" {
		t.Fatalf("fresh %v %v", fresh, err)
	}
	r := c.Current()
	if len(r.Backups) != 3 || r.Backups[0].State != before.Backups[0].State || r.Backups[0].CheckedAt == nil {
		t.Fatalf("unchanged backup lost its result: %+v", r.Backups[0])
	}
	for _, s := range r.Backups[1:] {
		if s.Summary != "Not checked yet." || s.CheckedAt != nil {
			t.Errorf("%+v", s)
		}
	}
	if _, err := c.SetBackups([]Config{{Name: "bad", Kind: KindRestic, Repository: "--no-lock"}}); err == nil {
		t.Fatal("SetBackups accepted a repository starting with -")
	}
	if len(c.Current().Backups) != 3 {
		t.Fatal("a refused list replaced the good one")
	}
	if _, err := c.SetBackups([]Config{cfg(KindRestic)}); err != nil || len(c.Current().Backups) != 1 {
		t.Fatalf("removal: %v %+v", err, c.Current())
	}

	n := f.callCount()
	s, err := c.Try(context.Background(), Config{Name: "trial", Kind: KindRestic, Repository: "/srv/trial", MaxAgeHours: 24})
	if err != nil || s.Name != "trial" || s.CheckedAt == nil || f.callCount() == n {
		t.Fatalf("try %+v %v", s, err)
	}
	if r := c.Current(); len(r.Backups) != 1 || r.Backups[0].Name != "b-restic" {
		t.Fatalf("Try stored its result: %+v", r)
	}
	if _, err := c.Try(context.Background(), Config{Name: "x", Kind: KindRestic, Repository: "--no-lock"}); err == nil {
		t.Fatal("Try accepted a repository starting with -")
	}
}
