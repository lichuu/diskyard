package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// The fixtures continue activation's machine: rule 01RULE is active, its view
// is mounted at /srv/imports over /mnt/fast/imports (primary) and
// /mnt/array/imports (secondary), /etc/fstab holds the line activation wrote,
// and both branches are the storage activation approved.

const operateViewLine = "/mnt/fast/imports:/mnt/array/imports /srv/imports fuse.mergerfs " +
	"allow_other,category.create=ff,minfreespace=16777216,moveonenospc=false,fsname=placement-01RULE,nofail," +
	"x-systemd.requires-mounts-for=/mnt/fast,x-systemd.requires-mounts-for=/mnt/array 0 0"

// operateEnv adds what drain and detach read to the activation fixtures: the
// view's control file, the branch contents and the handoff journal.
type operateEnv struct {
	*fakeEnv
	live       map[string][]string
	liveErr    error
	contents   map[string]placementContents
	handoffs   []HandoffRecord
	corrupt    []CorruptHandoff
	journalErr error
}

func (e *operateEnv) placementLiveBranches(clientPath string) ([]string, error) {
	return e.live[clientPath], e.liveErr
}

func (e *operateEnv) placementDirContents(dir string) placementContents { return e.contents[dir] }

func (e *operateEnv) placementHandoffs(string) ([]HandoffRecord, []CorruptHandoff, error) {
	return e.handoffs, e.corrupt, e.journalErr
}

func newOperateEnv() *operateEnv {
	env := &operateEnv{fakeEnv: activationEnv(),
		live: map[string][]string{"/srv/imports": {"/mnt/fast/imports=RW", "/mnt/array/imports=RW"}},
		contents: map[string]placementContents{
			"/mnt/fast/imports":  {Entries: 3, Files: 2, Bytes: 12 << 20, Examples: []string{"a.bin", "photos/b.jpg", "photos/"}},
			"/mnt/array/imports": {},
		},
	}
	env.files["/proc/mounts"] = placementTestMounts + "placement-01RULE /srv/imports fuse.mergerfs rw,allow_other 0 0\n"
	env.files["/etc/fstab"] = "UUID=1 / ext4 defaults 0 1\n" + operateViewLine + "\n"
	return env
}

func savedActive(env *operateEnv) *domain.SavedPlacement {
	return &domain.SavedPlacement{State: "active", Rule: placementTestRule(), ApprovedAssignments: []domain.ApprovedAssignment{
		env.observed["/mnt/fast/imports"].ApprovedAssignment, env.observed["/mnt/array/imports"].ApprovedAssignment,
	}}
}

func operateReq(action string, saved *domain.SavedPlacement) domain.StorageOpRequest {
	q := &domain.PlacementRequest{RuleID: "01RULE", Revision: 4, Saved: saved}
	if action == "drain" {
		q.KeepTier = "primary"
	}
	return domain.StorageOpRequest{Kind: "placement", Action: action, Placement: q}
}

// draining makes the fixture a rule draining to keep: the saved state, the
// fstab line and the control file all say so.
func (e *operateEnv) draining(keep string) *domain.SavedPlacement {
	s := savedActive(e)
	s.State, s.KeepTier = "draining", keep
	nc := map[string]string{"primary": "/mnt/array/imports", "secondary": "/mnt/fast/imports"}[keep]
	e.files["/etc/fstab"] = strings.Replace(e.files["/etc/fstab"], nc+" ", nc+"=NC ", 1)
	e.files["/etc/fstab"] = strings.Replace(e.files["/etc/fstab"], nc+":", nc+"=NC:", 1)
	for i, b := range e.live["/srv/imports"] {
		if strings.HasPrefix(b, nc+"=") {
			e.live["/srv/imports"][i] = nc + "=NC"
		}
	}
	return s
}

func undoScript(p domain.StoragePlan) string { return script(domain.StoragePlan{Steps: p.Undo}) }

// --- detach ---

func TestPlacementDetachPlan(t *testing.T) {
	env := newOperateEnv()
	p, err := plan(t, env, operateReq("detach", savedActive(env)))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if p.ConfirmPhrase != "detach /srv/imports" {
		t.Errorf("confirm phrase %q", p.ConfirmPhrase)
	}
	bind := "/mnt/fast/imports /srv/imports none bind,nofail,x-systemd.requires-mounts-for=/mnt/fast 0 0"
	wantScript(t, p, fmt.Sprintf(`
systemctl stop srv-imports.mount
checkempty /mnt/array/imports:
checkempty /srv/imports:
replace /etc/fstab: %s => %s
systemctl daemon-reload
systemctl start srv-imports.mount
verifybind /srv/imports: /mnt/fast/imports`, operateViewLine, bind))
	if got, want := undoScript(p), strings.TrimSpace(fmt.Sprintf(`
systemctl stop srv-imports.mount
replace /etc/fstab: %s => %s
systemctl daemon-reload
systemctl start srv-imports.mount
verifyview /srv/imports: placement-01RULE`, bind, operateViewLine)); got != want {
		t.Errorf("undo:\n%s\nwant:\n%s", got, want)
	}
	if v := p.Undo[len(p.Undo)-1]; v.NewText != "/mnt/fast/imports=RW:/mnt/array/imports=RW" {
		t.Errorf("undo verifies the view as %q", v.NewText)
	}
	if len(p.Mountpoints) != 1 || p.Mountpoints[0] != "/srv/imports" {
		t.Errorf("mountpoints %v", p.Mountpoints)
	}
	if !strings.Contains(strings.Join(p.Warnings, "\n"), "/srv/imports is /mnt/fast/imports mounted in its place") {
		t.Errorf("warnings do not say what the client path becomes: %v", p.Warnings)
	}

	// Without systemd the same plan unmounts and mounts from fstab.
	env.noSystemd = true
	p, err = plan(t, env, operateReq("detach", savedActive(env)))
	if err != nil {
		t.Fatalf("plan without systemd: %v", err)
	}
	wantScript(t, p, fmt.Sprintf(`
umount /srv/imports
checkempty /mnt/array/imports:
checkempty /srv/imports:
replace /etc/fstab: %s => %s
mount /srv/imports
verifybind /srv/imports: /mnt/fast/imports`, operateViewLine, bind))
	if got := undoScript(p); !strings.HasPrefix(got, "umount /srv/imports") || !strings.Contains(got, "mount /srv/imports\nverifyview") {
		t.Errorf("undo without systemd:\n%s", got)
	}
}

// When only the secondary branch holds files (and nothing is draining), that
// branch is what the client path becomes.
func TestPlacementDetachKeepsTheBranchThatHoldsTheFiles(t *testing.T) {
	env := newOperateEnv()
	env.contents["/mnt/array/imports"] = env.contents["/mnt/fast/imports"]
	env.contents["/mnt/fast/imports"] = placementContents{}
	p, err := plan(t, env, operateReq("detach", savedActive(env)))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	s := script(p)
	if !strings.Contains(s, "=> /mnt/array/imports /srv/imports none bind,nofail,x-systemd.requires-mounts-for=/mnt/array 0 0") ||
		!strings.Contains(s, "checkempty /mnt/fast/imports:") || !strings.Contains(s, "verifybind /srv/imports: /mnt/array/imports") {
		t.Errorf("plan:\n%s", s)
	}
	// Both empty: the first kept branch stays.
	env.contents["/mnt/array/imports"] = placementContents{}
	p, err = plan(t, env, operateReq("detach", savedActive(env)))
	if err != nil || !strings.Contains(script(p), "verifybind /srv/imports: /mnt/fast/imports") {
		t.Errorf("empty rule: %v\n%s", err, script(p))
	}
}

// A draining rule detaches onto its kept tier, and its undo puts back the
// draining view, NC branch and all.
func TestPlacementDetachOfADrainingRule(t *testing.T) {
	env := newOperateEnv()
	env.contents["/mnt/array/imports"] = env.contents["/mnt/fast/imports"]
	env.contents["/mnt/fast/imports"] = placementContents{}
	saved := env.draining("secondary")
	p, err := plan(t, env, operateReq("detach", saved))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	drainLine := strings.Replace(operateViewLine, "/mnt/fast/imports:", "/mnt/fast/imports=NC:", 1)
	if !strings.Contains(script(p), "replace /etc/fstab: "+drainLine+" => /mnt/array/imports /srv/imports none bind") {
		t.Errorf("plan:\n%s", script(p))
	}
	if v := p.Undo[len(p.Undo)-1]; v.Op != "verifyview" || v.NewText != "/mnt/fast/imports=NC:/mnt/array/imports=RW" {
		t.Errorf("undo verifies %+v", v)
	}
}

func TestPlacementDetachRefusals(t *testing.T) {
	cases := []struct {
		name   string
		change func(*operateEnv, *domain.StorageOpRequest)
		want   []string
	}{
		{name: "no saved rule", change: func(_ *operateEnv, r *domain.StorageOpRequest) { r.Placement.Saved = nil },
			want: []string{"carries none"}},
		{name: "a draft has no view", change: func(_ *operateEnv, r *domain.StorageOpRequest) { r.Placement.Saved.State = "draft" },
			want: []string{"recorded draft", "no view to detach"}},
		{name: "draining without a kept tier", change: func(_ *operateEnv, r *domain.StorageOpRequest) { r.Placement.Saved.State = "draining" },
			want: []string{"without the tier it keeps"}},
		{name: "view not mounted", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.files["/proc/mounts"] = placementTestMounts
		}, want: []string{"no view is mounted at /srv/imports"}},
		{name: "something else mounted there", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.files["/proc/mounts"] = placementTestMounts + "/dev/sdq1 /srv/imports ext4 rw 0 0\n"
		}, want: []string{"mounted as ext4"}},
		{name: "another rule's view", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.files["/proc/mounts"] = placementTestMounts + "placement-02RULE /srv/imports fuse.mergerfs rw 0 0\n"
		}, want: []string{"names itself placement-02RULE"}},
		{name: "fstab line changed", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.files["/etc/fstab"] = strings.Replace(e.files["/etc/fstab"], "minfreespace=16777216", "minfreespace=1", 1)
		}, want: []string{"/etc/fstab does not mount /srv/imports", "minfreespace=1"}},
		{name: "fstab line gone", change: func(e *operateEnv, _ *domain.StorageOpRequest) { e.files["/etc/fstab"] = "" },
			want: []string{"no line for it"}},
		{name: "view serves branches in another order", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.live["/srv/imports"] = []string{"/mnt/array/imports=RW", "/mnt/fast/imports=RW"}
		}, want: []string{"shows branches"}},
		{name: "view serves a branch in another mode", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.live["/srv/imports"] = []string{"/mnt/fast/imports=RW", "/mnt/array/imports=NC"}
		}, want: []string{"shows branches", "/mnt/array/imports=NC"}},
		{name: "control file does not answer", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.liveErr = errors.New("transport endpoint is not connected")
		}, want: []string{"control file"}},
		{name: "branch is another disk now", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			o := e.observed["/mnt/array/imports"]
			o.FSUUID = "ffffffff-2222-4333-8444-000000000000"
			e.observed["/mnt/array/imports"] = o
		}, want: []string{"/mnt/array/imports is not the approved storage", "ffffffff-2222"}},
		{name: "branch has no approved storage", change: func(_ *operateEnv, r *domain.StorageOpRequest) {
			r.Placement.Saved.ApprovedAssignments = r.Placement.Saved.ApprovedAssignments[:1]
		}, want: []string{"no approved storage recorded for its secondary branch"}},
		{name: "unfinished handoff", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.handoffs = []HandoffRecord{recordAt(PhaseCopied)}
		}, want: []string{"incoming/clip.mkv is copied, not finished"}},
		{name: "retained recovery copy", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.handoffs = []HandoffRecord{recordAt(PhaseRetired)}
		}, want: []string{"incoming/clip.mkv still has its recovery copy kept"}},
		{name: "aborted handoff not dealt with", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.handoffs = []HandoffRecord{recordAt(PhaseAborted)}
		}, want: []string{"is aborted, not finished"}},
		{name: "unreadable journal record", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.corrupt = []CorruptHandoff{{Path: "x/y.bin", File: "/var/lib/diskyard/placement-handoffs/01RULE/handoff-x.json", Problem: "bad json"}}
		}, want: []string{"unreadable journal record handoff-x.json holds x/y.bin"}},
		{name: "journal cannot be read", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.journalErr = errors.New("permission denied")
		}, want: []string{"handoff journal", "permission denied"}},
		{name: "files on both tiers", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.contents["/mnt/array/imports"] = placementContents{Entries: 2, Files: 2, Bytes: 3 << 20, Examples: []string{"old/one.iso", "old/two.iso"}}
		}, want: []string{"would no longer be visible", "secondary branch /mnt/array/imports holds 2 files (3.0 MiB): old/one.iso, old/two.iso", "drain the rule"}},
		{name: "only an empty folder on the other tier", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.contents["/mnt/array/imports"] = placementContents{Entries: 1, Examples: []string{"empty/"}}
		}, want: []string{"0 files (0 bytes) and 1 other entries: empty/"}},
		{name: "many files are counted beyond the examples", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			ex := make([]string, placementExamples)
			for i := range ex {
				ex[i] = fmt.Sprintf("f%02d", i)
			}
			e.contents["/mnt/array/imports"] = placementContents{Entries: 25, Files: 25, Bytes: 25, Examples: ex}
		}, want: []string{"f00, f01", "f09 and 15 more"}},
		{name: "draining rule whose departing tier still holds files", change: func(e *operateEnv, r *domain.StorageOpRequest) {
			r.Placement.Saved = e.draining("secondary")
			e.contents["/mnt/array/imports"] = placementContents{Entries: 1, Files: 1, Bytes: 10, Examples: []string{"new.txt"}}
		}, want: []string{"leave only /mnt/array/imports", "primary branch /mnt/fast/imports holds 2 files", "move these files to the secondary tier first"}},
		{name: "branch cannot be read through", change: func(e *operateEnv, _ *domain.StorageOpRequest) {
			e.contents["/mnt/array/imports"] = placementContents{Problem: "/mnt/array/imports/locked: permission denied"}
		}, want: []string{"could not be read through", "permission denied"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newOperateEnv()
			req := operateReq("detach", savedActive(env))
			tc.change(env, &req)
			p, err := plan(t, env, req)
			if err == nil {
				t.Fatalf("planned anyway:\n%s", script(p))
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %v\nwant it to say %q", err, w)
				}
			}
		})
	}

	// A machine that cannot read what a view serves refuses rather than
	// detaching blind.
	env := newOperateEnv()
	if _, err := plan(t, env.fakeEnv, operateReq("detach", savedActive(env))); err == nil || !strings.Contains(err.Error(), "cannot read what a placement view serves") {
		t.Errorf("blind machine: %v", err)
	}
}

// Between plan and run the branches are read again: a file that arrived on
// the departing branch in between makes the plan no longer safe to run.
func TestPlacementDetachRevalidatesBeforeRun(t *testing.T) {
	env := newOperateEnv()
	sp := newStoragePlans()
	req := operateReq("detach", savedActive(env))
	p, err := sp.make(env, req)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	env.contents["/mnt/array/imports"] = placementContents{Entries: 1, Files: 1, Bytes: 1, Examples: []string{"late.txt"}}
	if _, err := sp.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err == nil ||
		!strings.Contains(err.Error(), "late.txt") {
		t.Fatalf("take after a file arrived: %v", err)
	}
}

// --- drain ---

func TestPlacementDrainPlan(t *testing.T) {
	env := newOperateEnv()
	env.contents["/mnt/array/imports"] = placementContents{Entries: 2, Files: 2, Bytes: 5 << 20, Examples: []string{"a.iso", "b.iso"}}
	p, err := plan(t, env, operateReq("drain", savedActive(env)))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	drainLine := strings.Replace(operateViewLine, "/mnt/array/imports ", "/mnt/array/imports=NC ", 1)
	wantScript(t, p, fmt.Sprintf(`
replace /etc/fstab: %s => %s
systemctl daemon-reload
branches /srv/imports: /mnt/fast/imports:/mnt/array/imports=NC
verifyview /srv/imports: placement-01RULE`, operateViewLine, drainLine))
	if v := p.Steps[len(p.Steps)-1]; v.NewText != "/mnt/fast/imports=RW:/mnt/array/imports=NC" {
		t.Errorf("verify expects %q", v.NewText)
	}
	if got, want := undoScript(p), strings.TrimSpace(fmt.Sprintf(`
branches /srv/imports: /mnt/fast/imports:/mnt/array/imports
replace /etc/fstab: %s => %s
systemctl daemon-reload
verifyview /srv/imports: placement-01RULE`, drainLine, operateViewLine)); got != want {
		t.Errorf("undo:\n%s\nwant:\n%s", got, want)
	}
	if p.ConfirmPhrase != "drain /srv/imports" {
		t.Errorf("confirm phrase %q", p.ConfirmPhrase)
	}
	w := strings.Join(p.Warnings, "\n")
	if !strings.Contains(w, "moves no file") || !strings.Contains(w, "secondary branch /mnt/array/imports still holds 2 files (5.0 MiB): a.iso, b.iso") {
		t.Errorf("warnings: %v", p.Warnings)
	}

	// Keeping the secondary tags the primary NC; tiers with their own floors
	// keep them, written in the per-branch form.
	env = newOperateEnv()
	rule := placementTestRule()
	rule.Secondary.ReserveBytes = 8 << 20
	saved := savedActive(env)
	saved.Rule = rule
	v, err := placementViewFor(rule, "01RULE", env.version, env.files["/proc/mounts"])
	if err != nil {
		t.Fatalf("view: %v", err)
	}
	env.files["/etc/fstab"] = v.fstabLine() + "\n"
	req := operateReq("drain", saved)
	req.Placement.KeepTier = "secondary"
	p, err = plan(t, env, req)
	if err != nil {
		t.Fatalf("plan per-branch floors: %v", err)
	}
	if !strings.Contains(script(p), "branches /srv/imports: /mnt/fast/imports=NC,16777216:/mnt/array/imports=RW,8388608") {
		t.Errorf("per-branch floors:\n%s", script(p))
	}
}

func TestPlacementDrainRefusals(t *testing.T) {
	env := newOperateEnv()
	if _, err := plan(t, env, operateReq("drain", env.draining("primary"))); err == nil || !strings.Contains(err.Error(), "already draining to its primary tier") {
		t.Errorf("drain of a draining rule: %v", err)
	}
	env = newOperateEnv()
	single := savedActive(env)
	single.Rule.Secondary = nil
	single.Rule.Direction = "off"
	if _, err := plan(t, env, operateReq("drain", single)); err == nil {
		t.Error("a single-tier rule was drained")
	}
	env = newOperateEnv()
	env.files["/proc/mounts"] = placementTestMounts
	if _, err := plan(t, env, operateReq("drain", savedActive(env))); err == nil || !strings.Contains(err.Error(), "no view is mounted") {
		t.Errorf("drain without a view: %v", err)
	}
	// A departing tier that cannot be read is reported, not hidden: drain
	// itself moves nothing, so it still plans.
	env = newOperateEnv()
	env.contents["/mnt/array/imports"] = placementContents{Problem: "permission denied"}
	p, err := plan(t, env, operateReq("drain", savedActive(env)))
	if err != nil || !strings.Contains(strings.Join(p.Warnings, "\n"), "what it still holds is unknown: permission denied") {
		t.Errorf("unreadable departing tier: %v %v", err, p.Warnings)
	}
}

// --- the hosts ---

func TestPlacementPauseAndResumeAreNotPlans(t *testing.T) {
	hosts := map[string]placementPlanner{"linux": NewLinux(), "mock": NewMock()}
	for _, action := range []string{"pause", "resume"} {
		req := domain.StorageOpRequest{Kind: "placement", Action: action, Placement: &domain.PlacementRequest{RuleID: "8f3a", Revision: 2}}
		for host, planner := range hosts {
			p, err := planner.PlanStorageOp(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), "changes no storage") || p.PlanID != "" {
				t.Errorf("%s %s: %v %+v", host, action, err, p)
			}
		}
	}
}

// The demo machine mounts no view, so it has none to drain or detach, and
// says so instead of planning.
func TestPlacementDetachOnTheDemoMachine(t *testing.T) {
	m := NewMock()
	saved := &domain.SavedPlacement{State: "active", Rule: domain.PlacementRule{
		ClientPath: "/srv/media-view",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/media"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/media"}, ReserveBytes: 16 << 20},
		Direction:  "off",
	}}
	for _, action := range []string{"detach", "drain"} {
		req := operateReq(action, saved)
		p, err := m.PlanStorageOp(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "no view is mounted at /srv/media-view") || p.PlanID != "" {
			t.Errorf("demo %s: %v %+v", action, err, p)
		}
	}
}

// --- the steps ---

func TestPlacementBindProblem(t *testing.T) {
	stat := func(devs map[string][2]uint64) func(string, *unix.Stat_t) error {
		return func(p string, st *unix.Stat_t) error {
			d, ok := devs[p]
			if !ok {
				return os.ErrNotExist
			}
			st.Dev, st.Ino = d[0], d[1]
			return nil
		}
	}
	same := stat(map[string][2]uint64{"/srv/imports": {8, 2}, "/mnt/fast/imports": {8, 2}})
	bound := activationMountinfo[:strings.Index(activationMountinfo, "61 ")] + "62 1 8:1 /imports /srv/imports rw shared:31 - ext4 /dev/nvme0n1 rw\n"
	if err := placementBindProblem(bound, "/srv/imports", "/mnt/fast/imports", same); err != nil {
		t.Errorf("a correct bind was refused: %v", err)
	}
	if err := placementBindProblem(activationMountinfo, "/srv/imports", "/mnt/fast/imports", same); err == nil || !strings.Contains(err.Error(), "still a merged view") {
		t.Errorf("view still mounted: %v", err)
	}
	gone := activationMountinfo[:strings.Index(activationMountinfo, "61 ")]
	if err := placementBindProblem(gone, "/srv/imports", "/mnt/fast/imports", same); err == nil || !strings.Contains(err.Error(), "empty folder") {
		t.Errorf("nothing mounted: %v", err)
	}
	other := stat(map[string][2]uint64{"/srv/imports": {8, 3}, "/mnt/fast/imports": {8, 2}})
	if err := placementBindProblem(bound, "/srv/imports", "/mnt/fast/imports", other); err == nil || !strings.Contains(err.Error(), "another folder") {
		t.Errorf("wrong folder: %v", err)
	}
}

func TestPlacementViewBranchesProblemModes(t *testing.T) {
	want := []string{"/a=RW", "/b=NC"}
	if err := placementViewBranchesProblem("/v", want, []string{"/a=RW", "/b=NC"}, nil); err != nil {
		t.Errorf("matching modes refused: %v", err)
	}
	if err := placementViewBranchesProblem("/v", want, []string{"/a=RW,16777216", "/b=NC,8388608"}, nil); err != nil {
		t.Errorf("modes with floors refused: %v", err)
	}
	if err := placementViewBranchesProblem("/v", want, []string{"/a=RW", "/b=RW"}, nil); err == nil {
		t.Error("a branch still taking new files was accepted as NC")
	}
	if err := placementViewBranchesProblem("/v", want, []string{"/a", "/b=NC"}, nil); err != nil {
		t.Errorf("a branch without a printed mode is RW: %v", err)
	}
	// Plain directories compare directories only, as activation's check does.
	if err := placementViewBranchesProblem("/v", []string{"/a", "/b"}, []string{"/a=RW", "/b=NC"}, nil); err != nil {
		t.Errorf("activation-style check: %v", err)
	}
}

func TestReadPlacementContents(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	empty := readPlacementContents(dir)
	if empty.Entries != 0 || empty.Problem != "" {
		t.Fatalf("empty dir: %+v", empty)
	}
	must(checkPlacementEmpty(dir))

	must(os.MkdirAll(filepath.Join(dir, "b/deep"), 0o755))
	must(os.MkdirAll(filepath.Join(dir, "a-empty"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "b/deep/z.bin"), make([]byte, 300), 0o644))
	must(os.WriteFile(filepath.Join(dir, "c.txt"), []byte("hello"), 0o644))
	outside := t.TempDir()
	must(os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0o644))
	must(os.Symlink(outside, filepath.Join(dir, "link")))

	c := readPlacementContents(dir)
	if c.Problem != "" {
		t.Fatalf("walk: %s", c.Problem)
	}
	// a-empty, b, b/deep, b/deep/z.bin, c.txt, link: the link is an entry,
	// not followed.
	if c.Entries != 6 || c.Files != 2 || c.Bytes != 305 {
		t.Errorf("contents %+v", c)
	}
	want := "b/deep/z.bin, c.txt, link, a-empty/, b/, b/deep/"
	if got := strings.Join(c.Examples, ", "); got != want {
		t.Errorf("examples %q, want %q", got, want)
	}
	if err := checkPlacementEmpty(dir); err == nil || !strings.Contains(err.Error(), "2 files") {
		t.Errorf("checkempty on a full branch: %v", err)
	}
	if err := checkPlacementEmpty(filepath.Join(dir, "missing")); err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Errorf("checkempty on a missing folder: %v", err)
	}
	// A link where the branch should be is not walked through.
	if c := readPlacementContents(filepath.Join(dir, "link")); c.Problem == "" {
		t.Errorf("walked through a link: %+v", c)
	}
}

func TestPlacementHandoffsOnTheAgent(t *testing.T) {
	if _, _, err := (linuxStorageEnv{}).placementHandoffs("01RULE"); err == nil || !strings.Contains(err.Error(), "no state directory") {
		t.Errorf("no state dir: %v", err)
	}
	state := t.TempDir()
	env := linuxStorageEnv{stateDir: state}
	u, c, err := env.placementHandoffs("01RULE")
	if err != nil || len(u)+len(c) != 0 {
		t.Fatalf("no journal yet: %v %v %v", u, c, err)
	}
	if _, err := os.Stat(placementJournalDir(state, "01RULE")); !os.IsNotExist(err) {
		t.Errorf("looking made the journal directory: %v", err)
	}
	j := openJournal(t, placementJournalDir(state, "01RULE"))
	rec := handoffRecord("op-1", "incoming/a.bin")
	rec.RuleID = "01RULE"
	walkTo(t, j, rec, PhaseRetired)
	done := handoffRecord("op-2", "incoming/b.bin")
	done.RuleID = "01RULE"
	walkTo(t, j, done, PhaseReleased)
	u, c, err = env.placementHandoffs("01RULE")
	if err != nil || len(c) != 0 || len(u) != 1 || u[0].OpID != "op-1" || u[0].Phase != PhaseRetired {
		t.Fatalf("journal read: %+v %+v %v", u, c, err)
	}
	if _, _, err := env.placementHandoffs("../x"); err == nil {
		t.Error("a rule id that is a path was used to find a journal")
	}
}

// --- after a restart ---

func TestPlacementViewFindings(t *testing.T) {
	rule := func(cp string) domain.PlacementRule {
		r := placementTestRule()
		r.ClientPath = cp
		return r
	}
	mounts := `placement-r1 /srv/a fuse.mergerfs rw 0 0
placement-r2 /srv/b fuse.mergerfs rw 0 0
placement-r3 /srv/c fuse.mergerfs rw 0 0
placement-r4 /srv/d fuse.mergerfs rw 0 0
placement-r5 /srv/e fuse.mergerfs rw 0 0
`
	live := map[string][]string{
		"/srv/a": {"/mnt/fast/imports=RW", "/mnt/array/imports=RW"}, // active, as recorded
		"/srv/b": {"/mnt/fast/imports=RW", "/mnt/array/imports=NC"}, // paused, but NC
		"/srv/c": {"/mnt/fast/imports=RW", "/mnt/array/imports=NC"}, // draining to primary, as recorded
		"/srv/d": {"/mnt/fast/imports=RW", "/mnt/array/imports=RW"}, // draining, but still RW
		"/srv/e": {"/mnt/fast/imports=RW", "/mnt/other/imports=RW"}, // other branches
	}
	read := func(cp string) ([]string, error) {
		if cp == "/srv/f" {
			return nil, errors.New("not connected")
		}
		return live[cp], nil
	}
	recs := []PlacementActivationRecord{
		{ID: "r1", State: "active", Rule: rule("/srv/a")},
		{ID: "r2", State: "paused", Rule: rule("/srv/b")},
		{ID: "r3", State: "draining", KeepTier: "primary", Rule: rule("/srv/c")},
		{ID: "r4", State: "draining", KeepTier: "primary", Rule: rule("/srv/d")},
		{ID: "r5", State: "active", Rule: rule("/srv/e")},
		{ID: "r6", State: "paused", Rule: rule("/srv/f")}, // not mounted: activation's finding
	}
	got := PlacementViewFindings(recs, mounts, read)
	if len(got) != 3 {
		t.Fatalf("findings: %v", got)
	}
	for i, id := range []string{"r2", "r4", "r5"} {
		if !strings.Contains(got[i], "rule "+id+" ") || !strings.Contains(got[i], "not serving what was recorded") {
			t.Errorf("finding %d: %q", i, got[i])
		}
	}
	// The paused rule whose view is gone is still reported, by the
	// activation findings that look at the mount table.
	if f := PlacementActivationFindings(recs, mounts); len(f) != 1 || !strings.Contains(f[0], "r6") {
		t.Errorf("activation findings: %v", f)
	}
	// A view whose control file does not answer is reported.
	mounts += "placement-r6 /srv/f fuse.mergerfs rw 0 0\n"
	if got := PlacementViewFindings(recs, mounts, read); len(got) != 4 || !strings.Contains(got[3], "control file") {
		t.Errorf("unanswering view: %v", got)
	}
}

// The mover's empty working folder is not a file of the user's: a branch
// holding only that is empty. One that still keeps a recovery copy is not.
func TestReadPlacementContentsIgnoresTheEmptyWorkingFolder(t *testing.T) {
	dir := t.TempDir()
	area := filepath.Join(dir, placementPrivateName)
	for _, sub := range []string{placementStagingName, placementRecoveryName} {
		if err := os.MkdirAll(filepath.Join(area, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if c := readPlacementContents(dir); c.Problem != "" || c.Entries != 0 {
		t.Fatalf("a branch with only the empty working folder: %+v", c)
	}
	if err := os.WriteFile(filepath.Join(area, placementRecoveryName, "op1"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := readPlacementContents(dir); c.Entries == 0 {
		t.Fatalf("a kept recovery copy was not counted: %+v", c)
	}
	// A folder of that name with something else in it is not the mover's.
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, placementPrivateName, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if c := readPlacementContents(other); c.Entries == 0 {
		t.Fatalf("a foreign folder of that name was ignored: %+v", c)
	}
}
