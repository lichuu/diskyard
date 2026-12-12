package jobs

import (
	"context"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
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
	job.Schedule = "invalid"
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := e.Reload(ctx); err == nil {
		t.Fatal("invalid schedule accepted")
	}
	if got := len(e.cron.Entries()); got != 1 {
		t.Fatalf("invalid reload left %d schedules, want 1", got)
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
