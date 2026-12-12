package migrate

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// A V1 mirror whose source path does not match any V1 share must never be
// mapped by basename onto an unrelated share (which could sync the wrong
// directory with up to 1000 deletes). It must be skipped from both the report
// and the persisted plan with an actionable warning.
func TestV1MirrorNeverGuessesShareByBasename(t *testing.T) {
	ctx := context.Background()
	v1Dir := writeV1Config(t, map[string]any{
		"share_roots": []string{"/srv", "/mnt/other"},
		"mirrors": []map[string]any{
			{
				"name":        "other-photos",
				"source":      "/mnt/other/photos",
				"destination": "b2:bucket/other-photos",
				"mode":        "mirror",
				"schedule":    map[string]any{"at": "03:00"},
			},
			{
				"name":        "real-photos",
				"source":      "/srv/photos",
				"destination": "b2:bucket/photos",
				"mode":        "copy",
				"schedule":    map[string]any{"at": "04:00"},
			},
		},
	})
	writeTestFile(t, filepath.Join(v1Dir, "state.json"), `{
		"revision": 1,
		"shares": [{"name": "photos", "path": "/srv/photos", "smb": {"enabled": true, "access": "private", "users": {"alice": "rw"}}}]
	}`, 0o600)

	rep := analyze(t, v1Dir)
	if _, ok := reportJob(rep, "v1-mirror-other-photos"); ok {
		t.Fatalf("unmatched mirror /mnt/other/photos was migrated instead of skipped: %+v", rep.Jobs)
	}
	for _, pj := range rep.plan.jobs {
		if pj.job.ID == "v1-mirror-other-photos" {
			t.Fatalf("unmatched mirror entered planned jobs: %+v", pj)
		}
	}
	jm, ok := reportJob(rep, "v1-mirror-real-photos")
	if !ok || !jm.Job.Enabled {
		t.Fatalf("exact-match mirror without excludes should stay enabled, got ok=%v job=%+v", ok, jm.Job)
	}
	joined := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{`Mirror "other-photos"`, "/mnt/other/photos", "skipped"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected warning mentioning %q, got:\n%s", want, joined)
		}
	}

	// Verify actual persisted SQLite jobs match the safe plan.
	dbDir := t.TempDir()
	st, err := store.Open(filepath.Join(dbDir, "diskyard.db"), filepath.Join(dbDir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	root := t.TempDir()
	if _, err := ApplyV1WithOptions(ctx, ApplyOptions{
		Options:   Options{V1Dir: v1Dir, SambaInclude: filepath.Join(root, "s.conf"), NFSExports: filepath.Join(root, "e")},
		Store:     st,
		BackupDir: filepath.Join(dbDir, "backups"),
		DBPath:    filepath.Join(dbDir, "diskyard.db"),
	}); err != nil {
		t.Fatalf("ApplyV1WithOptions: %v", err)
	}
	stored, err := st.ListJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0].ID != "v1-mirror-real-photos" || !stored[0].Enabled {
		t.Fatalf("persisted jobs = %+v, want only enabled v1-mirror-real-photos", stored)
	}
}

// V1 excludes (such as private/**) cannot be enforced by V2 mirror.rclone or
// backup.restic. Migrating them enabled would upload or back up excluded files,
// so they must be left disabled in both report and persisted SQLite store with
// clear warnings.
func TestV1ExcludesDisableMirrorsAndBackups(t *testing.T) {
	ctx := context.Background()
	v1Dir := writeV1Config(t, map[string]any{
		"mirrors": []map[string]any{
			{
				"name":        "photos-excluded",
				"source":      "/srv/photos",
				"destination": "b2:bucket/photos",
				"mode":        "copy",
				"excludes":    []string{"private/**"},
				"schedule":    map[string]any{"at": "03:00"},
			},
		},
		"backups": []map[string]any{
			{
				"name":       "restic-excluded",
				"kind":       "restic",
				"repository": "/mnt/repo1",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:00"},
					"sources":  []map[string]any{{"path": "/srv/photos"}},
					"excludes": []string{"private/**"},
				},
			},
			{
				"name":       "restic-excludefile",
				"kind":       "restic",
				"repository": "/mnt/repo2",
				"job": map[string]any{
					"schedule":     map[string]any{"at": "02:15"},
					"sources":      []map[string]any{{"path": "/srv/photos"}},
					"exclude_file": "/etc/diskyard/restic.exclude",
				},
			},
			{
				"name":       "restic-monthly",
				"kind":       "restic",
				"repository": "/mnt/repo3",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:30"},
					"sources":  []map[string]any{{"path": "/srv/photos"}},
					"retention": map[string]any{
						"keep_daily":   7,
						"keep_monthly": 12,
					},
				},
			},
			{
				"name":       "restic-clean",
				"kind":       "restic",
				"repository": "/mnt/repo4",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:45"},
					"sources":  []map[string]any{{"path": "/srv/photos"}},
					"retention": map[string]any{
						"keep_daily":  7,
						"keep_weekly": 4,
						"prune_on":    "daily",
					},
				},
			},
		},
	})
	writeTestFile(t, filepath.Join(v1Dir, "state.json"), `{
		"revision": 1,
		"shares": [{"name": "photos", "path": "/srv/photos", "smb": {"enabled": true, "access": "private", "users": {"alice": "rw"}}}]
	}`, 0o600)

	rep := analyze(t, v1Dir)
	mustBeDisabled := []string{
		"v1-mirror-photos-excluded",
		"v1-backup-restic-excluded",
		"v1-backup-restic-excludefile",
		"v1-backup-restic-monthly",
	}
	for _, id := range mustBeDisabled {
		jm, ok := reportJob(rep, id)
		if !ok {
			t.Fatalf("expected job %s in report; warnings=%v", id, rep.Warnings)
		}
		if jm.Job.Enabled {
			t.Fatalf("job %s must be disabled in report", id)
		}
	}
	if jm, ok := reportJob(rep, "v1-backup-restic-clean"); !ok || !jm.Job.Enabled {
		t.Fatalf("clean restic backup should remain enabled: ok=%v job=%+v", ok, jm.Job)
	}

	joined := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{
		`Mirror "photos-excluded"`,
		"private/**",
		`Backup "restic-excluded"`,
		`Backup "restic-excludefile"`,
		`Backup "restic-monthly"`,
		"left disabled",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected warning mentioning %q, got:\n%s", want, joined)
		}
	}
	formatted := FormatReport(rep)
	if !strings.Contains(formatted, "[disabled - review required]") {
		t.Fatalf("FormatReport did not clearly mark disabled jobs:\n%s", formatted)
	}

	// Apply and verify actual persisted SQLite rows.
	dbDir := t.TempDir()
	st, err := store.Open(filepath.Join(dbDir, "diskyard.db"), filepath.Join(dbDir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	root := t.TempDir()
	if _, err := ApplyV1WithOptions(ctx, ApplyOptions{
		Options:   Options{V1Dir: v1Dir, SambaInclude: filepath.Join(root, "s.conf"), NFSExports: filepath.Join(root, "e")},
		Store:     st,
		BackupDir: filepath.Join(dbDir, "backups"),
		DBPath:    filepath.Join(dbDir, "diskyard.db"),
	}); err != nil {
		t.Fatalf("ApplyV1WithOptions: %v", err)
	}
	stored, err := st.ListJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]domain.Job{}
	for _, j := range stored {
		byID[j.ID] = j
	}
	for _, id := range mustBeDisabled {
		j, ok := byID[id]
		if !ok {
			t.Fatalf("expected persisted job %s", id)
		}
		assertNeedsReview(t, st, j)
		if j.Enabled {
			t.Fatalf("persisted job %s must be disabled in SQLite", id)
		}
	}
	if !byID["v1-backup-restic-clean"].Enabled {
		t.Fatal("persisted clean restic backup should remain enabled")
	}
}

// Replication conversions (both keep-all and tiered retention) must be persisted
// disabled in SQLite so V2 does not prune snapshots before the admin reviews
// keepOnCopy.
func TestV1ReplicationPersistsDisabledPendingReview(t *testing.T) {
	ctx := context.Background()
	v1Dir := writeV1Config(t, map[string]any{
		"replications": []map[string]any{
			{
				"share":  "photos",
				"target": map[string]any{"dataset": "backup/photos"},
			},
			{
				"share":  "docs",
				"target": map[string]any{"dataset": "backup/docs"},
				"keep":   map[string]any{"daily": 7, "weekly": 4, "monthly": 6},
			},
		},
	})
	writeTestFile(t, filepath.Join(v1Dir, "state.json"), `{
		"revision": 1,
		"shares": [
			{"name": "photos", "path": "/srv/photos", "smb": {"enabled": true, "access": "private", "users": {"alice": "rw"}}},
			{"name": "docs", "path": "/srv/docs", "smb": {"enabled": true, "access": "private", "users": {"alice": "rw"}}}
		]
	}`, 0o600)

	dbDir := t.TempDir()
	st, err := store.Open(filepath.Join(dbDir, "diskyard.db"), filepath.Join(dbDir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	root := t.TempDir()
	res, err := ApplyV1WithOptions(ctx, ApplyOptions{
		Options:   Options{V1Dir: v1Dir, SambaInclude: filepath.Join(root, "s.conf"), NFSExports: filepath.Join(root, "e")},
		Store:     st,
		BackupDir: filepath.Join(dbDir, "backups"),
		DBPath:    filepath.Join(dbDir, "diskyard.db"),
	})
	if err != nil {
		t.Fatalf("ApplyV1WithOptions: %v", err)
	}
	stored, err := st.ListJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 {
		t.Fatalf("expected 2 persisted replication jobs, got %d: %+v", len(stored), stored)
	}
	for _, j := range stored {
		assertNeedsReview(t, st, j)
		if j.Enabled {
			t.Fatalf("persisted replication job %s must be disabled until retention is reviewed", j.ID)
		}
	}
	joined := strings.Join(res.Report.Warnings, "\n")
	for _, want := range []string{`Replication for share "photos"`, `Replication for share "docs"`, "keepOnCopy=14", "keepOnCopy=17", "left disabled"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected warning mentioning %q, got:\n%s", want, joined)
		}
	}
}

// addJob must keep report and persisted plan in sync: if either side is
// disabled, both are disabled; invalid jobs and duplicate IDs are excluded from
// both.
func TestAddJobSyncsDisabledAndRejectsInvalid(t *testing.T) {
	rep := &MigrationReport{}
	plan := &migrationPlan{usedIDs: map[string]bool{}, validator: jobs.NewEngine(nil, nil, nil)}
	spec, _ := json.Marshal(map[string]any{"shareName": "photos", "remoteName": "b2", "destPath": "p", "mode": "copy"})
	reportJobCopy := domain.Job{ID: "j1", Name: "Mirror 1", Kind: "mirror.rclone", Schedule: "0 3 * * *", Enabled: false, Spec: spec}
	plannedJobCopy := domain.Job{ID: "j1", Name: "Mirror 1", Kind: "mirror.rclone", Schedule: "0 3 * * *", Enabled: true, Spec: spec}

	if !addJob(rep, plan, JobMigration{V1Kind: "mirror", Job: reportJobCopy}, plannedJob{job: plannedJobCopy}) {
		t.Fatal("expected valid job to be added")
	}
	if rep.Jobs[0].Job.Enabled || plan.jobs[0].job.Enabled {
		t.Fatalf("addJob failed to propagate disabled flag to both report (%v) and plan (%v)", rep.Jobs[0].Job.Enabled, plan.jobs[0].job.Enabled)
	}

	// Duplicate ID rejected from both report and plan.
	if addJob(rep, plan, JobMigration{V1Kind: "mirror", Job: reportJobCopy}, plannedJob{job: reportJobCopy}) {
		t.Fatal("duplicate job ID should be rejected")
	}
	if len(rep.Jobs) != 1 || len(plan.jobs) != 1 {
		t.Fatalf("expected 1 job after duplicate rejection, got report=%d plan=%d", len(rep.Jobs), len(plan.jobs))
	}

	// Invalid spec rejected from both report and plan.
	bad := domain.Job{ID: "j2", Name: "Bad Mirror", Kind: "mirror.rclone", Schedule: "0 3 * * *", Enabled: true, Spec: json.RawMessage(`{}`)}
	if addJob(rep, plan, JobMigration{V1Kind: "mirror", Job: bad}, plannedJob{job: bad}) {
		t.Fatal("invalid job should be rejected")
	}
	if len(rep.Jobs) != 1 || len(plan.jobs) != 1 {
		t.Fatalf("expected 1 job after invalid rejection, got report=%d plan=%d", len(rep.Jobs), len(plan.jobs))
	}
}

func assertNeedsReview(t *testing.T, st *store.Store, j domain.Job) {
	t.Helper()
	engine := jobs.NewEngine(st, nil, nil)
	if _, err := engine.Trigger(t.Context(), j.ID, "manual"); err == nil || !strings.Contains(err.Error(), "migrationReview") {
		t.Fatalf("manual run of %s: %v", j.ID, err)
	}
	if _, err := engine.Trigger(t.Context(), j.ID, "schedule"); err == nil || !strings.Contains(err.Error(), "migrationReview") {
		t.Fatalf("scheduled run of %s: %v", j.ID, err)
	}
	if _, err := engine.SetEnabled(t.Context(), j.ID, true); err == nil || !strings.Contains(err.Error(), "migrationReview") {
		t.Fatalf("resume of %s: %v", j.ID, err)
	}

	change := jobs.JobChange{Name: j.Name, Schedule: j.Schedule, Enabled: true, Spec: j.Spec}
	if _, err := engine.UpdateJob(t.Context(), j.ID, change); err == nil || !strings.Contains(err.Error(), "migrationReview") {
		t.Fatalf("unreviewed edit of %s: %v", j.ID, err)
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(j.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	delete(spec, "migrationReview")
	change.Spec, _ = json.Marshal(spec)
	got, err := engine.UpdateJob(t.Context(), j.ID, change)
	if err != nil || !got.Enabled || got.ID != j.ID {
		t.Fatalf("reviewed edit of %s: %+v, %v", j.ID, got, err)
	}
}

func jobMigrationReview(t *testing.T, j domain.Job) string {
	t.Helper()
	var spec map[string]any
	if err := json.Unmarshal(j.Spec, &spec); err != nil {
		t.Fatalf("unmarshal spec for %s: %v", j.ID, err)
	}
	s, _ := spec["migrationReview"].(string)
	return s
}

// Mixed local + SSH pull, mixed local + LVM, hooks, require_content, lossy
// pruning, and missing/malformed inputs must never leave a partial or altered
// backup job enabled. Pure non-runnable jobs must be skipped, faithful jobs
// must stay enabled, and imported hooks must never be executed.
func TestV1BackupSourceHooksPruningAndMissingInputSafety(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	hookSentinel := filepath.Join(tmp, "hook-ran")
	emptyEnv := filepath.Join(tmp, "empty.env")
	writeTestFile(t, emptyEnv, "B2_ACCOUNT_ID=abc\n", 0o600)

	v1Dir := writeV1Config(t, map[string]any{
		"backups": []map[string]any{
			// 1. Confirmed bug: mixed local + SSH pull source -> disabled with migrationReview.
			{
				"name":       "mixed-pull",
				"kind":       "restic",
				"repository": "/mnt/repo-mixed-pull",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:00"},
					"sources": []map[string]any{
						{"path": "/srv/photos"},
						{"pull": "root@app.example:/var/lib/app", "into": "/var/lib/diskyard/pull/app"},
					},
				},
			},
			// 2. Mixed local + LVM snapshot -> carried over, stays enabled.
			{
				"name":       "mixed-lvm",
				"kind":       "restic",
				"repository": "/mnt/repo-mixed-lvm",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:05"},
					"sources": []map[string]any{
						{"path": "/srv/photos"},
						{"lvm_snapshot": "vg0/vm-101"},
					},
				},
			},
			// 3. Before & after hooks -> carried over and enabled, NEVER executed by the migration.
			{
				"name":       "with-hooks",
				"kind":       "restic",
				"repository": "/mnt/repo-hooks",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:10"},
					"sources":  []map[string]any{{"path": "/srv/photos"}},
					"before":   [][]string{{"/bin/sh", "-c", "touch " + hookSentinel}},
					"after":    [][]string{{"/bin/sh", "-c", "touch " + hookSentinel}},
				},
			},
			// 4. require_content on local path -> disabled with migrationReview.
			{
				"name":       "require-content",
				"kind":       "restic",
				"repository": "/mnt/repo-req",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:15"},
					"sources":  []map[string]any{{"path": "/mnt/external", "require_content": true}},
				},
			},
			// 5. Pruning: retention without prune_on (V1 never freed space) -> stays enabled.
			{
				"name":       "prune-never",
				"kind":       "restic",
				"repository": "/mnt/repo-prune-never",
				"job": map[string]any{
					"schedule":  map[string]any{"at": "02:20"},
					"sources":   []map[string]any{{"path": "/srv/photos"}},
					"retention": map[string]any{"keep_daily": 7, "keep_weekly": 4},
				},
			},
			// 6. Pruning: weekday-only prune_on -> stays enabled.
			{
				"name":       "prune-weekly",
				"kind":       "restic",
				"repository": "/mnt/repo-prune-weekly",
				"job": map[string]any{
					"schedule":  map[string]any{"at": "02:25"},
					"sources":   []map[string]any{{"path": "/srv/photos"}},
					"retention": map[string]any{"keep_daily": 7, "prune_on": "sun"},
				},
			},
			// 7. Pruning: daily prune_on with custom max_unused -> stays enabled.
			{
				"name":       "prune-max-unused",
				"kind":       "restic",
				"repository": "/mnt/repo-prune-unused",
				"job": map[string]any{
					"schedule":  map[string]any{"at": "02:30"},
					"sources":   []map[string]any{{"path": "/srv/photos"}},
					"retention": map[string]any{"keep_daily": 7, "prune_on": "daily", "max_unused": "50%"},
				},
			},
			// 8. Missing/malformed source entries mixed with valid path -> disabled.
			{
				"name":       "mixed-bad-sources",
				"kind":       "restic",
				"repository": "/mnt/repo-bad-src",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:35"},
					"sources": []map[string]any{
						{"path": "/srv/photos"},
						{},
						{"path": "/srv/docs", "pull": "root@app:/docs"},
						{"path": "relative/dir"},
					},
				},
			},
			// 9. Missing password in configured env_file -> both backup & verify disabled.
			{
				"name":       "missing-pw",
				"kind":       "restic",
				"repository": "/mnt/repo-missing-pw",
				"env_file":   emptyEnv,
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:40"},
					"sources":  []map[string]any{{"path": "/srv/photos"}},
					"verify":   map[string]any{"schedule": map[string]any{"at": "05:00"}},
				},
			},
			// 10. Pure SSH pull -> skipped (no runnable sources).
			{
				"name":       "only-pull",
				"kind":       "restic",
				"repository": "/mnt/repo-only-pull",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:45"},
					"sources":  []map[string]any{{"pull": "root@app:/var/backups"}},
				},
			},
			// 11. Pure LVM + SSH pull -> the LVM volume is backed up, held for the pull.
			{
				"name":       "only-lvm-pull",
				"kind":       "restic",
				"repository": "/mnt/repo-only-lvm",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:50"},
					"sources": []map[string]any{
						{"lvm_snapshot": "vg0/vm-102"},
						{"pull": "root@app:/etc"},
					},
				},
			},
			// 12. Empty sources / ambiguous-only / relative-only -> skipped.
			{
				"name":       "no-sources",
				"kind":       "restic",
				"repository": "/mnt/repo-empty",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:55"},
					"sources":  []map[string]any{},
				},
			},
			{
				"name":       "only-ambiguous",
				"kind":       "restic",
				"repository": "/mnt/repo-ambig",
				"job": map[string]any{
					"schedule": map[string]any{"at": "02:56"},
					"sources":  []map[string]any{{"path": "/srv/photos", "pull": "root@app:/photos"}},
				},
			},
			// 13. Faithful jobs that CAN run identically -> stay enabled!
			{
				"name":       "faithful-plain",
				"kind":       "restic",
				"repository": "/mnt/repo-faithful-plain",
				"job": map[string]any{
					"schedule": map[string]any{"at": "03:00"},
					"sources":  []map[string]any{{"path": "/srv/photos"}},
				},
			},
			{
				"name":       "faithful-daily-prune",
				"kind":       "restic",
				"repository": "/mnt/repo-faithful-prune",
				"job": map[string]any{
					"schedule":  map[string]any{"at": "03:15"},
					"sources":   []map[string]any{{"path": "/srv/photos"}},
					"retention": map[string]any{"keep_daily": 7, "keep_weekly": 4, "prune_on": "daily"},
				},
			},
		},
	})

	// Phase 1: Dry-run analysis
	rep := analyze(t, v1Dir)
	if fileExists(hookSentinel) {
		t.Fatal("AnalyzeV1 executed an imported V1 hook!")
	}

	wantDisabled := map[string][]string{
		"v1-backup-mixed-pull":        {"root@app.example:/var/lib/app", "backup.pull.ssh"},
		"v1-backup-only-lvm-pull":     {"root@app:/etc", "backup.pull.ssh"},
		"v1-backup-require-content":   {"require_content", "/mnt/external"},
		"v1-backup-mixed-bad-sources": {"empty source", "ambiguous source", "relative/dir"},
		"v1-backup-missing-pw":        {"RESTIC_PASSWORD", emptyEnv},
		"v1-verify-missing-pw":        {"RESTIC_PASSWORD", emptyEnv},
	}
	for id, wantSubstrs := range wantDisabled {
		jm, ok := reportJob(rep, id)
		if !ok {
			t.Fatalf("expected disabled job %s in dry-run report; warnings=%v", id, rep.Warnings)
		}
		if jm.Job.Enabled {
			t.Fatalf("job %s must be disabled in dry-run report", id)
		}
		review := jobMigrationReview(t, jm.Job)
		if review == "" {
			t.Fatalf("job %s missing migrationReview in dry-run report spec: %s", id, jm.Job.Spec)
		}
		for _, sub := range wantSubstrs {
			if !strings.Contains(review, sub) {
				t.Fatalf("job %s migrationReview = %q, want substring %q", id, review, sub)
			}
		}
	}

	wantSkipped := []string{
		"v1-backup-only-pull",
		"v1-backup-no-sources",
		"v1-backup-only-ambiguous",
	}
	for _, id := range wantSkipped {
		if _, ok := reportJob(rep, id); ok {
			t.Fatalf("non-runnable job %s should be skipped from dry-run report", id)
		}
		for _, pj := range rep.plan.jobs {
			if pj.job.ID == id {
				t.Fatalf("non-runnable job %s entered migration plan", id)
			}
		}
	}

	wantEnabled := []string{
		"v1-backup-mixed-lvm",
		"v1-backup-with-hooks",
		"v1-backup-faithful-plain",
		"v1-backup-faithful-daily-prune",
		// Prune timing only decides when space is reclaimed, never which
		// snapshots survive, so it must not stop a migrated backup.
		"v1-backup-prune-never",
		"v1-backup-prune-weekly",
		"v1-backup-prune-max-unused",
	}
	for _, id := range wantEnabled {
		jm, ok := reportJob(rep, id)
		if !ok || !jm.Job.Enabled {
			t.Fatalf("faithful job %s should stay enabled in dry-run report: ok=%v job=%+v", id, ok, jm.Job)
		}
		if review := jobMigrationReview(t, jm.Job); review != "" {
			t.Fatalf("faithful job %s must not carry migrationReview, got %q", id, review)
		}
	}

	formatted := FormatReport(rep)
	if !strings.Contains(formatted, "[disabled - review required]") {
		t.Fatalf("FormatReport did not mark disabled jobs:\n%s", formatted)
	}

	// Phase 2: Persisted SQLite state + manual/schedule safeguards
	dbDir := t.TempDir()
	st, err := store.Open(filepath.Join(dbDir, "diskyard.db"), filepath.Join(dbDir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	root := t.TempDir()
	if _, err := ApplyV1WithOptions(ctx, ApplyOptions{
		Options:   Options{V1Dir: v1Dir, SambaInclude: filepath.Join(root, "s.conf"), NFSExports: filepath.Join(root, "e")},
		Store:     st,
		BackupDir: filepath.Join(dbDir, "backups"),
		DBPath:    filepath.Join(dbDir, "diskyard.db"),
	}); err != nil {
		t.Fatalf("ApplyV1WithOptions: %v", err)
	}
	if fileExists(hookSentinel) {
		t.Fatal("ApplyV1WithOptions executed an imported V1 hook!")
	}

	stored, err := st.ListJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]domain.Job, len(stored))
	for _, j := range stored {
		byID[j.ID] = j
	}
	for _, id := range wantSkipped {
		if _, ok := byID[id]; ok {
			t.Fatalf("skipped job %s was persisted to SQLite", id)
		}
	}
	for id, wantSubstrs := range wantDisabled {
		j, ok := byID[id]
		if !ok {
			t.Fatalf("expected persisted job %s in SQLite", id)
		}
		if j.Enabled {
			t.Fatalf("persisted job %s must be disabled in SQLite", id)
		}
		review := jobMigrationReview(t, j)
		for _, sub := range wantSubstrs {
			if !strings.Contains(review, sub) {
				t.Fatalf("persisted job %s migrationReview = %q, want substring %q", id, review, sub)
			}
		}
		assertNeedsReview(t, st, j)
	}
	for _, id := range wantEnabled {
		j, ok := byID[id]
		if !ok || !j.Enabled {
			t.Fatalf("persisted faithful job %s should remain enabled: ok=%v job=%+v", id, ok, j)
		}
		if review := jobMigrationReview(t, j); review != "" {
			t.Fatalf("persisted faithful job %s must not carry migrationReview, got %q", id, review)
		}
	}
}
