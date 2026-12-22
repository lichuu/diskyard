package jobs_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

func pruneJobs(t *testing.T, st *store.Store) []domain.Job {
	t.Helper()
	list, err := st.ListJobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []domain.Job
	for _, j := range list {
		if j.Kind == "recycle.prune" {
			out = append(out, j)
		}
	}
	return out
}

// Turning a share's recycle bin on with a retention is enough for it to be
// emptied: a job is kept for it, follows the setting and goes with it.
func TestRecycleBinRetentionGetsAPruneJob(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	ctx := context.Background()
	if err := host.CreateFolder(ctx, []string{"/srv"}, "/srv/docs", "root", "users", "0775"); err != nil {
		t.Fatal(err)
	}
	sh, _, err := st.SaveShare(ctx, host, domain.Share{
		Name: "docs", Path: "/srv/docs",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic, RecycleBin: true, RecycleRetentionDays: 14},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.SyncRecycleJobs(ctx); err != nil {
		t.Fatal(err)
	}
	got := pruneJobs(t, st)
	if len(got) != 1 || got[0].Schedule != jobs.RecycleJobSchedule || !got[0].Enabled || string(got[0].Spec) != `{"shareName":"docs","olderThanDays":14}` {
		t.Fatalf("jobs after turning the bin on: %+v", got)
	}
	// It runs and empties the bin.
	run, err := eng.Trigger(ctx, got[0].ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if fin := waitForRunFinish(t, st, got[0].ID, run.ID); fin.Status != "ok" || !strings.Contains(fin.Summary, "Removed 3") {
		t.Fatalf("run: %+v", fin)
	}

	// The user pauses it; a new retention keeps the pause.
	j := got[0]
	j.Enabled = false
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	sh.SMB.RecycleRetentionDays = 30
	if sh, _, err = st.SaveShare(ctx, host, sh, false); err != nil {
		t.Fatal(err)
	}
	_ = eng.SyncRecycleJobs(ctx)
	if got = pruneJobs(t, st); len(got) != 1 || got[0].Enabled || !strings.Contains(string(got[0].Spec), `"olderThanDays":30`) || !strings.Contains(got[0].Name, "30 days") {
		t.Fatalf("after a new retention: %+v", got)
	}

	// Keep forever (0), as V1 did: no job.
	sh.SMB.RecycleRetentionDays = 0
	if _, _, err = st.SaveShare(ctx, host, sh, false); err != nil {
		t.Fatal(err)
	}
	_ = eng.SyncRecycleJobs(ctx)
	if got = pruneJobs(t, st); len(got) != 0 {
		t.Fatalf("a bin kept forever has a prune job: %+v", got)
	}
}

// A prune job the user made for a share stays the only one.
func TestRecycleBinJobLeavesTheUsersOwnJob(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	ctx := context.Background()
	if err := host.CreateFolder(ctx, []string{"/srv"}, "/srv/docs", "root", "users", "0775"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SaveShare(ctx, host, domain.Share{
		Name: "docs", Path: "/srv/docs",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic, RecycleBin: true, RecycleRetentionDays: 14},
	}, true); err != nil {
		t.Fatal(err)
	}
	own := domain.Job{ID: "mine", Name: "Mine", Kind: "recycle.prune", Schedule: "0 1 * * *", Enabled: true, Spec: json.RawMessage(`{"shareName":"docs","olderThanDays":7}`)}
	if err := st.UpsertJob(ctx, own); err != nil {
		t.Fatal(err)
	}
	if err := eng.SyncRecycleJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if got := pruneJobs(t, st); len(got) != 1 || got[0].ID != "mine" {
		t.Fatalf("jobs: %+v", got)
	}
}

func TestRecycleSyncPreservesExistingJobs(t *testing.T) {
	for _, test := range []string{"user prune with mixed case", "unrelated job with the generated ID", "report on a managed job"} {
		t.Run(test, func(t *testing.T) {
			eng, st, host, _ := newTestJobsEnv(t)
			ctx := t.Context()
			sh, _, err := st.SaveShare(ctx, host, domain.Share{
				Name: "MediaTest", Path: "/srv/media",
				SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic, RecycleBin: true, RecycleRetentionDays: 14},
			}, true)
			if err != nil {
				t.Fatal(err)
			}
			id := "recycle-bin-" + sh.ID
			switch test {
			case "user prune with mixed case":
				own := domain.Job{ID: "mine", Name: "Mine", Kind: "recycle.prune", Schedule: "0 1 * * *", Enabled: true, Spec: json.RawMessage(`{"shareName":"mediatest","olderThanDays":7}`)}
				if err := st.UpsertJob(ctx, own); err != nil {
					t.Fatal(err)
				}
				run, err := eng.Trigger(ctx, own.ID, "manual")
				if err != nil {
					t.Fatal(err)
				}
				if fin := waitForRunFinish(t, st, own.ID, run.ID); fin.Status != "ok" {
					t.Fatal(fin.Summary)
				}
				if err := eng.SyncRecycleJobs(ctx); err != nil {
					t.Fatal(err)
				}
				if jobs := pruneJobs(t, st); len(jobs) != 1 || jobs[0].ID != own.ID {
					t.Fatal("created duplicate prune job for the same share")
				}
			case "unrelated job with the generated ID":
				own := domain.Job{ID: id, Name: "Mine", Kind: "backup.verify", Schedule: "0 1 * * *", Spec: json.RawMessage(`{"repo":"/srv/backups"}`)}
				if err := st.UpsertJob(ctx, own); err != nil {
					t.Fatal(err)
				}
				if err := eng.SyncRecycleJobs(ctx); err == nil {
					t.Error("job ID conflict was not reported")
				}
				if got, err := st.GetJob(ctx, id); err != nil || got.Kind != own.Kind || got.Name != own.Name || string(got.Spec) != string(own.Spec) {
					t.Errorf("existing job was overwritten: %v %v", got, err)
				}
			case "report on a managed job":
				if err := eng.SyncRecycleJobs(ctx); err != nil {
					t.Fatal(err)
				}
				j := pruneJobs(t, st)[0]
				j.Spec = json.RawMessage(`{"shareName":"MediaTest","olderThanDays":14,"report":{"type":"healthchecks","url":"https://example.invalid/ping","hasToken":true}}`)
				if err := st.UpsertJob(ctx, j); err != nil {
					t.Fatal(err)
				}
				sh.SMB.RecycleRetentionDays = 30
				if _, _, err := st.SaveShare(ctx, host, sh, false); err != nil {
					t.Fatal(err)
				}
				if err := eng.SyncRecycleJobs(ctx); err != nil {
					t.Fatal(err)
				}
				updated := pruneJobs(t, st)[0]
				if !strings.Contains(string(updated.Spec), `"olderThanDays":30`) || !strings.Contains(string(updated.Spec), `"url":"https://example.invalid/ping"`) || !strings.Contains(string(updated.Spec), `"hasToken":true`) {
					t.Errorf("report lost after changing retention: %s", updated.Spec)
				}
			}
		})
	}
}
