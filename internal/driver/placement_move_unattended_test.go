//go:build linux

package driver

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// Unattended moves, as a scheduled job runs them: only files older than the
// job's minimum age, oldest first, except while the fast tier is under its
// reserve; and a folder something can reach is skipped, not failed.

// age sets a fixture file's modification time to d ago and records it.
func (f *moveFixture) age(t *testing.T, rel string, d time.Duration) {
	t.Helper()
	ts := time.Now().Add(-d)
	if err := os.Chtimes(filepath.Join(f.primary, rel), ts, ts); err != nil {
		t.Fatal(err)
	}
	w := f.want[rel]
	w.mtime = ts.UnixNano()
	f.want[rel] = w
}

func (f *moveFixture) onSecondary(t *testing.T) []string {
	t.Helper()
	var out []string
	for rel := range userFiles(t, f.secondary) {
		out = append(out, rel)
	}
	slices.Sort(out)
	return out
}

func TestPlacementMoveMinimumAge(t *testing.T) {
	f := newMoveFixture(t)
	f.age(t, "done/report.pdf", time.Hour) // newer than a day; the others are from 2025
	job := f.job()
	job.MinAge = 24 * time.Hour
	rep, err := runPlacementMove(context.Background(), job, f.deps(nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.onSecondary(t); !slices.Equal(got, []string{"done/2026/photos/a.raw", "done/disk.img"}) {
		t.Fatalf("moved %v", got)
	}
	if rep.MovedFiles != 2 || rep.MovedBytes != 2<<20+3+12<<20 || rep.PressureRelief || !hasFinding(rep.Skipped, "too_new", "done/report.pdf") {
		t.Fatalf("report %+v", rep)
	}
	f.checkVisible(t)
}

// pressureFree plays a fast branch whose free space is base plus what the
// files that left it took up; the slow branch has plenty.
func (f *moveFixture) pressureFree(t *testing.T, base int64) func(*placementSide) (int64, error) {
	return func(s *placementSide) (int64, error) {
		if s.tier != "primary" {
			return 1 << 40, nil
		}
		free := base
		left := userFiles(t, f.primary)
		for rel := range f.want {
			if !left[rel] {
				fi, err := os.Stat(filepath.Join(f.secondary, rel))
				if err != nil {
					return 0, err
				}
				free += fi.Size()
			}
		}
		return free, nil
	}
}

// TestPlacementMovePressureRelief: every file is newer than the minimum age,
// but the fast branch is under its reserve: the oldest move first until it
// has its recovery target free, and the rest stay.
func TestPlacementMovePressureRelief(t *testing.T) {
	f := newMoveFixture(t)
	f.age(t, "done/report.pdf", 3*time.Hour) // the oldest
	f.age(t, "done/disk.img", 2*time.Hour)
	f.age(t, "done/2026/photos/a.raw", time.Hour) // the newest
	const base = 1 << 20
	f.rule.Primary.ReserveBytes = base + 1
	// Reached once report.pdf (300 KiB) and disk.img (12 MiB) are gone.
	f.rule.RecoveryTargetBytes = base + 300<<10 + 17 + 1
	job := f.job()
	job.MinAge = 24 * time.Hour
	deps := f.deps(nil)
	deps.free = f.pressureFree(t, base)
	rep, err := runPlacementMove(context.Background(), job, deps)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.onSecondary(t); !slices.Equal(got, []string{"done/disk.img", "done/report.pdf"}) {
		t.Fatalf("moved %v", got)
	}
	if !rep.PressureRelief || rep.MovedFiles != 2 || !hasFinding(rep.Skipped, "too_new", "done/2026/photos/a.raw") ||
		!strings.Contains(rep.String(), "under its reserve") {
		t.Fatalf("report %+v", rep)
	}
	f.checkVisible(t)

	// Back above its reserve, the next run moves nothing newer than the age.
	deps.free = func(*placementSide) (int64, error) { return 1 << 40, nil }
	rep, err = runPlacementMove(context.Background(), job, deps)
	if err != nil || rep.MovedFiles != 0 || rep.PressureRelief {
		t.Fatalf("second run %+v %v", rep, err)
	}
}

// Without a recovery target, relief stops at the reserve itself.
func TestPlacementMovePressureReliefStopsAtTheReserve(t *testing.T) {
	f := newMoveFixture(t)
	f.age(t, "done/report.pdf", 3*time.Hour)
	f.age(t, "done/disk.img", 2*time.Hour)
	f.age(t, "done/2026/photos/a.raw", time.Hour)
	const base = 1 << 20
	f.rule.Primary.ReserveBytes = base + 1 // one file is enough
	job := f.job()
	job.MinAge = 24 * time.Hour
	deps := f.deps(nil)
	deps.free = f.pressureFree(t, base)
	if _, err := runPlacementMove(context.Background(), job, deps); err != nil {
		t.Fatal(err)
	}
	if got := f.onSecondary(t); !slices.Equal(got, []string{"done/report.pdf"}) {
		t.Fatalf("moved %v", got)
	}
}

// Under parity nothing is reclaimed until a sync, so relief moves nothing
// newer than the age; and a move toward the fast tier never relieves it.
func TestPlacementMovePressureReliefOnlyWhereItReclaims(t *testing.T) {
	for _, tc := range []string{"parity", "to_primary"} {
		t.Run(tc, func(t *testing.T) {
			f := newMoveFixture(t)
			for rel := range f.want {
				f.age(t, rel, time.Hour)
			}
			if tc == "parity" {
				f.parity = true
			} else {
				f.primary, f.secondary = f.secondary, f.primary
				f.rule.Primary.Directories, f.rule.Secondary.Directories = []string{f.primary}, []string{f.secondary}
				f.rule.Direction, f.rule.RecoveryTargetBytes = "to_primary", 2
			}
			job := f.job()
			job.MinAge = 24 * time.Hour
			deps := f.deps(nil)
			deps.free = func(*placementSide) (int64, error) { return 0, nil }
			rep, err := runPlacementMove(context.Background(), job, deps)
			if err != nil || rep.MovedFiles != 0 || rep.PressureRelief {
				t.Fatalf("%+v %v", rep, err)
			}
		})
	}
}

// An unattended move found the folder in use: the run is skipped, says why,
// and is not an error; a manual one fails as before.
func TestPlacementMoveUnattendedSkipsAFolderInUse(t *testing.T) {
	f := newMoveFixture(t)
	deps := f.deps(nil)
	deps.access = checkOnlyAccess{check: viewOpenCheck}
	rep, err := runPlacementMove(context.Background(), f.job(), deps)
	if !errors.Is(err, ErrPlacementFolderInUse) || !strings.Contains(err.Error(), "mergerfs_view") {
		t.Fatalf("run: %v", err)
	}
	var log bytes.Buffer
	if err := reportPlacementMove(&log, true, rep, err); err != nil {
		t.Fatalf("unattended: %v", err)
	}
	if got := log.String(); !strings.HasPrefix(got, "Result: skipped, folder in use: nothing is moved") || !strings.Contains(got, "mergerfs_view") {
		t.Fatalf("log %q", got)
	}
	log.Reset()
	if err := reportPlacementMove(&log, false, rep, err); err == nil {
		t.Fatal("a manual move in a folder in use did not fail")
	}
	if got := f.onSecondary(t); len(got) != 0 {
		t.Fatalf("a refused move moved %v", got)
	}
	// Any other failure of an unattended run is still a failure.
	if err := reportPlacementMove(&log, true, rep, errors.New("disk on fire")); err == nil {
		t.Fatal("an unattended failure was reported as skipped")
	}
}

func unattendedReq(rev int64, minAge int) domain.StorageOpRequest {
	r := moveReq(rev)
	r.Placement.Unattended, r.Placement.MinAgeHours = true, minAge
	return r
}

// The plan binds an unattended move and its minimum age, and says the run
// closes nothing.
func TestPlacementMovePlanUnattended(t *testing.T) {
	p, err := plan(t, newMoveEnv(), unattendedReq(3, 48))
	if err != nil {
		t.Fatal(err)
	}
	spec := moveSpecOf(t, p)
	warn := strings.Join(p.Warnings, " ")
	if !spec.Unattended || spec.MinAgeHours != 48 || !strings.Contains(warn, "Nothing is closed") || strings.Contains(warn, "disconnected. Nothing is killed") ||
		!strings.Contains(warn, "48 hours") {
		t.Fatalf("spec %+v warnings %q", spec, p.Warnings)
	}
	if job := spec.job(SavedPlacementRule{ID: "01RULE"}, "/j"); job.MinAge != 48*time.Hour {
		t.Fatalf("job min age %v", job.MinAge)
	}
}

// An unattended request takes only the saved rule; it keeps a window an
// admin consented to for a manual move, and never brings one of its own.
func TestPlacementUnattendedGrantKeepsTheWindow(t *testing.T) {
	h := NewLinux()
	saved := &domain.SavedPlacement{State: "active", Rule: placementTestRule()}
	manual := moveReq(3)
	manual.Placement.Saved, manual.Placement.DisconnectClients = saved, true
	manual.Placement.Window = &domain.PlacementWindow{ApprovedBy: "admin", ApprovedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if err := h.grantPlacementMove(manual); err != nil {
		t.Fatal(err)
	}
	un := unattendedReq(4, 0)
	un.Placement.Saved = saved
	if err := h.grantPlacementMove(un); err != nil {
		t.Fatal(err)
	}
	g, ok := h.placement.grant("01RULE")
	if !ok || !g.window() || g.saved.Revision != 4 || g.approval.ApprovedBy != "admin" {
		t.Fatalf("grant %+v", g)
	}
	// The manual run closes the folder through its window; an unattended
	// run never does, whatever window is granted.
	if _, ok := h.placementMoveAccess("01RULE", false, false).(placementWindow); !ok {
		t.Fatal("a consented manual move does not take its window")
	}
	if _, ok := h.placementMoveAccess("01RULE", true, false).(checkOnlyAccess); !ok {
		t.Fatal("an unattended move took the admin's window")
	}
	fresh := NewLinux()
	if err := fresh.grantPlacementMove(un); err != nil {
		t.Fatal(err)
	}
	if g, _ := fresh.placement.grant("01RULE"); g.window() {
		t.Fatal("an unattended request brought a window")
	}
	if _, ok := fresh.placementMoveAccess("01RULE", false, false).(checkOnlyAccess); !ok {
		t.Fatal("a run without a consented window did not take the check-only gate")
	}
	un.Placement.Saved = nil
	if err := fresh.grantPlacementMove(un); err == nil {
		t.Fatal("an unattended request without the saved rule was granted")
	}
}

// Moving back to the fast tier stops at its recovery target, not at the
// smaller reserve, also when the space went after the scan saw it.
func TestMoveToPrimaryKeepsTheRecoveryTargetFree(t *testing.T) {
	f := newMoveFixture(t)
	f.rule.Direction = "to_primary"
	f.rule.Primary.Directories, f.rule.Secondary.Directories = f.rule.Secondary.Directories, f.rule.Primary.Directories
	var st unix.Statfs_t
	if err := unix.Statfs(f.primary, &st); err != nil {
		t.Fatal(err)
	}
	// More than the disk has free, so nothing may move.
	f.rule.RecoveryTargetBytes = int64(st.Blocks) * st.Bsize
	deps := f.deps(nil)
	deps.probe = func(path string, _ int) (string, int64, error) { return "fs:" + path, 1 << 60, nil }
	rep, err, _ := f.runWith(context.Background(), deps)
	if err != nil || rep.MovedFiles != 0 || !strings.Contains(rep.Stopped, "no room") {
		t.Fatalf("%+v %v", rep, err)
	}
	f.rule.RecoveryTargetBytes = 2
	if rep, err, _ = f.run(nil); err != nil || rep.MovedFiles != 3 {
		t.Fatalf("with room: %+v %v", rep, err)
	}
}
