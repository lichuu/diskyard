package jobs_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// A scrub whose time comes while the parity sync of the same array runs
// waits for it and then runs, instead of failing on a busy array.
func TestStorageJobsOnOneArrayTakeTurns(t *testing.T) {
	env := newRestartEnv(t)
	env.host.SetStorageOpTime(700 * time.Millisecond)
	ctx := context.Background()
	sync := env.job(t, domain.Job{ID: "sync", Kind: "maint.snapraid.sync", Enabled: true})
	scrub := env.job(t, domain.Job{ID: "scrub", Kind: "maint.scrub", Enabled: true, Spec: json.RawMessage(`{"kind":"snapraid","pool":"snapraid"}`)})
	eng := env.engine(t)
	for _, id := range []string{sync.ID, scrub.ID} {
		if _, err := eng.Trigger(ctx, id, "schedule"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(150 * time.Millisecond)
	}
	eventually(t, "both runs", 20*time.Second, func() bool {
		for _, id := range []string{sync.ID, scrub.ID} {
			if r := env.runs(t, id); len(r) != 1 || r[0].Status == "running" {
				return false
			}
		}
		return true
	})
	for _, id := range []string{sync.ID, scrub.ID} {
		if r := env.runs(t, id)[0]; r.Status != "ok" {
			t.Errorf("%s = %s: %s", id, r.Status, r.Summary)
		}
	}
	text, _ := env.st.GetJobRunLog(ctx, env.runs(t, scrub.ID)[0].ID)
	if !strings.Contains(text, "Waiting for the parity sync") {
		t.Errorf("the scrub does not say what it waited for:\n%s", text)
	}
}
