//go:build linux

package driver

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// Scheduled runs whose job carries a person's standing consent to close the
// folder: they close it only when there is something to move, give it back
// on every way out, and are skipped, not failed, when a file stays open.

// countingAccess counts how often the folder was closed and given back.
type countingAccess struct {
	acquired, released int
	hold               time.Duration
	releaseErr         error
}

func (a *countingAccess) Acquire(context.Context) (func() error, error) {
	a.acquired++
	return func() error {
		time.Sleep(a.hold)
		a.released++
		return a.releaseErr
	}, nil
}

func closingDeps(f *moveFixture, access exclusiveAccess, fault func(string)) placementMoveDeps {
	d := f.deps(fault)
	d.access, d.closes = access, true
	return d
}

func TestPlacementClosingRunClosesNothingForNothing(t *testing.T) {
	f := newMoveFixture(t)
	for rel := range f.want {
		f.age(t, rel, time.Hour)
	}
	job := f.job()
	job.MinAge = 24 * time.Hour
	acc := &countingAccess{}
	rep, err := runPlacementMove(context.Background(), job, closingDeps(f, acc, nil))
	if !errors.Is(err, ErrPlacementNothingToMove) || acc.acquired != 0 {
		t.Fatalf("err %v, closed %d times", err, acc.acquired)
	}
	if got := f.onSecondary(t); len(got) != 0 {
		t.Fatalf("moved %v", got)
	}
	var log bytes.Buffer
	if err := reportPlacementMove(&log, true, rep, err); err != nil || !strings.Contains(log.String(), "Result: nothing to move; the folder was not closed") {
		t.Fatalf("report %v %q", err, log.String())
	}

	// The same files old enough: the folder closes once and opens again.
	job.MinAge = 0
	acc.hold = 20 * time.Millisecond
	rep, err = runPlacementMove(context.Background(), job, closingDeps(f, acc, nil))
	if err != nil || acc.acquired != 1 || acc.released != 1 || rep.MovedFiles != 3 {
		t.Fatalf("err %v, closed %d, opened %d, report %+v", err, acc.acquired, acc.released, rep)
	}
	if rep.ClosedMs < 20 {
		t.Fatalf("closed for %d ms, want at least the 20 it was held", rep.ClosedMs)
	}
	f.checkVisible(t)
}

// An earlier handoff left in the journal is work too: the folder closes to
// finish it even when no new file is old enough.
func TestPlacementClosingRunFinishesEarlierHandoffs(t *testing.T) {
	f := newMoveFixture(t)
	for rel := range f.want {
		f.age(t, rel, time.Hour)
	}
	if _, _, crashed := f.run(crashAt("after publish", 1)); crashed == nil {
		t.Fatal("never reached the crash point")
	}
	job := f.job()
	job.MinAge = 24 * time.Hour
	acc := &countingAccess{}
	rep, err := runPlacementMove(context.Background(), job, closingDeps(f, acc, nil))
	if err != nil || acc.acquired != 1 || rep.ReconciledHandoffs != 1 {
		t.Fatalf("err %v, closed %d, report %+v", err, acc.acquired, rep)
	}
	f.checkVisible(t)
}

// A file a client keeps open: the window waits its drain time, forces
// nothing, puts the view and shares back, and the run is skipped.
func TestPlacementClosingRunSkipsWhenAFileStaysOpen(t *testing.T) {
	f := newMoveFixture(t)
	busy := busyReport(func(r *AccessReport) *AccessCategory { return &r.Processes }, AccessItem{Kind: "process_open", PID: 1})
	g, host, _ := newTestGate(t, viewReport(), busy)
	w := placementWindow{gate: g, target: gateTarget(), approval: gateApproval()}
	rep, err := runPlacementMove(context.Background(), f.job(), closingDeps(f, w, nil))
	var refused *PlacementGateRefusal
	if !errors.As(err, &refused) || !refused.Busy || !refused.Changed || refused.RestoreErr != nil {
		t.Fatalf("got %v", err)
	}
	assertAsBefore(t, g, host)
	if got := f.onSecondary(t); len(got) != 0 {
		t.Fatalf("moved %v", got)
	}
	var log bytes.Buffer
	if err := reportPlacementMove(&log, true, rep, err); err != nil || !strings.Contains(log.String(), "Result: skipped, a file was still open:") {
		t.Fatalf("report %v %q", err, log.String())
	}
	// A manual move reports the refusal as it is; and a window that could
	// not be put back is a failure, never a skip.
	if err := reportPlacementMove(&bytes.Buffer{}, false, rep, refused); err == nil {
		t.Fatal("a manual move's refusal was swallowed")
	}
	refused.RestoreErr = errors.New("smbd would not reload")
	if err := reportPlacementMove(&bytes.Buffer{}, true, rep, refused); err == nil {
		t.Fatal("a window left closed was reported as skipped")
	}
}

// Cancelled in the middle of a move: the handoff in progress stops, the
// window gives the folder back, and clients see every file as before.
func TestPlacementClosingRunCancelledRestores(t *testing.T) {
	f := newMoveFixture(t)
	g, host, _ := newTestGate(t)
	w := placementWindow{gate: g, target: gateTarget(), approval: gateApproval()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err, crashed := f.runWith(ctx, closingDeps(f, w, func(p string) {
		if p == "after copy" {
			cancel()
		}
	}))
	if crashed != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v crashed %v", err, crashed)
	}
	assertAsBefore(t, g, host)
	if ev := auditEvents(t, g); len(ev) == 0 || ev[len(ev)-1] != "released" {
		t.Fatalf("gate events %v", ev)
	}
	f.checkVisible(t)
	if _, err, _ := f.run(nil); err != nil {
		t.Fatalf("a run after the cancel: %v", err)
	}
	f.checkVisible(t)
}

// A scheduled request with the job's consent brings its own window, kept
// apart from a manual move's; only a run that closes the folder takes it.
func TestPlacementScheduledWindowIsItsOwn(t *testing.T) {
	h := NewLinux()
	saved := &domain.SavedPlacement{State: "active", Rule: placementTestRule()}
	manual := moveReq(3)
	manual.Placement.Saved, manual.Placement.DisconnectClients = saved, true
	manual.Placement.Window = &domain.PlacementWindow{ApprovedBy: "admin", ApprovedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if err := h.grantPlacementMove(manual); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.placementMoveAccess("01RULE", true, true).(checkOnlyAccess); !ok {
		t.Fatal("a scheduled run took a manual move's window")
	}
	sched := unattendedReq(4, 24)
	sched.Placement.Saved, sched.Placement.DisconnectClients, sched.Placement.StopNFSv3Exports = saved, true, true
	if err := h.grantPlacementMove(sched); err == nil {
		t.Fatal("a scheduled request that closes the folder was granted without a window")
	}
	sched.Placement.Window = &domain.PlacementWindow{ApprovedBy: "alice", ApprovedAt: "2026-12-01T03:00:00Z"}
	if err := h.grantPlacementMove(sched); err != nil {
		t.Fatal(err)
	}
	if g, _ := h.placement.grant("01RULE"); g.approval.ApprovedBy != "admin" || g.saved.Revision != 4 {
		t.Fatalf("the manual grant changed: %+v", g)
	}
	g, ok := h.placement.grant(scheduledGrantKey("01RULE"))
	if !ok || g.approval.ApprovedBy != "alice" || !g.approval.StopNFSv3Exports || !g.window() {
		t.Fatalf("scheduled grant %+v", g)
	}
	if _, ok := h.placementMoveAccess("01RULE", true, true).(placementWindow); !ok {
		t.Fatal("a scheduled run with consent did not take its window")
	}
	if _, ok := h.placementMoveAccess("01RULE", true, false).(checkOnlyAccess); !ok {
		t.Fatal("a scheduled run without consent took a window")
	}
}

// --- NFSv4 delegations before a closing run decides what is idle ---

// recallingAccess is a window over the fixture's rule: it counts closings,
// as countingAccess, and recalls through a test gate (placementGate's
// recallIdle) before it is taken, noting what it was asked for.
type recallingAccess struct {
	countingAccess
	g      *placementGate
	target PlacementGateTarget
	asked  [][]placementBranchFile
}

func (a *recallingAccess) recallIdle(ctx context.Context, files []placementBranchFile) bool {
	a.asked = append(a.asked, files)
	return a.g.recallIdle(ctx, a.target, files)
}

// delegationFixture: every file of the fixture is an hour old, report.pdf
// two days, so a run with a minimum age of a day has report.pdf to move and
// nothing else. The view shows each file as a file of its own; holds says
// which branch files a process has open: an NFSv4 delegation (nfsd keeps the
// file open in the view, so mergerfs keeps the branch file open) for as long
// as host.delegs has it, or an application for good.
type delegationFixture struct {
	f      *moveFixture
	host   *fakeGateHost
	acc    *recallingAccess
	view   map[string]fileKey // by relative path
	branch map[string]fileKey
	app    map[string]bool // held open by an application
}

func newDelegationFixture(t *testing.T) *delegationFixture {
	t.Helper()
	f := newMoveFixture(t)
	for rel := range f.want {
		f.age(t, rel, time.Hour)
	}
	f.age(t, "done/report.pdf", 48*time.Hour)
	g, host, _ := newTestGate(t)
	target := gateTarget()
	target.Rule.Rule = f.rule
	d := &delegationFixture{f: f, host: host, acc: &recallingAccess{g: g, target: target},
		view: map[string]fileKey{}, branch: map[string]fileKey{}, app: map[string]bool{}}
	host.nfsFiles, host.delegs = map[string]fileKey{}, map[fileKey]bool{}
	i := uint64(0)
	for rel := range f.want {
		i++
		d.view[rel] = fileKey{unix.Mkdev(0, 60), 1000 + i}
		host.nfsFiles[filepath.Join("/srv/imports", rel)] = d.view[rel]
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(f.primary, rel), &st); err != nil {
			t.Fatal(err)
		}
		d.branch[rel] = fileKey{uint64(st.Dev), st.Ino}
	}
	return d
}

func (d *delegationFixture) delegate(rel string) { d.host.delegs[d.view[rel]] = true }

func (d *delegationFixture) busy(ctx context.Context) (map[fileKey]string, error) {
	out, err := testBusy(ctx)
	if err != nil {
		return nil, err
	}
	for rel, k := range d.view {
		if d.host.delegs[k] || d.app[rel] {
			out[d.branch[rel]] = "open"
		}
	}
	return out, nil
}

func (d *delegationFixture) run(t *testing.T) (*PlacementMoveReport, error) {
	t.Helper()
	deps := closingDeps(d.f, d.acc, nil)
	deps.busy, deps.recallSettle = d.busy, 50*time.Millisecond
	job := d.f.job()
	job.MinAge = 24 * time.Hour
	return runPlacementMove(context.Background(), job, deps)
}

// A file only a delegation holds open is recalled through the view before
// the run decides, and moves: the folder closes once.
func TestPlacementClosingRunRecallsDelegationsFirst(t *testing.T) {
	d := newDelegationFixture(t)
	d.delegate("done/report.pdf")
	d.delegate("done/disk.img") // too new to move: not recalled
	rep, err := d.run(t)
	if err != nil || d.acc.acquired != 1 || rep.MovedFiles != 1 {
		t.Fatalf("err %v, closed %d, report %+v", err, d.acc.acquired, rep)
	}
	if want := []string{"/srv/imports/done/report.pdf"}; !slices.Equal(d.host.recalled, want) {
		t.Errorf("recalled %v, want %v", d.host.recalled, want)
	}
	if len(d.acc.asked) != 1 || len(d.acc.asked[0]) != 1 || d.acc.asked[0][0] != (placementBranchFile{d.f.primary, "done/report.pdf"}) {
		t.Errorf("asked %v", d.acc.asked)
	}
	if !d.host.delegs[d.view["done/disk.img"]] {
		t.Error("a file with nothing due was recalled")
	}
	if got := d.f.onSecondary(t); !slices.Equal(got, []string{"done/report.pdf"}) {
		t.Errorf("moved %v", got)
	}
}

// A file an application has open stays busy, delegation or not, and a run
// with nothing else to do closes nothing.
func TestPlacementClosingRunKeepsReallyOpenFiles(t *testing.T) {
	d := newDelegationFixture(t)
	d.app["done/report.pdf"] = true
	_, err := d.run(t)
	if !errors.Is(err, ErrPlacementNothingToMove) || d.acc.acquired != 0 || len(d.host.recalled) != 0 {
		t.Fatalf("err %v, closed %d, recalled %v", err, d.acc.acquired, d.host.recalled)
	}
	// Delegated and open: the recall is asked, the file stays open.
	d.delegate("done/report.pdf")
	_, err = d.run(t)
	if !errors.Is(err, ErrPlacementNothingToMove) || d.acc.acquired != 0 || len(d.host.recalled) != 1 {
		t.Fatalf("err %v, closed %d, recalled %v", err, d.acc.acquired, d.host.recalled)
	}
	if got := d.f.onSecondary(t); len(got) != 0 {
		t.Fatalf("moved %v", got)
	}
}

// Nothing due at all: nothing is recalled, even with delegations.
func TestPlacementClosingRunRecallsNothingForNothing(t *testing.T) {
	d := newDelegationFixture(t)
	d.f.age(t, "done/report.pdf", time.Hour)
	for rel := range d.view {
		d.delegate(rel)
	}
	if _, err := d.run(t); !errors.Is(err, ErrPlacementNothingToMove) || len(d.acc.asked) != 0 || d.host.reads != 0 {
		t.Fatalf("err %v, asked %v, %d readings of the states", err, d.acc.asked, d.host.reads)
	}
}

// A recall that cannot be made (a file not in the view, a view that is not
// mounted) is no error of the run's: it goes on as without it.
func TestPlacementClosingRunRecallFailureIsNoError(t *testing.T) {
	d := newDelegationFixture(t)
	d.delegate("done/report.pdf")
	delete(d.host.nfsFiles, "/srv/imports/done/report.pdf")
	if _, err := d.run(t); !errors.Is(err, ErrPlacementNothingToMove) || d.acc.acquired != 0 {
		t.Fatalf("err %v, closed %d", err, d.acc.acquired)
	}
	// The view not mounted: nothing is opened under the client path.
	d.host.nfsFiles["/srv/imports/done/report.pdf"] = d.view["done/report.pdf"]
	d.host.mounted = false
	if _, err := d.run(t); !errors.Is(err, ErrPlacementNothingToMove) || len(d.host.recalled) != 0 {
		t.Fatalf("err %v, recalled %v", err, d.host.recalled)
	}
}

// Through a pool over the disks too, where the client may have the file.
func TestPlacementClosingRunRecallsThroughAPool(t *testing.T) {
	d := newDelegationFixture(t)
	d.host.pools = []placementPool{{Mount: "/mnt/pool", Dev: 77, Dirs: []string{d.f.primary}, Shown: []string{"/mnt/pool/imports"}}}
	k := fileKey{unix.Mkdev(0, 77), 1}
	d.host.nfsFiles["/mnt/pool/imports/done/report.pdf"] = k
	d.view["done/report.pdf"] = k // the client holds it in the pool
	d.delegate("done/report.pdf")
	rep, err := d.run(t)
	if err != nil || rep.MovedFiles != 1 || !slices.Equal(d.host.recalled, []string{"/mnt/pool/imports/done/report.pdf"}) {
		t.Fatalf("err %v, report %+v, recalled %v", err, rep, d.host.recalled)
	}
}

// A run that does not close the folder recalls nothing, and the preview
// shows a delegated file as open.
func TestPlacementPreviewAndOpenRunsRecallNothing(t *testing.T) {
	d := newDelegationFixture(t)
	d.delegate("done/report.pdf")
	busy, err := d.busy(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	v, err := scanPlacement(context.Background(), d.f.rule, d.f.deps(nil).probe, busy)
	if err != nil {
		t.Fatalf("preview %v", err)
	}
	if !slices.ContainsFunc(v.Skipped, func(f domain.PlacementFinding) bool { return f.Code == "open" }) {
		t.Errorf("the preview does not show the file as open: %+v", v.Skipped)
	}
	deps := d.f.deps(nil)
	deps.access, deps.busy = d.acc, d.busy
	job := d.f.job()
	job.MinAge = 24 * time.Hour
	if _, err := runPlacementMove(context.Background(), job, deps); err != nil || len(d.acc.asked) != 0 || d.acc.acquired != 1 {
		t.Fatalf("err %v, asked %v, acquired %d", err, d.acc.asked, d.acc.acquired)
	}
}

func TestPlacementClosingRunFailsIfFolderStaysClosed(t *testing.T) {
	f := newMoveFixture(t)
	acc := &countingAccess{releaseErr: errors.New("failed to reopen view")}
	rep, err := runPlacementMove(context.Background(), f.job(), closingDeps(f, acc, nil))
	if rep.MovedFiles != 3 || acc.released != 1 || len(rep.Blocked) != 1 {
		t.Fatalf("unexpected move: %+v, releases %d", rep, acc.released)
	}
	var log bytes.Buffer
	if got := reportPlacementMove(&log, true, rep, err); !errors.Is(got, acc.releaseErr) {
		t.Fatalf("job was not failed with the reopening error: %v, %s", got, log.String())
	}
}

func TestPlacementWindowNeedsARecordableApprovalTime(t *testing.T) {
	req := moveReq(3)
	req.Placement.Saved = &domain.SavedPlacement{State: "active", Rule: placementTestRule()}
	req.Placement.DisconnectClients = true
	for _, offset := range []string{"+24:00", "-24:00", "+24:30", "-25:00"} {
		h := NewLinux()
		req.Placement.Window = &domain.PlacementWindow{ApprovedBy: "admin", ApprovedAt: "2026-12-01T03:00:00" + offset}
		if err := h.grantPlacementMove(req); err == nil {
			t.Errorf("granted a window with offset %s", offset)
		}
		if _, ok := h.placement.grant(req.Placement.RuleID); ok {
			t.Errorf("remembered invalid consent for %s", offset)
		}
	}
	req.Placement.Window.ApprovedAt = "2026-12-01T03:00:00-05:00"
	if err := NewLinux().grantPlacementMove(req); err != nil {
		t.Fatal(err)
	}
}
