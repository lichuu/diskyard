package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

func newTestJobsEnv(t *testing.T) (*jobs.Engine, *store.Store, *driver.MockHost, *atomic.Int32) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	host := driver.NewMock()
	var events atomic.Int32
	eng := jobs.NewEngine(st, host, func(topic string) {
		if topic == "jobs" {
			events.Add(1)
		}
	})
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("start engine: %v", err)
	}
	// Idempotent second Start
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("second start: %v", err)
	}
	t.Cleanup(eng.Stop)

	// Seed a share used by share-bound drivers
	_, _, err = st.SaveShare(context.Background(), host, domain.Share{
		Name: "media",
		Path: "/srv/media",
		SMB:  domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic, RecycleBin: true},
	}, true)
	if err != nil {
		t.Fatalf("seed media share: %v", err)
	}

	return eng, st, host, &events
}

func waitForRunFinish(t *testing.T, st *store.Store, jobID, runID string) domain.JobRun {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := st.ListJobRuns(context.Background(), jobID, 20)
		if err == nil {
			for _, r := range runs {
				if r.ID == runID && r.Status != "running" {
					return r
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for run %s of job %s to finish", runID, jobID)
	return domain.JobRun{}
}

func TestCronAndDriverValidation(t *testing.T) {
	eng, _, _, _ := newTestJobsEnv(t)

	cases := []struct {
		name    string
		job     domain.Job
		wantErr bool
	}{
		{
			name:    "valid_cron_snap_create",
			job:     domain.Job{Name: "snap", Kind: "snap.create", Schedule: "0 2 * * *", Spec: json.RawMessage(`{"shareName":"media","keepCount":7}`)},
			wantErr: false,
		},
		{
			name:    "manual_empty_schedule",
			job:     domain.Job{Name: "sync", Kind: "maint.snapraid.sync", Schedule: "", Spec: json.RawMessage(`{}`)},
			wantErr: false,
		},
		{
			name:    "invalid_cron_syntax",
			job:     domain.Job{Name: "badcron", Kind: "snap.create", Schedule: "not a cron", Spec: json.RawMessage(`{"shareName":"media"}`)},
			wantErr: true,
		},
		{
			name:    "invalid_cron_too_many_fields",
			job:     domain.Job{Name: "badcron6", Kind: "snap.create", Schedule: "* * * * * *", Spec: json.RawMessage(`{"shareName":"media"}`)},
			wantErr: true,
		},
		{
			name:    "unknown_driver_kind",
			job:     domain.Job{Name: "unknown", Kind: "does.not.exist", Schedule: "0 * * * *", Spec: json.RawMessage(`{}`)},
			wantErr: true,
		},
		{
			name:    "snap_missing_share",
			job:     domain.Job{Name: "snap-bad", Kind: "snap.create", Spec: json.RawMessage(`{}`)},
			wantErr: true,
		},
		{
			name:    "restic_missing_paths",
			job:     domain.Job{Name: "restic-bad", Kind: "backup.restic", Spec: json.RawMessage(`{"repo":"s3:bkt","paths":[]}`)},
			wantErr: true,
		},
		{
			name:    "restic_relative_path",
			job:     domain.Job{Name: "restic-rel", Kind: "backup.restic", Spec: json.RawMessage(`{"repo":"s3:bkt","paths":["relative/path"]}`)},
			wantErr: true,
		},
		{
			name:    "mirror_invalid_remote",
			job:     domain.Job{Name: "mirror-bad", Kind: "mirror.rclone", Spec: json.RawMessage(`{"shareName":"media","remoteName":"bad remote!"}`)},
			wantErr: true,
		},
		{
			name:    "repl_missing_target",
			job:     domain.Job{Name: "repl-bad", Kind: "repl.send", Spec: json.RawMessage(`{"shareName":"media"}`)},
			wantErr: true,
		},
		{
			name:    "scrub_invalid_kind",
			job:     domain.Job{Name: "scrub-bad", Kind: "maint.scrub", Spec: json.RawMessage(`{"kind":"ext4","pool":"tank"}`)},
			wantErr: true,
		},
		{
			name:    "scrub_valid_btrfs",
			job:     domain.Job{Name: "scrub-btrfs", Kind: "maint.scrub", Spec: json.RawMessage(`{"kind":"btrfs","pool":"data"}`)},
			wantErr: false,
		},
		{
			name:    "recycle_zero_days",
			job:     domain.Job{Name: "prune-bad", Kind: "recycle.prune", Spec: json.RawMessage(`{"shareName":"media","olderThanDays":0}`)},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := eng.ValidateJob(tc.job)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for %s: %v", tc.name, err)
			}
		})
	}
}

type controllableDriver struct {
	kind    string
	started chan struct{}
	release chan struct{}
	failErr error
}

func (d *controllableDriver) Kind() string                   { return d.kind }
func (d *controllableDriver) Validate(json.RawMessage) error { return nil }
func (d *controllableDriver) Run(ctx context.Context, jobID string, _ json.RawMessage, logOut io.Writer) (string, error) {
	_, _ = fmt.Fprintf(logOut, "driver %s running for job %s\n", d.kind, jobID)
	if d.started != nil {
		select {
		case <-d.started:
		default:
			close(d.started)
		}
	}
	if d.release != nil {
		select {
		case <-ctx.Done():
			_, _ = io.WriteString(logOut, "context canceled inside driver\n")
			return "", ctx.Err()
		case <-d.release:
		}
	}
	if d.failErr != nil {
		_, _ = fmt.Fprintf(logOut, "driver error: %v\n", d.failErr)
		return "", d.failErr
	}
	_, _ = io.WriteString(logOut, "driver work finished cleanly\n")
	return "all good", nil
}

func TestConcurrentDuplicateTriggerRejection(t *testing.T) {
	eng, st, _, _ := newTestJobsEnv(t)

	drv := &controllableDriver{
		kind:    "test.concurrent",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	eng.Register(drv)

	job := domain.Job{
		ID:      "job-dup-1",
		Name:    "Duplicate Test",
		Kind:    "test.concurrent",
		Enabled: true,
		Spec:    json.RawMessage(`{}`),
	}
	if err := st.UpsertJob(context.Background(), job); err != nil {
		t.Fatalf("upsert job: %v", err)
	}

	const workers = 10
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		rejected  atomic.Int32
		runIDCh   = make(chan string, workers)
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run, err := eng.Trigger(context.Background(), job.ID, "manual")
			if err == nil {
				succeeded.Add(1)
				runIDCh <- run.ID
			} else if strings.Contains(err.Error(), "already running") {
				rejected.Add(1)
			} else {
				t.Errorf("unexpected trigger error: %v", err)
			}
		}()
	}
	wg.Wait()
	close(runIDCh)

	if succeeded.Load() != 1 || rejected.Load() != workers-1 {
		t.Fatalf("expected 1 success and %d rejections, got success=%d rejected=%d", workers-1, succeeded.Load(), rejected.Load())
	}

	<-drv.started
	close(drv.release)

	runID := <-runIDCh
	fin := waitForRunFinish(t, st, job.ID, runID)
	if fin.Status != "ok" || fin.Summary != "all good" {
		t.Fatalf("unexpected finished run: %+v", fin)
	}
}

func TestJobCancellationAndLogCapture(t *testing.T) {
	eng, st, _, events := newTestJobsEnv(t)

	// Cancel on non-running job returns false
	if eng.Cancel("nonexistent") {
		t.Fatal("expected Cancel on unknown job to return false")
	}

	cancelDrv := &controllableDriver{
		kind:    "test.cancel",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	failDrv := &controllableDriver{
		kind:    "test.fail",
		failErr: errors.New("simulated disk I/O failure"),
	}
	eng.Register(cancelDrv)
	eng.Register(failDrv)

	jCancel := domain.Job{ID: "job-cancel", Name: "Cancelable Job", Kind: "test.cancel", Schedule: "0 3 * * *", Enabled: true, Spec: json.RawMessage(`{}`)}
	jFail := domain.Job{ID: "job-fail", Name: "Failing Job", Kind: "test.fail", Enabled: true, Spec: json.RawMessage(`{}`)}
	if err := st.UpsertJob(context.Background(), jCancel); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertJob(context.Background(), jFail); err != nil {
		t.Fatal(err)
	}
	if err := eng.Reload(context.Background()); err != nil {
		t.Fatalf("reload cron: %v", err)
	}

	// Trigger and cancel
	run, err := eng.Trigger(context.Background(), jCancel.ID, "manual")
	if err != nil {
		t.Fatalf("trigger cancel job: %v", err)
	}
	<-cancelDrv.started
	if !eng.Cancel(jCancel.ID) {
		t.Fatal("expected Cancel to return true for running job")
	}
	fin := waitForRunFinish(t, st, jCancel.ID, run.ID)
	if fin.Status != "canceled" || fin.Summary != "Canceled by user" {
		t.Fatalf("expected canceled run, got %+v", fin)
	}
	logText, err := st.GetJobRunLog(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("get canceled log: %v", err)
	}
	for _, want := range []string{"Starting job", "driver test.cancel running", "context canceled inside driver", "status=canceled"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("canceled log missing %q:\n%s", want, logText)
		}
	}

	// Trigger failing job and verify failed status + log capture
	failRun, err := eng.Trigger(context.Background(), jFail.ID, "api")
	if err != nil {
		t.Fatalf("trigger fail job: %v", err)
	}
	failFin := waitForRunFinish(t, st, jFail.ID, failRun.ID)
	if failFin.Status != "failed" || !strings.Contains(failFin.Summary, "simulated disk I/O failure") {
		t.Fatalf("expected failed run, got %+v", failFin)
	}
	failLog, err := st.GetJobRunLog(context.Background(), failRun.ID)
	if err != nil {
		t.Fatalf("get failed log: %v", err)
	}
	if !strings.Contains(failLog, "status=failed") || !strings.Contains(failLog, "simulated disk I/O failure") {
		t.Fatalf("failed log incomplete:\n%s", failLog)
	}
	// The finish event follows the recorded run by a moment.
	for deadline := time.Now().Add(30 * time.Second); events.Load() < 4 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if events.Load() < 4 {
		t.Fatalf("expected job start/finish events, got %d", events.Load())
	}
}

func TestAllSevenBuiltInDrivers(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	ctx := context.Background()

	// Store a secret for backup.restic driver to look up
	if err := st.PutSecret(ctx, "restic:s3:backups.example.com/nas", []byte("super-secret-repo-pass")); err != nil {
		t.Fatalf("put secret: %v", err)
	}

	// Old snapshots of the job itself, named as jobs named them before
	// Previous Versions could list them, so that keepCount=2 has something
	// to prune.
	// A scrub or sync takes time on the demo machine too; keep it short here.
	host.SetStorageOpTime(200 * time.Millisecond)
	_, _ = host.CreateSnapshot(ctx, "media", "/srv/media", "hourly-drv-snap-20260101-000000")
	_, _ = host.CreateSnapshot(ctx, "media", "/srv/media", "hourly-drv-snap-20260101-010000")

	testJobs := []struct {
		job         domain.Job
		wantSummary string
		wantLog     string
	}{
		{
			job: domain.Job{
				ID: "drv-snap", Name: "Snap Media", Kind: "snap.create", Schedule: "0 2 * * *", Enabled: true,
				Spec: json.RawMessage(`{"shareName":"media","prefix":"hourly","keepCount":2}`),
			},
			wantSummary: "Created hourly-drv-snap_",
			wantLog:     "Pruned old snapshot",
		},
		{
			job: domain.Job{
				ID: "drv-restic", Name: "Restic Backup", Kind: "backup.restic", Schedule: "30 2 * * *", Enabled: true,
				Spec: json.RawMessage(`{"repo":"s3:backups.example.com/nas","secretName":"restic:s3:backups.example.com/nas","paths":["/srv/media"],"keepDaily":3,"keepWeekly":2}`),
			},
			wantSummary: "diskyard-job:drv-restic",
			wantLog:     "restic backup --tag diskyard-job:drv-restic",
		},
		{
			job: domain.Job{
				ID: "drv-mirror", Name: "Rclone Mirror", Kind: "mirror.rclone", Schedule: "0 3 * * 6", Enabled: true,
				Spec: json.RawMessage(`{"shareName":"media","remoteName":"b2-offsite","destPath":"media-mirror","maxDelete":25,"dryRun":true}`),
			},
			wantSummary: "Mirrored /srv/media to b2-offsite:media-mirror",
			wantLog:     "rclone copy /srv/media -> b2-offsite:media-mirror (max-delete=25, dry-run=true)",
		},
		{
			job: domain.Job{
				ID: "drv-repl", Name: "ZFS Replication", Kind: "repl.send", Schedule: "0 4 * * *", Enabled: true,
				Spec: json.RawMessage(`{"shareName":"media","target":"backup/media","sshHost":"nas2.local"}`),
			},
			wantSummary: "Replicated /srv/media -> nas2.local:backup/media",
			wantLog:     "zfs send incremental /srv/media -> nas2.local:backup/media",
		},
		{
			job: domain.Job{
				ID: "drv-snapraid", Name: "SnapRAID Sync", Kind: "maint.snapraid.sync", Schedule: "0 5 * * *", Enabled: true,
				Spec: json.RawMessage(`{}`),
			},
			wantSummary: "SnapRAID parity sync completed",
			wantLog:     "snapraid sync",
		},
		{
			job: domain.Job{
				ID: "drv-scrub", Name: "ZFS Scrub Tank", Kind: "maint.scrub", Schedule: "0 4 * * 0", Enabled: true,
				Spec: json.RawMessage(`{"kind":"zfs","pool":"tank"}`),
			},
			wantSummary: "Scrubbed zfs pool tank: scrub repaired 0B with 0 errors",
			wantLog:     "zpool scrub tank",
		},
		{
			job: domain.Job{
				ID: "drv-recycle", Name: "Recycle Prune", Kind: "recycle.prune", Schedule: "30 4 * * *", Enabled: true,
				Spec: json.RawMessage(`{"shareName":"media","olderThanDays":14}`),
			},
			wantSummary: "Removed 3 expired files",
			wantLog:     "Pruned 3 expired file(s) from /srv/media/.recycle (older than 14 days)",
		},
	}

	for _, tc := range testJobs {
		t.Run(tc.job.Kind, func(t *testing.T) {
			if err := eng.ValidateJob(tc.job); err != nil {
				t.Fatalf("ValidateJob(%s): %v", tc.job.Kind, err)
			}
			if err := st.UpsertJob(ctx, tc.job); err != nil {
				t.Fatalf("UpsertJob(%s): %v", tc.job.Kind, err)
			}
			run, err := eng.Trigger(ctx, tc.job.ID, "manual")
			if err != nil {
				t.Fatalf("Trigger(%s): %v", tc.job.Kind, err)
			}
			fin := waitForRunFinish(t, st, tc.job.ID, run.ID)
			if fin.Status != "ok" {
				logText, _ := st.GetJobRunLog(ctx, run.ID)
				t.Fatalf("driver %s finished with status=%s summary=%q\nlog:\n%s", tc.job.Kind, fin.Status, fin.Summary, logText)
			}
			if !strings.Contains(fin.Summary, tc.wantSummary) {
				t.Fatalf("driver %s summary %q does not contain %q", tc.job.Kind, fin.Summary, tc.wantSummary)
			}
			logText, err := st.GetJobRunLog(ctx, run.ID)
			if err != nil {
				t.Fatalf("GetJobRunLog(%s): %v", tc.job.Kind, err)
			}
			if !strings.Contains(logText, tc.wantLog) {
				t.Fatalf("driver %s log missing %q:\n%s", tc.job.Kind, tc.wantLog, logText)
			}
		})
	}

	// keepCount=2 left the job its new snapshot and the newer of its two old
	// ones, beside the two the mock host started with.
	all := snapshotNames(t, host)
	var own []string
	for name := range all {
		if strings.HasPrefix(name, "hourly-drv-snap") {
			own = append(own, name)
		}
	}
	if len(own) != 2 || !all["hourly-drv-snap-20260101-010000"] || all["hourly-drv-snap-20260101-000000"] {
		t.Fatalf("expected snap.create keepCount=2 to keep its new snapshot and hourly-drv-snap-20260101-010000, have %v", own)
	}
	for _, name := range own {
		if strings.HasPrefix(name, "hourly-drv-snap_") && !domain.InPreviousVersions(name) {
			t.Fatalf("Windows Previous Versions would not list the job's snapshot %q", name)
		}
	}
	if len(all) != 4 {
		t.Fatalf("expected the mock host's two daily snapshots to be left alone, have %v", all)
	}
}

// runJobOK triggers a job, waits for it and returns the name of the snapshot
// its summary says it created.
func runJobOK(t *testing.T, eng *jobs.Engine, st *store.Store, jobID string) string {
	t.Helper()
	run, err := eng.Trigger(context.Background(), jobID, "manual")
	if err != nil {
		t.Fatalf("trigger %s: %v", jobID, err)
	}
	fin := waitForRunFinish(t, st, jobID, run.ID)
	if fin.Status != "ok" {
		t.Fatalf("job %s finished %s: %s", jobID, fin.Status, fin.Summary)
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(fin.Summary, "Created "), " ")
	return name
}

func snapshotNames(t *testing.T, host *driver.MockHost) map[string]bool {
	t.Helper()
	list, err := host.ListSnapshots(context.Background(), "media", "/srv/media")
	if err != nil {
		t.Fatalf("ListSnapshots: %v", err)
	}
	names := make(map[string]bool, len(list))
	for _, s := range list {
		names[s.Name] = true
	}
	return names
}

// A snapshot job's retention deletes only snapshots that job made. Snapshots
// taken by hand, replication's repl-* snapshots (the next incremental send
// needs them) and another snapshot job's snapshots all outlive it.
func TestSnapshotRetentionOnlyPrunesItsOwnSnapshots(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	ctx := context.Background()

	// Not made by any snapshot job. The mock host also starts with two
	// "daily-<date>" snapshots of media.
	foreign := []string{"before-upgrade", "repl-20260101-000000", "auto-by-hand", "auto-20260101-000000",
		"manual_20260101-000000", "auto_20260101-000000", "auto-keep-one_by-hand"}
	for _, n := range foreign {
		if _, err := host.CreateSnapshot(ctx, "media", "/srv/media", n); err != nil {
			t.Fatalf("create %s: %v", n, err)
		}
	}
	for n := range snapshotNames(t, host) {
		if !slicesContains(foreign, n) {
			foreign = append(foreign, n)
		}
	}
	if len(foreign) != 9 {
		t.Fatalf("expected 9 snapshots before any job ran, got %v", foreign)
	}
	// One keep-one took before its snapshots were named for Previous Versions.
	const legacy = "auto-keep-one-20260101-000000"
	if _, err := host.CreateSnapshot(ctx, "media", "/srv/media", legacy); err != nil {
		t.Fatalf("create %s: %v", legacy, err)
	}

	// Two jobs on the same share with the same prefix, as the console makes
	// them by default, and different retention.
	for id, keep := range map[string]int{"keep-one": 1, "keep-three": 3} {
		job := domain.Job{ID: id, Name: id, Kind: "snap.create", Enabled: true,
			Spec: json.RawMessage(fmt.Sprintf(`{"shareName":"media","prefix":"auto","keepCount":%d}`, keep))}
		if err := eng.ValidateJob(job); err != nil {
			t.Fatalf("validate %s: %v", id, err)
		}
		if err := st.UpsertJob(ctx, job); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}

	requireForeign := func(when string) {
		t.Helper()
		have := snapshotNames(t, host)
		for _, n := range foreign {
			if !have[n] {
				t.Fatalf("%s: retention deleted %q, which no snapshot job made (left: %v)", when, n, have)
			}
		}
	}

	first := runJobOK(t, eng, st, "keep-one")
	requireForeign("after keep-one's first run")
	if !domain.InPreviousVersions(first) {
		t.Fatalf("Windows Previous Versions would not list %q", first)
	}
	if snapshotNames(t, host)[legacy] {
		t.Fatalf("keep-one keeps 1: expected its old-style snapshot %q pruned", legacy)
	}
	other := runJobOK(t, eng, st, "keep-three")
	requireForeign("after keep-three's first run")
	if first == other {
		t.Fatalf("two jobs gave their snapshots the same name %q", first)
	}

	// Snapshot names carry a one-second timestamp.
	time.Sleep(1100 * time.Millisecond)
	second := runJobOK(t, eng, st, "keep-one")
	requireForeign("after keep-one's second run")
	have := snapshotNames(t, host)
	if have[first] || !have[second] {
		t.Fatalf("keep-one keeps 1: expected %q pruned and %q kept, have %v", first, second, have)
	}
	if !have[other] {
		t.Fatalf("keep-one pruned %q, which belongs to keep-three (have %v)", other, have)
	}
	if len(have) != len(foreign)+2 {
		t.Fatalf("expected %d snapshots, have %v", len(foreign)+2, have)
	}
}

func slicesContains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Samba cuts a name at its first '_', so a '_' in the prefix or the job id is
// written as '-'; the job still owns, and prunes, what it named the old way.
func TestSnapshotJobNamesWithUnderscoresStayInPreviousVersions(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	ctx := context.Background()
	const legacy = "my_snaps-my_job-20260101-000000"
	if _, err := host.CreateSnapshot(ctx, "media", "/srv/media", legacy); err != nil {
		t.Fatalf("create %s: %v", legacy, err)
	}
	job := domain.Job{ID: "my_job", Name: "underscores", Kind: "snap.create", Enabled: true,
		Spec: json.RawMessage(`{"shareName":"media","prefix":"my_snaps","keepCount":1}`)}
	if err := eng.ValidateJob(job); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	name := runJobOK(t, eng, st, "my_job")
	if !strings.HasPrefix(name, "my-snaps-my-job_") || !domain.InPreviousVersions(name) {
		t.Fatalf("snapshot %q is not listed by Windows Previous Versions", name)
	}
	if have := snapshotNames(t, host); have[legacy] || !have[name] {
		t.Fatalf("keep 1: expected %q pruned and %q kept, have %v", legacy, name, have)
	}
}

func TestSnapshotJobRejectsAPrefixThatCannotNameASnapshot(t *testing.T) {
	eng, _, _, _ := newTestJobsEnv(t)
	for _, prefix := range []string{"has space", "a/b", "-dash-first", "a@b", strings.Repeat("x", 40)} {
		spec, _ := json.Marshal(map[string]any{"shareName": "media", "prefix": prefix})
		if err := eng.ValidateJob(domain.Job{Name: "s", Kind: "snap.create", Spec: spec}); err == nil {
			t.Errorf("prefix %q was accepted", prefix)
		}
	}
}

// The recycle job empties Samba's recycle bin. On a share that has no
// recycle bin, a .recycle folder is the user's own data.
func TestRecyclePruneRefusesAShareWithoutARecycleBin(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	ctx := context.Background()
	if err := host.CreateFolder(ctx, []string{"/srv"}, "/srv/plain", "root", "users", "0775"); err != nil {
		t.Fatalf("create folder: %v", err)
	}
	if _, _, err := st.SaveShare(ctx, host, domain.Share{
		Name: "plain", Path: "/srv/plain",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}, true); err != nil {
		t.Fatalf("save share: %v", err)
	}
	job := domain.Job{ID: "prune-plain", Name: "prune", Kind: "recycle.prune", Enabled: true,
		Spec: json.RawMessage(`{"shareName":"plain","olderThanDays":14}`)}
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	run, err := eng.Trigger(ctx, job.ID, "manual")
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	fin := waitForRunFinish(t, st, job.ID, run.ID)
	if fin.Status != "failed" || !strings.Contains(fin.Summary, "no recycle bin") {
		t.Fatalf("expected the job to refuse a share without a recycle bin, got %s: %s", fin.Status, fin.Summary)
	}
}

// replicationRecorder is the mock host plus a record of which job each
// replication was run for.
type replicationRecorder struct {
	*driver.MockHost
	mu     sync.Mutex
	jobIDs []string
}

func (h *replicationRecorder) RunReplication(ctx context.Context, jobID, sharePath, target, sshHost string, keepOnCopy int, logOut io.Writer) (string, error) {
	h.mu.Lock()
	h.jobIDs = append(h.jobIDs, jobID)
	h.mu.Unlock()
	return h.MockHost.RunReplication(ctx, jobID, sharePath, target, sshHost, keepOnCopy, logOut)
}

// Replication removes its own old snapshots and tells them apart by the job's
// id, so every replication job must hand the host its own.
func TestReplicationJobsRunUnderTheirOwnID(t *testing.T) {
	_, st, mock, _ := newTestJobsEnv(t)
	ctx := context.Background()
	host := &replicationRecorder{MockHost: mock}
	eng := jobs.NewEngine(st, host, func(string) {})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("start engine: %v", err)
	}
	t.Cleanup(eng.Stop)

	for id, target := range map[string]string{"repl-one": "tank/copy-one", "repl-two": "tank/copy-two"} {
		job := domain.Job{ID: id, Name: id, Kind: "repl.send", Enabled: true,
			Spec: json.RawMessage(fmt.Sprintf(`{"shareName":"media","target":%q}`, target))}
		if err := st.UpsertJob(ctx, job); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}
	runJobOK(t, eng, st, "repl-one")
	runJobOK(t, eng, st, "repl-two")

	host.mu.Lock()
	defer host.mu.Unlock()
	if strings.Join(host.jobIDs, " ") != "repl-one repl-two" {
		t.Fatalf("expected each replication to run under its job's id, got %q", host.jobIDs)
	}
}

func TestResticShareFollowsMoveAndStopsAtDeletion(t *testing.T) {
	ctx := context.Background()
	eng, st, host, _ := newTestJobsEnv(t)
	sh, err := st.GetShare(ctx, "media")
	if err != nil {
		t.Fatal(err)
	}
	job := domain.Job{ID: "bound", Name: "share", Kind: "backup.restic", Enabled: true, Spec: json.RawMessage(fmt.Sprintf(`{"repo":"vault","shareId":%q}`, sh.ID))}
	if err := eng.ValidateJob(job); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	fixed := domain.Job{ID: "fixed", Name: "folder", Kind: "backup.restic", Enabled: true, Spec: json.RawMessage(`{"repo":"vault","paths":["/srv/media"]}`)}
	if err := st.UpsertJob(ctx, fixed); err != nil {
		t.Fatal(err)
	}
	sh.Path = "/srv/backups"
	sh, _, err = st.SaveShare(ctx, host, sh, false)
	if err != nil {
		t.Fatal(err)
	}
	runJobOK(t, eng, st, job.ID)
	snaps, err := host.ListBackupSnapshots(ctx, "vault", domain.RepoCredentials{}, "")
	if err != nil || len(snaps) == 0 || len(snaps[0].Tags) != 1 || snaps[0].Tags[0] != "diskyard-job:bound" || len(snaps[0].Paths) != 1 || snaps[0].Paths[0] != "/srv/backups" {
		t.Fatalf("wrong backup after move: %+v %v", snaps, err)
	}
	if _, err := st.DeleteShare(ctx, host, sh); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SaveShare(ctx, host, sh, true); err != nil {
		t.Fatal(err)
	}
	saved, err := st.GetJob(ctx, job.ID)
	if err != nil || saved.Enabled || saved.LastRun == nil {
		t.Fatalf("expected disabled job with restore history, got %+v %v", saved, err)
	}
	run, err := eng.Trigger(ctx, job.ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if fin := waitForRunFinish(t, st, job.ID, run.ID); fin.Status != "failed" {
		t.Fatalf("backed up replacement share: %+v", fin)
	}
	if err := st.UpsertJob(ctx, job); err == nil {
		t.Fatal("accepted a backup for a deleted share ID")
	}
	runJobOK(t, eng, st, fixed.ID)
}
