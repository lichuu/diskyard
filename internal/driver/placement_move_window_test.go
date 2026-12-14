//go:build linux

package driver

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// Scheduled runs whose job carries a person's standing consent to close the
// folder: they close it only when there is something to move, give it back
// on every way out, and are skipped, not failed, when a file stays open.

// countingAccess counts how often the folder was closed and given back.
type countingAccess struct {
	acquired, released int
	hold               time.Duration
}

func (a *countingAccess) Acquire(context.Context) (func() error, error) {
	a.acquired++
	return func() error {
		time.Sleep(a.hold)
		a.released++
		return nil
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
