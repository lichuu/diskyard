package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// sizeHost answers measurements as it is told.
type sizeHost struct {
	programHost
	mu      sync.Mutex
	asked   []string
	measure func(ctx context.Context, creds domain.RepoCredentials) (domain.RepoSize, error)
}

func (h *sizeHost) MeasureRepository(ctx context.Context, repo string, creds domain.RepoCredentials, _ string) (domain.RepoSize, error) {
	h.mu.Lock()
	h.asked = append(h.asked, repo)
	h.mu.Unlock()
	return h.measure(ctx, creds)
}

const usageRepo = "s3:https://s3.us-west-004.backblazeb2.com/bucket/nas"

func usageEngine(t *testing.T) (*Engine, *store.Store, *sizeHost) {
	t.Helper()
	st := reportStore(t)
	added, old := int64(412), int64(15_000_000_000)
	h := &sizeHost{programHost: programHost{MockHost: driver.NewMock(), engines: []string{"restic"}, res: domain.BackupResult{Summary: "saved", AddedBytes: &added}}}
	h.measure = func(context.Context, domain.RepoCredentials) (domain.RepoSize, error) {
		return domain.RepoSize{CurrentBytes: 136_400_000_000, OldBytes: &old, Method: domain.RepoMeasuredS3Versions}, nil
	}
	ctx := context.Background()
	if err := SetRepoCredentials(ctx, st, "restic", usageRepo, "", map[string]string{"AWS_ACCESS_KEY_ID": "KEYID-1", "AWS_SECRET_ACCESS_KEY": "SECRET-1"}, nil); err != nil {
		t.Fatal(err)
	}
	return NewEngine(st, h, nil), st, h
}

func runUsageJob(t *testing.T, e *Engine, st *store.Store, id string) (domain.JobRun, string) {
	t.Helper()
	run, err := e.Trigger(context.Background(), id, "manual")
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		runs, _ := st.ListJobRuns(context.Background(), id, 5)
		for _, r := range runs {
			if r.ID == run.ID && r.Status != "running" {
				log, _ := st.GetJobRunLog(context.Background(), r.ID)
				return r, log
			}
		}
	}
	t.Fatal("the run did not end")
	return domain.JobRun{}, ""
}

func usageOf(t *testing.T, e *Engine, id string) domain.RepoUsage {
	t.Helper()
	u, err := e.JobRepoUsage(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// Two jobs write to one repository, each its own way: one size, one cost,
// and what each of them added.
func TestJobsShareTheirRepositorysSize(t *testing.T) {
	e, st, h := usageEngine(t)
	saveBackup(t, st, "a", `{"repo":"`+usageRepo+`","paths":["/srv/a"]}`)
	saveBackup(t, st, "b", `{"repo":"`+usageRepo+`/","paths":["/srv/b"]}`)
	if u := usageOf(t, e, "a"); u.CurrentBytes != nil || u.MonthlyCost != nil || u.Price.PerTB == nil || len(u.Jobs) != 2 {
		t.Fatalf("before a backup: %+v", u)
	}
	run, log := runUsageJob(t, e, st, "a")
	if run.Status != "ok" || !strings.Contains(log, "The repository holds 136.4 GB, and 15.0 GB in old versions") {
		t.Fatalf("%+v\n%s", run, log)
	}
	h.res.AddedBytes = nil // a program that does not say
	runUsageJob(t, e, st, "b")
	for _, id := range []string{"a", "b"} {
		u := usageOf(t, e, id)
		if u.CurrentBytes == nil || *u.CurrentBytes != 136_400_000_000 || u.OldBytes == nil || u.MeasuredAt == "" || len(u.History) != 1 || domain.MonthlyWords(*u.MonthlyCost) != "about $0.98 a month" {
			t.Errorf("%s: %+v", id, u)
		}
		if len(u.Jobs) != 2 || u.Jobs[0].AddedBytes == nil || *u.Jobs[0].AddedBytes != 412 || u.Jobs[1].AddedBytes != nil {
			t.Errorf("%s: %+v", id, u.Jobs)
		}
	}
	all, err := e.RepoUsages(context.Background())
	if err != nil || len(all) != 1 {
		t.Fatalf("%+v, %v", all, err)
	}
}

func TestAFailedMeasurementLeavesTheBackupSuccessful(t *testing.T) {
	savedWait := measureAfterRun
	t.Cleanup(func() { measureAfterRun = savedWait })
	e, st, h := usageEngine(t)
	saveBackup(t, st, "a", `{"repo":"`+usageRepo+`","paths":["/srv/a"]}`)
	good := h.measure

	h.measure = func(_ context.Context, creds domain.RepoCredentials) (domain.RepoSize, error) {
		return domain.RepoSize{}, errors.New("403 for " + creds.Env["AWS_ACCESS_KEY_ID"] + " with " + creds.Env["AWS_SECRET_ACCESS_KEY"])
	}
	run, log := runUsageJob(t, e, st, "a")
	u := usageOf(t, e, "a")
	view, _ := json.Marshal(u)
	if run.Status != "ok" || run.Summary != "saved" || !strings.Contains(log, "could not be measured: 403") || !strings.Contains(u.Error, "403") {
		t.Fatalf("%+v\n%s\n%s", run, log, view)
	}
	for _, secret := range []string{"KEYID-1", "SECRET-1"} {
		if strings.Contains(log+string(view)+run.Summary, secret) {
			t.Errorf("%s is shown: %s %s", secret, log, view)
		}
	}
	if u.Jobs[0].AddedBytes == nil {
		t.Error("what the backup added was lost")
	}

	// One that never answers holds the run up only so long.
	measureAfterRun = 50 * time.Millisecond
	h.measure = func(ctx context.Context, _ domain.RepoCredentials) (domain.RepoSize, error) {
		<-ctx.Done()
		return domain.RepoSize{}, ctx.Err()
	}
	if run, log := runUsageJob(t, e, st, "a"); run.Status != "ok" || !strings.Contains(log, "it took too long") {
		t.Fatalf("%+v\n%s", run, log)
	}

	measureAfterRun = savedWait
	h.measure = good
	if runUsageJob(t, e, st, "a"); usageOf(t, e, "a").Error != "" {
		t.Error("the error outlived a measurement that worked")
	}

	// A backup that failed is not measured.
	before := len(h.asked)
	h.fail = errors.New("no space")
	if run, _ := runUsageJob(t, e, st, "a"); run.Status != "failed" || len(h.asked) != before {
		t.Errorf("%+v, measured %d times", run, len(h.asked)-before)
	}
}

func TestMeasureOnDemandOneAtATime(t *testing.T) {
	savedWait := measureAfterRun
	t.Cleanup(func() { measureAfterRun = savedWait })
	e, st, h := usageEngine(t)
	ctx := context.Background()
	saveBackup(t, st, "a", `{"repo":"`+usageRepo+`","paths":["/srv/a"]}`)
	saveBackup(t, st, "b", `{"repo":"`+usageRepo+`","paths":["/srv/b"]}`)
	saveBackup(t, st, "c", `{"repo":"/srv/other","paths":["/srv/b"]}`)
	if err := st.UpsertJob(ctx, domain.Job{ID: "m", Name: "m", Kind: "mirror.rclone", Spec: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := e.MeasureRepository(ctx, "m"); !IsInvalid(err) {
		t.Errorf("a mirror was measured: %v", err)
	}
	good, begun := h.measure, make(chan struct{}, 4)
	h.measure = func(ctx context.Context, _ domain.RepoCredentials) (domain.RepoSize, error) {
		begun <- struct{}{}
		<-ctx.Done()
		return domain.RepoSize{}, ctx.Err()
	}
	if err := e.MeasureRepository(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	<-begun
	if err := e.MeasureRepository(ctx, "b"); !errors.Is(err, ErrMeasuring) {
		t.Errorf("a second one of the same repository: %v", err)
	}
	if err := e.MeasureRepository(ctx, "c"); err != nil {
		t.Errorf("another repository: %v", err)
	}
	if !usageOf(t, e, "b").Measuring {
		t.Error("not shown as measuring")
	}
	// A backup of it ends in bounded time all the same.
	measureAfterRun = 50 * time.Millisecond
	if run, log := runUsageJob(t, e, st, "b"); run.Status != "ok" || !strings.Contains(log, "still running") {
		t.Errorf("%+v\n%s", run, log)
	}
	start := time.Now()
	e.Stop()
	if time.Since(start) > 5*time.Second {
		t.Error("Stop waited for a measurement")
	}
	if u := usageOf(t, e, "a"); u.Measuring || u.Error != "" {
		t.Errorf("after Stop: %+v", u)
	}
	if err := e.MeasureRepository(ctx, "a"); err == nil {
		t.Error("measured after Stop")
	}
	h.measure = good
}

func TestSaveCredentialsOverNull(t *testing.T) {
	ctx := t.Context()
	st := reportStore(t)
	if err := st.PutSecret(ctx, repoEnvSecretName("restic", usageRepo), []byte("null")); err != nil {
		t.Fatal(err)
	}
	if err := SetRepoCredentials(ctx, st, "restic", usageRepo, "", map[string]string{"AWS_ACCESS_KEY_ID": "new"}, nil); err != nil {
		t.Fatal(err)
	}
	if env, err := LoadRepoEnv(ctx, st, "restic", usageRepo); err != nil || env["AWS_ACCESS_KEY_ID"] != "new" {
		t.Fatalf("credentials not saved: %v", err)
	}
}
