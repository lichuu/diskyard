package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// programHost has the programs of engines and records what it is asked.
type programHost struct {
	*driver.MockHost
	engines []string
	err     error
	req     domain.BackupRequest
	res     domain.BackupResult
	fail    error
	read    string
}

func (h *programHost) BackupEngines(context.Context) ([]string, error) { return h.engines, h.err }

func (h *programHost) RunBackup(_ context.Context, req domain.BackupRequest, _ io.Writer) (domain.BackupResult, error) {
	h.req = req
	if h.fail != nil {
		return domain.BackupResult{}, h.fail
	}
	return h.res, nil
}

func (h *programHost) ListBackupSnapshots(_ context.Context, _ string, _ domain.RepoCredentials, engine string) ([]domain.BackupSnapshot, error) {
	h.read = engine
	return nil, nil
}

func programEngine(t *testing.T, engines ...string) (*Engine, *store.Store, *programHost) {
	t.Helper()
	st := reportStore(t)
	h := &programHost{MockHost: driver.NewMock(), engines: engines}
	return NewEngine(st, h, nil), st, h
}

func saveBackup(t *testing.T, st *store.Store, id, spec string) domain.Job {
	t.Helper()
	j := domain.Job{ID: id, Name: id, Kind: "backup.restic", Spec: json.RawMessage(spec)}
	if err := st.UpsertJob(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	return j
}

func TestNewBackupJobsGetAProgram(t *testing.T) {
	ctx := context.Background()
	both := []string{"restic", "rustic"}
	for _, c := range []struct {
		name, spec string
		engines    []string
		err        error
		want       string
	}{
		{"rustic installed", `{"repo":"/srv/r","paths":["/srv/a"]}`, both, nil, "rustic"},
		{"rustic alone", `{"repo":"s3:https://h.example/b","paths":["/srv/a"],"engine":""}`, []string{"rustic"}, nil, "rustic"},
		{"no rustic", `{"repo":"/srv/r","paths":["/srv/a"]}`, []string{"restic"}, nil, "restic"},
		{"old or stopped agent", `{"repo":"/srv/r","paths":["/srv/a"]}`, both, errors.New("404"), "restic"},
		{"sftp", `{"repo":"sftp:u@h:/r","paths":["/srv/a"]}`, both, nil, "restic"},
		{"rest", `{"repo":"rest:https://h/","paths":["/srv/a"]}`, both, nil, "rustic"},
		{"an address Rustic cannot use", `{"repo":"rest:https://h/a/../b","paths":["/srv/a"]}`, both, nil, "restic"},
		{"an exclude Rustic cannot apply", `{"repo":"/srv/r","paths":["/srv/a"],"exclude":["?.tmp"]}`, both, nil, "restic"},
		{"named restic", `{"repo":"/srv/r","paths":["/srv/a"],"engine":"restic"}`, both, nil, "restic"},
		{"named rustic, not installed", `{"repo":"/srv/r","paths":["/srv/a"],"engine":"rustic"}`, nil, nil, "rustic"},
		{"null", `{"repo":"/srv/r","paths":["/srv/a"],"engine":null}`, both, nil, "rustic"},
		{"null, no rustic", `{"repo":"/srv/r","paths":["/srv/a"],"engine":null}`, []string{"restic"}, nil, "restic"},
	} {
		e, _, h := programEngine(t, c.engines...)
		h.err = c.err
		spec, err := e.ChooseBackupEngine(ctx, "backup.restic", json.RawMessage(c.spec), nil)
		if err != nil || specField(spec, "engine") != c.want {
			t.Errorf("%s: %s, %v; want %s", c.name, spec, err, c.want)
		}
	}

	// A program named for a repository it cannot write is refused.
	e, st, _ := programEngine(t, both...)
	for _, bad := range []string{
		`{"repo":"rest:https://h/a/../b","paths":["/srv/a"],"engine":"rustic"}`,
		`{"repo":"/srv/r","paths":["/srv/a"],"engine":"rustic","exclude":["[^a]*"]}`,
		`{"repo":"/srv/r","paths":["/srv/a"],"engine":"rustic","exclude":["a"]}`,
		`{"repo":"/srv/r","paths":["/srv/a"],"engine":"borg"}`,
		`{"repo":"/srv/r","paths":["/srv/a"],"engine":5}`,
	} {
		if err := e.ValidateJob(domain.Job{ID: "x", Name: "x", Kind: "backup.restic", Spec: json.RawMessage(bad)}); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}

	// A folder reached through a symbolic link: restic by default, and
	// refused for Rustic. One that does not exist yet changes nothing.
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	linked := `{"repo":"/srv/r","paths":["` + filepath.Join(root, "link") + `"]}`
	if spec, _ := e.ChooseBackupEngine(ctx, "backup.restic", json.RawMessage(linked), nil); specField(spec, "engine") != "restic" {
		t.Errorf("a source through a link: %s", spec)
	}
	err := e.ValidateJob(domain.Job{ID: "x", Name: "x", Kind: "backup.restic", Spec: json.RawMessage(`{"repo":"/srv/r","engine":"rustic","paths":["` + filepath.Join(root, "link") + `"]}`)})
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("Rustic for a source through a link: %v", err)
	}
	for _, p := range []string{filepath.Join(root, "real"), filepath.Join(root, "not-yet")} {
		spec, _ := e.ChooseBackupEngine(ctx, "backup.restic", json.RawMessage(`{"repo":"/srv/r","paths":["`+p+`"]}`), nil)
		if specField(spec, "engine") != "rustic" {
			t.Errorf("%s: %s", p, spec)
		}
		if err := e.ValidateJob(domain.Job{ID: "x", Name: "x", Kind: "backup.restic", Spec: spec}); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}

	// A verify job reads with the program of the job that writes.
	verify := json.RawMessage(`{"repo":"/srv/r/"}`)
	if spec, _ := e.ChooseBackupEngine(ctx, "backup.verify", verify, nil); string(spec) != string(verify) {
		t.Fatalf("no backup job: %s", spec)
	}
	saveBackup(t, st, "b", `{"repo":"/srv/r","paths":["/srv/a"],"engine":"rustic"}`)
	if spec, _ := e.ChooseBackupEngine(ctx, "backup.verify", verify, nil); specField(spec, "engine") != "rustic" {
		t.Fatalf("verify: %s", spec)
	}
	if spec, _ := e.ChooseBackupEngine(ctx, "backup.verify", json.RawMessage(`{"repo":"/srv/r","engine":"restic"}`), nil); specField(spec, "engine") != "restic" {
		t.Fatalf("verify: %s", spec)
	}
}

// A job of 2.0.0 names no program: it runs restic, and nothing but its
// owner's choice writes one into it.
func TestStoredJobWithoutAProgramStaysWithRestic(t *testing.T) {
	ctx := context.Background()
	e, st, h := programEngine(t, "restic", "rustic")
	const old = `{"keepDaily":7,"paths":["/srv/a"],"repo":"/srv/r"}`
	saveBackup(t, st, "j", old)
	j, err := e.UpdateJob(ctx, "j", JobChange{Name: new("renamed"), Spec: json.RawMessage(old)})
	if err != nil || string(j.Spec) != old {
		t.Fatalf("%s, %v", j.Spec, err)
	}
	var s backupSpec
	if err := json.Unmarshal(j.Spec, &s); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(s); strings.Contains(string(b), "engine") {
		t.Fatalf("%s", b)
	}
	d := &backupDriver{store: st, host: h}
	h.MockHost.SetSourceState("/srv/a", domain.SourceState{Exists: true, IsDir: true, MountPoint: "/srv"})
	if _, err := d.Run(ctx, "j", j.Spec, io.Discard); err != nil {
		t.Fatal(err)
	}
	if h.req.Engine != "" || h.req.PruneChecked {
		t.Fatalf("%+v", h.req)
	}
	if _, err := e.BackupSnapshots(ctx, "j", ""); err != nil || h.read != "" {
		t.Fatalf("read with %q, %v", h.read, err)
	}
}

func TestRusticPruneGateIsPerJobRepositoryAndSwitch(t *testing.T) {
	ctx := context.Background()
	e, st, h := programEngine(t, "restic", "rustic")
	h.MockHost.SetSourceState("/srv/a", domain.SourceState{Exists: true, IsDir: true, MountPoint: "/srv"})
	const rustic = `{"repo":"/srv/r","paths":["/srv/a"],"keepDaily":7,"pruneEvery":"week","engine":"rustic"}`
	saveBackup(t, st, "j", rustic)
	d := &backupDriver{store: st, host: h}
	run := func(passed, pruned bool) {
		t.Helper()
		h.res = domain.BackupResult{Summary: "ok", Engine: "rustic", Pruned: pruned, PruneChecked: passed}
		j, err := st.GetJob(ctx, "j")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Run(ctx, "j", j.Spec, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	edit := func(from, to string) {
		t.Helper()
		j, _ := st.GetJob(ctx, "j")
		spec := strings.Replace(string(j.Spec), from, to, 1)
		if !strings.Contains(string(j.Spec), from) {
			t.Fatalf("%s is not in %s", from, j.Spec)
		}
		if _, err := e.UpdateJob(ctx, "j", JobChange{Name: new("j"), Spec: json.RawMessage(spec)}); err != nil {
			t.Fatal(err)
		}
	}

	run(false, false)
	if h.req.PruneChecked || h.req.Engine != "rustic" || h.req.SkipPrune {
		t.Fatalf("first run: %+v", h.req)
	}
	run(true, true) // the prune left out last time is still due
	if h.req.SkipPrune {
		t.Fatal("a prune that did not happen was recorded")
	}
	run(true, false)
	if !h.req.PruneChecked || !h.req.SkipPrune {
		t.Fatalf("after the check: %+v", h.req)
	}
	edit(`"keepDaily":7`, `"keepDaily":9`)
	if run(true, false); !h.req.PruneChecked {
		t.Fatal("an unrelated edit asked for the check again")
	}
	// To restic and back, or to another repository and back, without a
	// run between: nothing was written in between.
	edit(`"engine":"rustic"`, `"engine":"restic"`)
	edit(`"engine":"restic"`, `"engine":"rustic"`)
	if run(true, true); !h.req.PruneChecked {
		t.Fatal("checked again after a switch with no run")
	}
	edit(`"/srv/r"`, `"/srv/r2"`)
	edit(`"/srv/r2"`, `"/srv/r"`)
	if run(true, true); !h.req.PruneChecked {
		t.Fatal("checked again after a move with no run")
	}
	// Another repository is not checked; the same one written another way
	// is.
	edit(`"/srv/r"`, `"/srv/r2"`)
	if run(true, true); h.req.PruneChecked {
		t.Fatal("another repository counted as checked")
	}
	edit(`"/srv/r2"`, `"s3:https://h.example/b/r2"`)
	run(true, true)
	edit(`"s3:https://h.example/b/r2"`, `"s3:https://h.example:443/b/r2/"`)
	if run(true, true); !h.req.PruneChecked {
		t.Fatal("the same repository did not count as checked")
	}
	edit(`"s3:https://h.example:443/b/r2/"`, `"/srv/r"`)
	if run(true, true); h.req.PruneChecked {
		t.Fatal("not checked again for another repository")
	}
	// What 2.1.0 stored, the address as written, does not count.
	if err := st.SetMetaFlag(ctx, pruneCheckedKeyPrefix+"j", "/srv/r"); err != nil {
		t.Fatal(err)
	}
	if run(true, true); h.req.PruneChecked {
		t.Fatal("a flag of 2.1.0 counted")
	}
	// A run with restic, however the spec was changed: restic reports the
	// repository unchecked, and the job keeps what it reports.
	h.res = domain.BackupResult{Summary: "ok", Engine: "restic", Pruned: true}
	if _, err := d.Run(ctx, "j", json.RawMessage(strings.Replace(rustic, `,"engine":"rustic"`, "", 1)), io.Discard); err != nil {
		t.Fatal(err)
	}
	if run(true, true); h.req.PruneChecked {
		t.Fatal("not checked again after a run with restic")
	}
	// A run that fails: what it wrote is not known to be checked.
	if run(true, false); !h.req.PruneChecked {
		t.Fatal("not recorded")
	}
	h.fail = errors.New("network down")
	if _, err := d.Run(ctx, "j", json.RawMessage(rustic), io.Discard); err == nil {
		t.Fatal("the failure was lost")
	}
	h.fail = nil
	if run(true, true); h.req.PruneChecked {
		t.Fatal("not checked again after a failed run")
	}

	// An edit by a client that does not know the field keeps the program.
	edit(`"engine":"rustic",`, "")
	if j, _ := st.GetJob(ctx, "j"); specField(j.Spec, "engine") != "rustic" {
		t.Fatalf("switched by an unrelated edit: %s", j.Spec)
	}
	for _, none := range []string{`"engine":null,`, `"engine":"",`} {
		edit(`"engine":"rustic",`, none)
		if j, _ := st.GetJob(ctx, "j"); specField(j.Spec, "engine") != "rustic" {
			t.Fatalf("switched by an edit with %s: %s", none, j.Spec)
		}
	}
	if _, err := e.BackupSnapshots(ctx, "j", ""); err != nil || h.read != "rustic" {
		t.Fatalf("read with %q, %v", h.read, err)
	}
	if _, err := e.BackupSnapshots(ctx, "j", "restic"); err != nil || h.read != "restic" {
		t.Fatalf("read with %q, %v", h.read, err)
	}
}

func TestEngineEditsPreserveSpecNumbers(t *testing.T) {
	e, _, _ := programEngine(t, "restic")
	next := json.RawMessage(`{"repo":"/r","paths":["/srv/example"],"limit":9007199254740993}`)
	created, err := e.ChooseBackupEngine(t.Context(), "backup.restic", next, nil)
	if err != nil || !strings.Contains(string(created), `"limit":9007199254740993`) {
		t.Errorf("engine choice changed an unrelated number: %s (%v)", created, err)
	}
	edited, err := keepBackupEngine("backup.restic", json.RawMessage(`{"engine":"rustic"}`), next)
	if err != nil || !strings.Contains(string(edited), `"limit":9007199254740993`) {
		t.Errorf("engine edit changed an unrelated number: %s (%v)", edited, err)
	}
}

// Every step of an edit that rewrites the spec keeps its numbers, and two
// large numbers that differ are a change.
func TestSpecEditsKeepLargeNumbers(t *testing.T) {
	const limit = `"limit":9007199254740993`
	next := json.RawMessage(`{"ruleId":"r","closeFolder":true,"nested":{` + limit + `}}`)
	secret, err := keepSecretName(json.RawMessage(`{"secretName":"s"}`), next, false)
	if err != nil || !strings.Contains(string(secret), limit) {
		t.Errorf("keeping the secret name: %s (%v)", secret, err)
	}
	consent, err := StampPlacementConsent(PlacementMoveKind, nil, next, "alice", time.Now())
	if err != nil || !strings.Contains(string(consent), limit) {
		t.Errorf("recording the consent: %s (%v)", consent, err)
	}
	saved, err := SaveJobSecrets(t.Context(), reportStore(t), domain.Job{ID: "j", Kind: PlacementMoveKind, Spec: next}, "fixture", nil, nil)
	if err != nil || !strings.Contains(string(saved), limit) {
		t.Errorf("saving a secret: %s (%v)", saved, err)
	}
	a, b := json.RawMessage(`{"limit":9007199254740992}`), json.RawMessage(`{`+limit+`}`)
	if !runChangesContent(JobChange{}, a, b) || canonicalJSON(a) == canonicalJSON(b) {
		t.Error("two different numbers compare equal")
	}
	if runChangesContent(JobChange{}, b, json.RawMessage(`{ `+limit+`, "keepDaily": 3 }`)) {
		t.Error("a change of retention counts as a change of content")
	}
}

// Another program is the owner's choice, for every job on a restic
// repository, and is refused where the program cannot do that job.
func TestSetProgram(t *testing.T) {
	ctx := context.Background()
	e, st, h := programEngine(t, "restic", "rustic")
	save := func(id, kind, spec string) {
		t.Helper()
		if err := st.UpsertJob(ctx, domain.Job{ID: id, Name: id, Kind: kind, Spec: json.RawMessage(spec)}); err != nil {
			t.Fatal(err)
		}
	}
	save("backup", "backup.restic", `{"repo":"/srv/r","paths":["/srv/a"],"keepDaily":7}`)
	save("verify", "backup.verify", `{"repo":"/srv/r"}`)
	save("watch", "backup.watch", `{"tool":"restic","repo":"/srv/r"}`)
	for _, id := range []string{"backup", "verify", "watch"} {
		for _, program := range []string{"rustic", "restic"} {
			j, err := e.SetProgram(ctx, id, program, false, "someone")
			if err != nil || specField(j.Spec, "engine") != program || specField(j.Spec, "repo") != "/srv/r" {
				t.Errorf("%s to %s: %s, %v", id, program, j.Spec, err)
			}
		}
	}
	// Already the program: nothing is written into the job.
	save("old", "backup.restic", `{"repo":"/srv/r","paths":["/srv/a"]}`)
	if j, err := e.SetProgram(ctx, "old", "restic", false, ""); err != nil || specField(j.Spec, "engine") != "" {
		t.Errorf("%s, %v", j.Spec, err)
	}
	// An edit that does not name the program keeps it.
	if _, err := e.SetProgram(ctx, "watch", "rustic", false, ""); err != nil {
		t.Fatal(err)
	}
	if j, err := e.UpdateJob(ctx, "watch", JobChange{Spec: json.RawMessage(`{"tool":"restic","repo":"/srv/r","maxAgeHours":5}`)}); err != nil || specField(j.Spec, "engine") != "rustic" {
		t.Errorf("%s, %v", j.Spec, err)
	}

	save("sftp", "backup.restic", `{"repo":"sftp:u@h:/r","paths":["/srv/a"]}`)
	save("sftp-watch", "backup.watch", `{"tool":"restic","repo":"sftp:u@h:/r"}`)
	save("exclude", "backup.restic", `{"repo":"/srv/r","paths":["/srv/a"],"exclude":["?.tmp"]}`)
	save("borg", "backup.watch", `{"tool":"borg","repo":"/srv/b"}`)
	save("scrub", "maint.scrub", `{"pool":"tank"}`)
	for id, want := range map[string]string{"sftp": "SSH key", "sftp-watch": "SSH key", "exclude": "?.tmp", "borg": "no program", "scrub": "no program", "none": ""} {
		if _, err := e.SetProgram(ctx, id, "rustic", true, ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", id, err, want)
		}
	}
	for _, program := range []string{"", "borg", "Rustic"} {
		if _, err := e.SetProgram(ctx, "backup", program, true, ""); !IsInvalid(err) {
			t.Errorf("%q: %v", program, err)
		}
	}
	// With its key stored, an SFTP repository is Rustic's too, and a new
	// job gets it.
	if err := SaveRepoCredentials(ctx, st, "restic", "sftp:u@h:/r", map[string]string{domain.SSHKeyCredential: "KEY"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetProgram(ctx, "sftp", "rustic", false, ""); err != nil {
		t.Error(err)
	}
	if got := e.DefaultBackupEngine(ctx, "sftp:u@h:/r", []string{"/srv/a"}, nil, nil); got != "rustic" {
		t.Errorf("a new job gets %s", got)
	}
	if got := e.DefaultBackupEngine(ctx, "sftp:u@h:/other", []string{"/srv/a"}, nil, map[string]string{domain.SSHKeyCredential: "KEY"}); got != "rustic" {
		t.Errorf("a new job that brings its key gets %s", got)
	}
	// Not installed, and an agent that does not answer.
	h.engines = []string{"restic"}
	if _, err := e.SetProgram(ctx, "backup", "rustic", false, ""); err == nil || !strings.Contains(err.Error(), "rustic is not installed") {
		t.Errorf("%v", err)
	}
	h.err = errors.New("no agent")
	if _, err := e.SetProgram(ctx, "backup", "rustic", false, ""); err != nil {
		t.Error(err)
	}
}

func TestWatchEngine(t *testing.T) {
	d := &backupWatchDriver{}
	for spec, ok := range map[string]bool{
		`{"tool":"restic","repo":"/r","engine":"rustic"}`: true,
		`{"tool":"restic","repo":"/r","engine":"borg"}`:   false,
		`{"tool":"borg","repo":"/r","engine":"rustic"}`:   false,
	} {
		if err := d.Validate(json.RawMessage(spec)); (err == nil) != ok {
			t.Errorf("%s: %v", spec, err)
		}
	}
}
