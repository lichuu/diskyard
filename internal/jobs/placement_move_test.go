package jobs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// placementMoveHost stands in for diskyardd: it keeps the request a run
// planned and answers the run with the lines a real move writes.
type placementMoveHost struct {
	*driver.MockHost
	mu    sync.Mutex
	reqs  []domain.StorageOpRequest
	lines []string
}

func (h *placementMoveHost) PlanStorageOp(ctx context.Context, req domain.StorageOpRequest) (domain.StoragePlan, error) {
	if req.Kind != "placement" {
		return h.MockHost.PlanStorageOp(ctx, req)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reqs = append(h.reqs, req)
	return domain.StoragePlan{PlanID: fmt.Sprintf("plan-%d", len(h.reqs)), ConfirmPhrase: "move"}, nil
}

func (h *placementMoveHost) ExecuteStoragePlan(ctx context.Context, req domain.ExecutePlanRequest, logOut io.Writer) error {
	if !strings.HasPrefix(req.PlanID, "plan-") {
		return h.MockHost.ExecuteStoragePlan(ctx, req, logOut)
	}
	h.mu.Lock()
	lines := h.lines
	h.mu.Unlock()
	for _, l := range lines {
		if _, err := fmt.Fprintln(logOut, l); err != nil {
			return err
		}
	}
	return nil
}

func (h *placementMoveHost) planned() []domain.StorageOpRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]domain.StorageOpRequest(nil), h.reqs...)
}

func placementMoveEnv(t *testing.T) (*jobs.Engine, *store.Store, *placementMoveHost, store.PlacementRuleRecord) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	rule := domain.PlacementRule{
		ClientPath: "/srv/media",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/media"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/slow/media"}, ReserveBytes: 16 << 20},
		Direction:  "to_secondary",
	}
	d, err := st.CreatePlacementDraft(ctx, rule)
	if err != nil {
		t.Fatalf("create rule: %v", err)
	}
	var assignments []domain.ApprovedAssignment
	for i, p := range d.Rule.Paths()[1:] {
		assignments = append(assignments, domain.ApprovedAssignment{
			DirPath: p, MountPoint: p, FSType: "ext4", PoolKind: "single",
			FSUUID: fmt.Sprintf("11111111-2222-4333-8444-%012x", i),
		})
	}
	rec, err := st.ActivatePlacementRule(ctx, d.ID, d.Revision, assignments)
	if err != nil {
		t.Fatalf("activate rule: %v", err)
	}
	host := &placementMoveHost{MockHost: driver.NewMock()}
	eng := jobs.NewEngine(st, host, nil)
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("start engine: %v", err)
	}
	t.Cleanup(eng.Stop)
	return eng, st, host, rec
}

func placementMoveJob(t *testing.T, eng *jobs.Engine, st *store.Store, spec string) domain.Job {
	t.Helper()
	job := domain.Job{ID: "move-media", Name: "Move media", Kind: jobs.PlacementMoveKind, Schedule: "0 3 * * *", Enabled: true, Spec: json.RawMessage(spec)}
	if err := eng.ValidateJob(job); err != nil {
		t.Fatalf("validate job: %v", err)
	}
	if err := st.UpsertJob(context.Background(), job); err != nil {
		t.Fatalf("save job: %v", err)
	}
	if err := eng.Reload(context.Background()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	return job
}

func runPlacementMoveJob(t *testing.T, eng *jobs.Engine, st *store.Store, job domain.Job) (domain.JobRun, string) {
	t.Helper()
	run, err := eng.Trigger(context.Background(), job.ID, "schedule")
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	fin := waitForRunFinish(t, st, job.ID, run.ID)
	log, _ := st.GetJobRunLog(context.Background(), run.ID)
	return fin, log
}

// A scheduled run asks diskyardd for the saved rule's move, unattended: the
// request names the rule and its current revision, carries no window, so
// nothing is closed and nobody is disconnected, and the history says what
// moved.
func TestPlacementMoveJobMovesUnattended(t *testing.T) {
	eng, st, host, rec := placementMoveEnv(t)
	report, _ := json.Marshal(driver.PlacementMoveReport{Direction: "to_secondary", MovedFiles: 2, MovedBytes: 3 << 20})
	host.lines = []string{"moving 2 files", "Report: " + string(report), "Result: moved 2 files (3145728 bytes)"}
	job := placementMoveJob(t, eng, st, fmt.Sprintf(`{"ruleId":%q,"minAgeHours":48}`, rec.ID))

	fin, log := runPlacementMoveJob(t, eng, st, job)
	if fin.Status != "ok" || fin.Summary != "Moved 2 files (3.0 MiB)" {
		t.Fatalf("run = %+v\n%s", fin, log)
	}
	reqs := host.planned()
	if len(reqs) != 1 {
		t.Fatalf("planned %d requests, want 1", len(reqs))
	}
	p := reqs[0].Placement
	if reqs[0].Action != "move" || p == nil || p.RuleID != rec.ID || p.Revision != rec.Revision || !p.Unattended || p.MinAgeHours != 48 {
		t.Fatalf("request = %+v placement %+v", reqs[0], p)
	}
	if p.Window != nil || p.DisconnectClients || p.StopNFSv3Exports {
		t.Fatalf("a scheduled move asked to close the folder: %+v", p)
	}
	if p.Saved == nil || p.Saved.Rule.ClientPath != "/srv/media" || p.Saved.State != "active" {
		t.Fatalf("the request does not carry the saved rule: %+v", p.Saved)
	}
}

// A folder in use ends the run as skipped, not failed, and the history says
// it tries again.
func TestPlacementMoveJobSkipsAFolderInUse(t *testing.T) {
	eng, st, host, rec := placementMoveEnv(t)
	host.lines = []string{"Result: skipped, folder in use: smbd (pid 4242) has /mnt/fast/media/film.mkv open"}
	job := placementMoveJob(t, eng, st, fmt.Sprintf(`{"ruleId":%q}`, rec.ID))

	fin, log := runPlacementMoveJob(t, eng, st, job)
	if fin.Status != "ok" || !strings.HasPrefix(fin.Summary, "Skipped, folder in use: smbd (pid 4242)") || !strings.Contains(fin.Summary, "next scheduled time") {
		t.Fatalf("run = %+v\n%s", fin, log)
	}
}

// Pressure relief and what is left over reach the history line.
func TestPlacementMoveJobSummary(t *testing.T) {
	eng, st, host, rec := placementMoveEnv(t)
	report, _ := json.Marshal(driver.PlacementMoveReport{MovedFiles: 1, MovedBytes: 512, PendingFiles: 3, PendingBytes: 5 << 30, PressureRelief: true})
	host.lines = []string{"Report: " + string(report), "Result: whatever"}
	job := placementMoveJob(t, eng, st, fmt.Sprintf(`{"ruleId":%q,"minAgeHours":24}`, rec.ID))

	fin, _ := runPlacementMoveJob(t, eng, st, job)
	want := "Moved 1 file (512 B); the fast side was under its keep-free amount, so the oldest files moved first; 3 files (5.0 GiB) still to move"
	if fin.Status != "ok" || fin.Summary != want {
		t.Fatalf("summary = %q, want %q", fin.Summary, want)
	}
}

// A rule that is paused, or moves nothing, is skipped without asking the
// machine; a rule that is gone fails the run with what to do.
func TestPlacementMoveJobRuleNotMoving(t *testing.T) {
	ctx := context.Background()
	eng, st, host, rec := placementMoveEnv(t)
	job := placementMoveJob(t, eng, st, fmt.Sprintf(`{"ruleId":%q}`, rec.ID))

	paused, err := st.PausePlacementRule(ctx, rec.ID, rec.Revision)
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	fin, log := runPlacementMoveJob(t, eng, st, job)
	if fin.Status != "ok" || !strings.HasPrefix(fin.Summary, "Skipped: the folder rule for /srv/media is paused") {
		t.Fatalf("paused run = %+v\n%s", fin, log)
	}
	if n := len(host.planned()); n != 0 {
		t.Fatalf("a paused rule was planned %d times", n)
	}

	if _, err := st.ResumePlacementRule(ctx, rec.ID, paused.Revision); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if err := st.DeleteJob(ctx, job.ID); err != nil {
		t.Fatalf("delete job: %v", err)
	}
	// The job's spec names a rule that does not exist any more.
	gone := domain.Job{ID: "move-gone", Name: "Move gone", Kind: jobs.PlacementMoveKind, Schedule: "0 3 * * *", Enabled: true, Spec: json.RawMessage(`{"ruleId":"pl-gone"}`)}
	if err := st.UpsertJob(ctx, gone); err != nil {
		t.Fatalf("save job: %v", err)
	}
	if err := eng.Reload(ctx); err != nil {
		t.Fatalf("reload: %v", err)
	}
	fin, _ = runPlacementMoveJob(t, eng, st, gone)
	if fin.Status != "failed" || !strings.Contains(fin.Summary, "no longer exists") {
		t.Fatalf("gone run = %+v", fin)
	}
}

func TestPlacementMoveJobValidate(t *testing.T) {
	eng, _, _, rec := placementMoveEnv(t)
	for name, spec := range map[string]string{
		"no rule":       `{}`,
		"blank rule":    `{"ruleId":"  "}`,
		"unknown rule":  `{"ruleId":"pl-nope"}`,
		"negative age":  fmt.Sprintf(`{"ruleId":%q,"minAgeHours":-1}`, rec.ID),
		"age too large": fmt.Sprintf(`{"ruleId":%q,"minAgeHours":%d}`, rec.ID, domain.MaxPlacementMinAgeHours+1),
		"not json":      `[`,
	} {
		job := domain.Job{ID: "j", Name: "j", Kind: jobs.PlacementMoveKind, Schedule: "0 3 * * *", Spec: json.RawMessage(spec)}
		if err := eng.ValidateJob(job); err == nil {
			t.Errorf("%s: accepted %s", name, spec)
		}
	}
	ok := domain.Job{ID: "j", Name: "j", Kind: jobs.PlacementMoveKind, Schedule: "0 3 * * *", Spec: json.RawMessage(fmt.Sprintf(`{"ruleId":%q,"minAgeHours":0}`, rec.ID))}
	if err := eng.ValidateJob(ok); err != nil {
		t.Fatalf("valid spec refused: %v", err)
	}
}

// Consent to close the folder is the server's record of who gave it: a
// caller's own consentBy is replaced, an unchanged consent keeps its giver,
// a changed one is given again, and turning it off drops it.
func TestStampPlacementConsent(t *testing.T) {
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	stamp := func(cur, next, actor string) map[string]any {
		t.Helper()
		var curRaw json.RawMessage
		if cur != "" {
			curRaw = json.RawMessage(cur)
		}
		out, err := jobs.StampPlacementConsent(jobs.PlacementMoveKind, curRaw, json.RawMessage(next), actor, at)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(out, &m)
		return m
	}
	m := stamp("", `{"ruleId":"pl_1","closeFolder":true,"consentBy":"someone else","consentAt":"2020-01-01T00:00:00Z"}`, "alice")
	if m["consentBy"] != "alice" || m["consentAt"] != "2026-12-14T09:00:00Z" {
		t.Fatalf("new consent %v", m)
	}
	cur := `{"ruleId":"pl_1","closeFolder":true,"consentBy":"alice","consentAt":"2026-12-01T03:00:00Z"}`
	if m := stamp(cur, `{"ruleId":"pl_1","closeFolder":true,"minAgeHours":5}`, "bob"); m["consentBy"] != "alice" || m["consentAt"] != "2026-12-01T03:00:00Z" {
		t.Fatalf("unchanged consent %v", m)
	}
	if m := stamp(cur, `{"ruleId":"pl_1","closeFolder":true,"stopNfsV3":true}`, "bob"); m["consentBy"] != "bob" {
		t.Fatalf("changed consent %v", m)
	}
	if m := stamp(cur, `{"ruleId":"pl_1","consentBy":"alice","consentAt":"2026-12-01T03:00:00Z"}`, "bob"); m["consentBy"] != nil || m["consentAt"] != nil {
		t.Fatalf("withdrawn consent %v", m)
	}
	if out, _ := jobs.StampPlacementConsent("maint.scrub", nil, json.RawMessage(`{"consentBy":"x"}`), "bob", at); string(out) != `{"consentBy":"x"}` {
		t.Fatalf("another kind changed: %s", out)
	}
}

func TestPlacementMoveJobValidateConsent(t *testing.T) {
	eng, _, _, rec := placementMoveEnv(t)
	for name, spec := range map[string]string{
		"closing without consent": fmt.Sprintf(`{"ruleId":%q,"closeFolder":true}`, rec.ID),
		"nfsv3 without closing":   fmt.Sprintf(`{"ruleId":%q,"stopNfsV3":true}`, rec.ID),
		"consent without closing": fmt.Sprintf(`{"ruleId":%q,"consentBy":"alice","consentAt":"2026-12-01T03:00:00Z"}`, rec.ID),
	} {
		if err := eng.ValidateJob(domain.Job{ID: "j", Name: "j", Kind: jobs.PlacementMoveKind, Spec: json.RawMessage(spec)}); err == nil {
			t.Errorf("%s: accepted %s", name, spec)
		}
	}
}

// A run with the job's consent asks to close the folder, and its window is
// the shares and settings saved now: a share added after the consent is in
// it, one removed is not.
func TestPlacementMoveJobClosingWindowIsCurrent(t *testing.T) {
	ctx := context.Background()
	eng, st, host, rec := placementMoveEnv(t)
	report, _ := json.Marshal(driver.PlacementMoveReport{MovedFiles: 2, MovedBytes: 2 << 20, ClosedMs: 125000})
	host.lines = []string{"Report: " + string(report), "Result: moved"}
	spec, err := jobs.StampPlacementConsent(jobs.PlacementMoveKind, nil, json.RawMessage(fmt.Sprintf(`{"ruleId":%q,"closeFolder":true,"stopNfsV3":true}`, rec.ID)), "alice", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	job := placementMoveJob(t, eng, st, string(spec))
	share := func(name string) domain.Share {
		return domain.Share{Name: name, Path: "/srv/documents", SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}}
	}
	later, _, err := st.SaveShare(ctx, host, share("later"), true)
	if err != nil {
		t.Fatal(err)
	}
	fin, log := runPlacementMoveJob(t, eng, st, job)
	if fin.Status != "ok" || fin.Summary != "Moved 2 files (2.0 MiB); the folder was closed for 2 min 5 s" {
		t.Fatalf("run %+v\n%s", fin, log)
	}
	p := host.planned()[0].Placement
	if !p.Unattended || !p.DisconnectClients || !p.StopNFSv3Exports || p.Window == nil || p.Window.ApprovedBy != "alice" {
		t.Fatalf("request %+v", p)
	}
	names := func(w *domain.PlacementWindow) []string {
		var out []string
		for _, sh := range w.Shares {
			out = append(out, sh.Name)
		}
		return out
	}
	if !slices.Contains(names(p.Window), "later") {
		t.Fatalf("a share added after the consent is not in the window: %v", names(p.Window))
	}
	if _, err := st.DeleteShare(ctx, host, later); err != nil {
		t.Fatal(err)
	}
	runPlacementMoveJob(t, eng, st, job)
	if p := host.planned()[1].Placement; slices.Contains(names(p.Window), "later") {
		t.Fatalf("a removed share is still in the window: %v", names(p.Window))
	}
}

func TestPlacementMoveJobClosingOutcomes(t *testing.T) {
	eng, st, host, rec := placementMoveEnv(t)
	job := placementMoveJob(t, eng, st, fmt.Sprintf(`{"ruleId":%q}`, rec.ID))
	for _, c := range []struct{ line, want string }{
		{"Result: nothing to move; the folder was not closed", "Nothing to move; the folder was not closed"},
		{"Result: skipped, a file was still open: exclusive access to /srv/media was not established: handles were still open", "Skipped, a file was still open: exclusive access to /srv/media was not established: handles were still open It tries again at the next scheduled time."},
	} {
		host.lines = []string{c.line}
		if fin, _ := runPlacementMoveJob(t, eng, st, job); fin.Status != "ok" || fin.Summary != c.want {
			t.Fatalf("run %+v, want %q", fin, c.want)
		}
	}
}
