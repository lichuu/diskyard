package jobs

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/robfig/cron/v3"
)

func TestFailedReloadPreservesRunningSchedule(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	job := domain.Job{ID: "night", Name: "night", Kind: "backup.restic", Spec: []byte(`{"paths":["/srv/media"],"repo":"local"}`), Enabled: true, Schedule: "0 2 * * *"}
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(st, driver.NewMock(), nil)
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer e.Stop()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := e.Reload(canceled); err == nil {
		t.Fatal("expected canceled read")
	}
	if got := len(e.cron.Entries()); got != 1 {
		t.Fatalf("canceled reload left %d schedules, want 1", got)
	}
	for _, invalid := range []string{"invalid", "TZ=UTC"} {
		job.Schedule = invalid
		if err := e.ValidateJob(job); err == nil {
			t.Fatalf("ValidateJob took schedule %q", invalid)
		}
		if _, err := NextRuns(invalid, time.Now(), 1); err == nil {
			t.Fatalf("NextRuns took schedule %q", invalid)
		}
		if err := st.UpsertJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := e.Reload(ctx); err == nil {
			t.Fatalf("schedule %q accepted", invalid)
		}
		if got := len(e.cron.Entries()); got != 1 {
			t.Fatalf("invalid reload left %d schedules, want 1", got)
		}
	}
	job.Enabled = false
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := e.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(e.cron.Entries()); got != 0 {
		t.Fatalf("disabled job still scheduled: %d", got)
	}
}

// The scheduler's timers stand still while the machine sleeps, and do not
// follow a clock that is set. The schedule is built anew then, or each job
// starts late, a second time after its missed run was made up for.
func TestScheduleIsRebuiltAfterAClockJump(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	job := domain.Job{ID: "night", Name: "night", Kind: "backup.restic", Spec: []byte(`{"paths":["/srv/media"],"repo":"local"}`), Enabled: true, Schedule: "0 3 * * *"}
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(st, driver.NewMock(), nil)
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer e.Stop()
	schedule := func() *cron.Cron {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.cron
	}
	// jump makes the wall clock look as if it had moved by d more than the
	// time that passed.
	jump := func(d time.Duration) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.builtWall = e.builtWall.Add(-d)
	}
	for _, step := range []struct {
		by      time.Duration
		rebuilt bool
	}{{0, false}, {300 * time.Millisecond, false}, {2 * time.Hour, true}, {0, false}, {-2 * time.Hour, true}, {0, false}, {3 * time.Second, true}} {
		before := schedule()
		jump(step.by)
		e.checkStore(ctx)
		if got := schedule() != before; got != step.rebuilt {
			t.Errorf("clock moved by %s: schedule rebuilt = %v, want %v", step.by, got, step.rebuilt)
		}
		if n := len(schedule().Entries()); n != 1 {
			t.Fatalf("clock moved by %s: %d jobs scheduled, want 1", step.by, n)
		}
	}
	// Small steps add up.
	before := schedule()
	for range 5 {
		jump(300 * time.Millisecond)
		e.checkStore(ctx)
	}
	if schedule() == before {
		t.Error("five steps of 300 ms left the schedule as it was")
	}
}

// An edit that leaves the schedule out keeps it, and the scheduler keeps
// running the job; "" clears it and the scheduler drops the job; a new
// schedule is checked before it is saved.
func TestUpdateJobKeepsScheduleUnlessGiven(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	job := domain.Job{ID: "night", Name: "night", Kind: "backup.restic", Spec: []byte(`{"paths":["/srv/media"],"repo":"local","keepDaily":7}`), Enabled: true, Schedule: "0 2 * * *"}
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(st, driver.NewMock(), nil)
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer e.Stop()
	entries := func() int { return len(e.cron.Entries()) }
	if entries() != 1 {
		t.Fatalf("scheduled = %d, want 1", entries())
	}

	// Only the name and spec: schedule and pause state stay.
	j, err := e.UpdateJob(ctx, job.ID, JobChange{Name: new("nightly"), Spec: []byte(`{"paths":["/srv/media"],"repo":"local","keepDaily":9}`)})
	if err != nil {
		t.Fatal(err)
	}
	if j.Schedule != "0 2 * * *" || !j.Enabled || j.Name != "nightly" || entries() != 1 {
		t.Fatalf("partial edit: %+v, %d scheduled", j, entries())
	}
	// Nothing at all: everything stays.
	if j, err = e.UpdateJob(ctx, job.ID, JobChange{}); err != nil || j.Name != "nightly" || j.Schedule != "0 2 * * *" || !j.Enabled || !strings.Contains(string(j.Spec), `"keepDaily":9`) {
		t.Fatalf("empty edit: %+v err=%v", j, err)
	}
	// A spec of null is the same as none.
	if j, err = e.UpdateJob(ctx, job.ID, JobChange{Spec: []byte("null")}); err != nil || !strings.Contains(string(j.Spec), `"keepDaily":9`) {
		t.Fatalf("null spec: %+v err=%v", j, err)
	}
	// A blank name is refused, not kept or saved.
	if _, err := e.UpdateJob(ctx, job.ID, JobChange{Name: new("  ")}); !IsInvalid(err) {
		t.Fatalf("blank name: err=%v, want invalid", err)
	}
	// A new schedule is checked, then saved and scheduled.
	if _, err := e.UpdateJob(ctx, job.ID, JobChange{Schedule: new("61 * * * *")}); !IsInvalid(err) {
		t.Fatalf("bad schedule: err=%v, want invalid", err)
	}
	if j, err = e.UpdateJob(ctx, job.ID, JobChange{Schedule: new(" @daily ")}); err != nil || j.Schedule != "@daily" || entries() != 1 {
		t.Fatalf("new schedule: %+v err=%v, %d scheduled", j, err, entries())
	}
	// Pausing alone keeps the schedule; the scheduler drops the job until it resumes.
	if j, err = e.UpdateJob(ctx, job.ID, JobChange{Enabled: new(false)}); err != nil || j.Enabled || j.Schedule != "@daily" || entries() != 0 {
		t.Fatalf("pause: %+v err=%v, %d scheduled", j, err, entries())
	}
	if j, err = e.UpdateJob(ctx, job.ID, JobChange{Name: new("nightly")}); err != nil || j.Enabled || entries() != 0 {
		t.Fatalf("rename kept pause: %+v err=%v, %d scheduled", j, err, entries())
	}
	if j, err = e.UpdateJob(ctx, job.ID, JobChange{Enabled: new(true)}); err != nil || !j.Enabled || entries() != 1 {
		t.Fatalf("resume: %+v err=%v, %d scheduled", j, err, entries())
	}
	// "" clears it: the job runs only by hand.
	if j, err = e.UpdateJob(ctx, job.ID, JobChange{Schedule: new("")}); err != nil || j.Schedule != "" || !j.Enabled || entries() != 0 {
		t.Fatalf("cleared schedule: %+v err=%v, %d scheduled", j, err, entries())
	}
}

// A CLI edit can land before the web scheduler's next refresh. Fire the
// old cron callback directly to exercise that window without waiting.
func TestScheduleRechecksCurrentJob(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	j := domain.Job{ID: "night", Name: "night", Kind: "backup.restic", Spec: []byte(`{"paths":["/srv/media"],"repo":"local"}`), Enabled: true, Schedule: "@every 24h"}
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(st, driver.NewMock(), nil)
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer e.Stop()
	old := e.cron.Entries()[0].Job
	for _, schedule := range []string{"@every 48h", ""} {
		j.Schedule = schedule
		if err := st.UpsertJob(ctx, j); err != nil {
			t.Fatal(err)
		}
		old.Run()
		if runs, err := st.ListJobRuns(ctx, j.ID, 10); err != nil || len(runs) != 0 {
			t.Fatalf("obsolete schedule started a run after change to %q: %+v, %v", schedule, runs, err)
		}
	}
	if _, err := e.Trigger(ctx, j.ID, "catch-up"); err == nil {
		t.Fatal("stale catch-up ran a manual-only job")
	}
}

func TestWhileIdleFailsClosedOnReadError(t *testing.T) {
	st, err := store.Open(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine(st, nil, nil)
	st.Close()
	if err := e.WhileIdle("job", func() error {
		t.Fatal("edit ran when the status of other processes was unknown")
		return nil
	}); err == nil {
		t.Fatal("expected idle check to report the store failure")
	}
}

func TestRunRechecksRevisionWhenClaiming(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	j := domain.Job{ID: "night", Name: "night", Kind: "test", Enabled: true}
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(st, nil, nil)
	defer e.Stop()
	_, err = e.start(ctx, j.ID, "schedule", "", func(old domain.Job) (string, runFunc, error) {
		// Another process pauses the job between reading and claiming it.
		j.Enabled = false
		if err := st.UpsertJob(ctx, j); err != nil {
			t.Fatal(err)
		}
		return old.Kind, func(context.Context, io.Writer) (string, error) { return "stale", nil }, nil
	})
	if !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale run claim: %v", err)
	}
	if runs, err := st.ListJobRuns(ctx, j.ID, 10); err != nil || len(runs) != 0 {
		t.Fatalf("stale claim recorded a run: %+v, %v", runs, err)
	}
}
