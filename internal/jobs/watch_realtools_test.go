//go:build realtools

package jobs

// Runs backup.watch jobs against real restic, Borg, Kopia and Proxmox
// Backup Server repositories, through the root agent as the server runs
// them and again in process, in a throwaway container (see
// test/backup_watch_realtools.sh):
//
//	DISKYARD_WATCH_REALTOOLS=1 ./watch.test -test.run TestRealBackupWatch
//
// The Proxmox Backup Server cases need a running server: DISKYARD_PBS_REPO
// (user@realm@host:datastore, empty, the user may back up to it),
// DISKYARD_PBS_EMPTY_REPO (another, left empty), DISKYARD_PBS_PASSWORD and
// DISKYARD_PBS_FINGERPRINT. Without them those cases are skipped.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"diskyard/internal/agent"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// realWatch runs watch jobs the two ways the server can: through an
// engine whose host is a real agent on a socket, and with the job's
// driver alone, which runs the tool itself.
type realWatch struct {
	st      *store.Store
	eng     *Engine
	local   *backupWatchDriver
	secrets []string
	n       int
}

type watchOutcome struct {
	ok      bool
	summary string
	log     string
}

func newRealWatch(t *testing.T, roots []string) *realWatch {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	sock := filepath.Join(dir, "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &agent.Server{
		Host:        driver.NewLinux(),
		AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true},
		Policy:      agent.Policy{ShareRoots: roots},
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	t.Cleanup(func() { cancel(); <-errCh })
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent socket did not appear")
		}
	}
	return &realWatch{st: st, eng: NewEngine(st, agent.NewClient(sock), nil), local: &backupWatchDriver{store: st}}
}

// secret makes a throwaway password that no output may show.
func (w *realWatch) secret(t *testing.T) string {
	t.Helper()
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	s := "pw-" + hex.EncodeToString(b)
	w.secrets = append(w.secrets, s)
	return s
}

// run triggers a watch job with spec, gives it password through the
// secret store as the UI does, and checks that both ways agree and that
// no password shows.
func (w *realWatch) run(t *testing.T, spec map[string]any, password string) watchOutcome {
	t.Helper()
	ctx := context.Background()
	w.n++
	id := fmt.Sprintf("watch-%d", w.n)
	if password != "" {
		name := "job:" + id + ":secret"
		if err := w.st.PutSecret(ctx, name, []byte(password)); err != nil {
			t.Fatal(err)
		}
		spec["secretName"] = name
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	job := domain.Job{ID: id, Name: id, Kind: "backup.watch", Enabled: true, Spec: raw}
	if err := w.st.UpsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	run, err := w.eng.Trigger(ctx, id, "manual")
	if err != nil {
		t.Fatal(err)
	}
	var fin domain.JobRun
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(50 * time.Millisecond) {
		runs, _ := w.st.ListJobRuns(ctx, id, 5)
		if len(runs) > 0 && runs[0].ID == run.ID && runs[0].Status != "running" {
			fin = runs[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not finish", raw)
		}
	}
	logText, _ := w.st.GetJobRunLog(ctx, run.ID)
	got := watchOutcome{ok: fin.Status == "ok", summary: fin.Summary, log: logText}
	paths, _ := spec["paths"].([]string)
	if _, saved := LoadWatchResult(ctx, w.st, id); saved != (got.ok && len(paths) > 0) {
		t.Errorf("%s: status %s, folder times saved=%v", raw, fin.Status, saved)
	}

	var buf bytes.Buffer
	sum, err := w.local.Run(ctx, id, raw, &buf)
	local := watchOutcome{ok: err == nil, summary: sum, log: buf.String()}
	if err != nil {
		local.summary = err.Error()
	}
	if local.ok != got.ok {
		t.Errorf("%s: through the agent ok=%v (%s), in process ok=%v (%s)", raw, got.ok, got.summary, local.ok, local.summary)
	}
	for _, out := range []string{got.summary, got.log, local.summary, local.log} {
		for _, s := range w.secrets {
			if strings.Contains(out, s) {
				t.Errorf("%s: a password shows in the output:\n%s", raw, strings.ReplaceAll(out, s, "<PASSWORD>"))
			}
		}
	}
	t.Logf("%s\n  -> %s: %s", raw, fin.Status, got.summary)
	return got
}

func (w *realWatch) wantOK(t *testing.T, spec map[string]any, password string, inLog ...string) watchOutcome {
	t.Helper()
	got := w.run(t, spec, password)
	if !got.ok {
		t.Errorf("want ok, got failed: %s\n%s", got.summary, got.log)
	}
	for _, s := range inLog {
		if !strings.Contains(got.log, s) {
			t.Errorf("the log should say %q:\n%s", s, got.log)
		}
	}
	return got
}

func (w *realWatch) wantFail(t *testing.T, spec map[string]any, password, why string) {
	t.Helper()
	got := w.run(t, spec, password)
	if got.ok {
		t.Errorf("want failed (%s), got ok: %s\n%s", why, got.summary, got.log)
	} else if !strings.Contains(got.summary, why) {
		t.Errorf("want failed with %q, got: %s", why, got.summary)
	}
}

// realTool runs a backup tool to make a repository or a snapshot.
func realTool(t *testing.T, env []string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

func watchSpec(toolName, repo string, extra ...any) map[string]any {
	m := map[string]any{"tool": toolName, "repo": repo}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i].(string)] = extra[i+1]
	}
	return m
}

func dirs(p ...string) []string { return p }

// realFolders are the folders the backups hold, under root/data.
type realFolders struct {
	data, photos, photos2024, docs, music, video, games string
}

func makeRealFolders(t *testing.T, root string) realFolders {
	t.Helper()
	data := filepath.Join(root, "data")
	f := realFolders{
		data:       data,
		photos:     filepath.Join(data, "photos"),
		photos2024: filepath.Join(data, "photos", "2024"),
		docs:       filepath.Join(data, "docs"),
		music:      filepath.Join(data, "music"),
		video:      filepath.Join(data, "video"),
		games:      filepath.Join(data, "games"),
	}
	for _, d := range []string{f.photos2024, f.docs, f.music, f.video, f.games} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "file.txt"), []byte(d+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// oldTime is well past the default 48 hours.
func oldTime() time.Time { return time.Now().Add(-100 * time.Hour).Truncate(time.Second) }

func TestRealBackupWatch(t *testing.T) {
	if os.Getenv("DISKYARD_WATCH_REALTOOLS") == "" {
		t.Skip("DISKYARD_WATCH_REALTOOLS is not set")
	}
	root := t.TempDir()
	w := newRealWatch(t, []string{root})
	f := makeRealFolders(t, root)
	_, zoneOffset := time.Now().Zone()
	t.Logf("local time zone %s (UTC%+.1fh)", time.Local, float64(zoneOffset)/3600)

	t.Run("restic", func(t *testing.T) { realResticWatch(t, w, root, f) })
	t.Run("borg", func(t *testing.T) { realBorgWatch(t, w, root, f) })
	t.Run("kopia", func(t *testing.T) { realKopiaWatch(t, w, root, f) })
	t.Run("pbs", func(t *testing.T) { realPBSWatch(t, w, f) })
}

func realResticWatch(t *testing.T, w *realWatch, root string, f realFolders) {
	t.Log(strings.TrimSpace(realTool(t, nil, "restic", "version")))
	pw := w.secret(t)
	repo := filepath.Join(root, "restic")
	env := []string{"RESTIC_REPOSITORY=" + repo, "RESTIC_PASSWORD=" + pw}
	realTool(t, env, "restic", "init")
	realTool(t, env, "restic", "backup", f.photos, f.docs)
	realTool(t, env, "restic", "backup", "--time", oldTime().Format("2006-01-02 15:04:05"), f.music)
	realTool(t, env, "restic", "backup", "--host", "elsewhere", f.video)
	// A folder backed up long ago and again now counts by the new snapshot.
	realTool(t, env, "restic", "backup", "--time", oldTime().Format("2006-01-02 15:04:05"), f.games)
	realTool(t, env, "restic", "backup", f.games)

	oldRepo := filepath.Join(root, "restic-old")
	oldEnv := []string{"RESTIC_REPOSITORY=" + oldRepo, "RESTIC_PASSWORD=" + pw}
	realTool(t, oldEnv, "restic", "init")
	realTool(t, oldEnv, "restic", "backup", "--time", oldTime().Format("2006-01-02 15:04:05"), f.photos)

	emptyRepo := filepath.Join(root, "restic-empty")
	realTool(t, []string{"RESTIC_REPOSITORY=" + emptyRepo, "RESTIC_PASSWORD=" + pw}, "restic", "init")
	host, _ := os.Hostname()

	t.Run("covered", func(t *testing.T) {
		w.wantOK(t, watchSpec("restic", repo, "paths", dirs(f.photos)), pw, f.photos+": newest snapshot")
		w.wantOK(t, watchSpec("restic", repo, "paths", dirs(f.photos2024, f.docs)), pw)
		w.wantOK(t, watchSpec("restic", repo, "paths", dirs(f.games)), pw)
		w.wantOK(t, watchSpec("restic", repo), pw)
	})
	t.Run("named folder missing", func(t *testing.T) {
		w.wantFail(t, watchSpec("restic", repo, "paths", dirs(f.photos, filepath.Join(f.data, "nowhere"))), pw, "no snapshot holds "+filepath.Join(f.data, "nowhere"))
		// Only some of data's folders are in a snapshot: data is not.
		w.wantFail(t, watchSpec("restic", repo, "paths", dirs(f.data)), pw, "no snapshot holds "+f.data)
	})
	t.Run("other host", func(t *testing.T) {
		w.wantOK(t, watchSpec("restic", repo, "paths", dirs(f.video)), pw)
		w.wantFail(t, watchSpec("restic", repo, "paths", dirs(f.video), "host", host), pw, "no snapshot holds "+f.video)
	})
	t.Run("old", func(t *testing.T) {
		w.wantFail(t, watchSpec("restic", repo, "paths", dirs(f.photos, f.music)), pw, "the newest snapshot of "+f.music+" is 10")
		w.wantFail(t, watchSpec("restic", oldRepo), pw, "backup overdue: newest snapshot is 10")
		w.wantFail(t, watchSpec("restic", oldRepo, "paths", dirs(f.photos)), pw, "the newest snapshot of "+f.photos+" is 10")
	})
	t.Run("empty", func(t *testing.T) {
		w.wantFail(t, watchSpec("restic", emptyRepo), pw, "has no snapshots")
		w.wantFail(t, watchSpec("restic", emptyRepo, "paths", dirs(f.photos)), pw, "no snapshot holds")
	})
	t.Run("wrong password", func(t *testing.T) {
		w.wantFail(t, watchSpec("restic", repo, "paths", dirs(f.photos)), w.secret(t), "wrong password")
	})
	t.Run("unreachable", func(t *testing.T) {
		w.wantFail(t, watchSpec("restic", filepath.Join(root, "restic-missing"), "paths", dirs(f.photos)), pw, "does not exist")
		w.wantFail(t, watchSpec("restic", "sftp://root@127.0.0.1:1//srv/restic", "paths", dirs(f.photos)), pw, "restic snapshots failed")
	})
}

func realBorgWatch(t *testing.T, w *realWatch, root string, f realFolders) {
	t.Log(strings.TrimSpace(realTool(t, nil, "borg", "--version")))
	pw := w.secret(t)
	env := []string{"BORG_PASSPHRASE=" + pw}
	// --timestamp is UTC.
	stamp := oldTime().UTC().Format("2006-01-02T15:04:05")
	repo := filepath.Join(root, "borg")
	realTool(t, env, "borg", "init", "-e", "repokey", repo)
	realTool(t, env, "borg", "create", repo+"::fresh", f.photos, f.docs)
	realTool(t, env, "borg", "create", "--timestamp", stamp, repo+"::old", f.music)

	oldRepo := filepath.Join(root, "borg-old")
	realTool(t, env, "borg", "init", "-e", "repokey", oldRepo)
	realTool(t, env, "borg", "create", "--timestamp", stamp, oldRepo+"::old", f.photos)

	// Borg 1.x lists times in local time with no zone. Read as UTC, this
	// archive would look 14 hours younger in a UTC+14 zone: inside 48 hours.
	lateRepo := filepath.Join(root, "borg-late")
	realTool(t, env, "borg", "init", "-e", "repokey", lateRepo)
	realTool(t, env, "borg", "create", "--timestamp", time.Now().Add(-55*time.Hour).UTC().Format("2006-01-02T15:04:05"), lateRepo+"::late", f.photos)

	emptyRepo := filepath.Join(root, "borg-empty")
	realTool(t, env, "borg", "init", "-e", "repokey", emptyRepo)

	const notChecked = "listing does not say which folders a snapshot holds"
	t.Run("covered", func(t *testing.T) {
		got := w.wantOK(t, watchSpec("borg", repo, "paths", dirs(f.photos, f.docs)), pw, notChecked, f.photos+": newest snapshot 0.")
		if !strings.Contains(got.summary, "folders not confirmed") {
			t.Errorf("the summary should say the folders were not confirmed: %s", got.summary)
		}
		w.wantOK(t, watchSpec("borg", repo), pw)
	})
	t.Run("named folder not checked", func(t *testing.T) {
		// Borg cannot tell: the folder is taken as set, and the log says so.
		w.wantOK(t, watchSpec("borg", repo, "paths", dirs(f.games)), pw, notChecked)
	})
	t.Run("old", func(t *testing.T) {
		w.wantFail(t, watchSpec("borg", oldRepo), pw, "backup overdue: newest snapshot is 10")
		w.wantFail(t, watchSpec("borg", oldRepo, "paths", dirs(f.photos)), pw, "the newest snapshot of "+f.photos+" is 10")
		w.wantFail(t, watchSpec("borg", lateRepo, "paths", dirs(f.photos)), pw, "the newest snapshot of "+f.photos+" is 55.0h old")
	})
	t.Run("empty", func(t *testing.T) {
		w.wantFail(t, watchSpec("borg", emptyRepo), pw, "has no snapshots")
		w.wantFail(t, watchSpec("borg", emptyRepo, "paths", dirs(f.photos)), pw, "no snapshot holds")
	})
	t.Run("wrong password", func(t *testing.T) {
		w.wantFail(t, watchSpec("borg", repo, "paths", dirs(f.photos)), w.secret(t), "borg list failed")
	})
	t.Run("unreachable", func(t *testing.T) {
		w.wantFail(t, watchSpec("borg", filepath.Join(root, "borg-missing"), "paths", dirs(f.photos)), pw, "borg list failed")
		w.wantFail(t, watchSpec("borg", "ssh://root@127.0.0.1:1/./borg", "paths", dirs(f.photos)), pw, "borg list failed")
	})
}

func realKopiaWatch(t *testing.T, w *realWatch, root string, f realFolders) {
	t.Log(strings.TrimSpace(realTool(t, nil, "kopia", "--version")))
	pw := w.secret(t)
	env := []string{"KOPIA_PASSWORD=" + pw, "KOPIA_CHECK_FOR_UPDATES=false"}
	// --start-time takes a zone; the end time follows it.
	start := oldTime().UTC().Format("2006-01-02 15:04:05") + " UTC"
	create := func(name string) (string, string) {
		dir, cfg := filepath.Join(root, name), filepath.Join(root, name+".config")
		realTool(t, env, "kopia", "repository", "create", "filesystem", "--path", dir, "--config-file", cfg, "--no-persist-credentials")
		return dir, cfg
	}
	dir, cfg := create("kopia")
	realTool(t, env, "kopia", "snapshot", "create", f.photos, f.docs, "--config-file", cfg)
	realTool(t, env, "kopia", "snapshot", "create", f.music, "--start-time", start, "--config-file", cfg)
	realTool(t, env, "kopia", "snapshot", "create", f.games, "--start-time", start, "--config-file", cfg)
	realTool(t, env, "kopia", "snapshot", "create", f.games, "--config-file", cfg)
	// The same repository with its password kept in its own config.
	keptCfg := filepath.Join(root, "kopia-kept.config")
	realTool(t, env, "kopia", "repository", "connect", "filesystem", "--path", dir, "--config-file", keptCfg)

	_, oldCfg := create("kopia-old")
	realTool(t, env, "kopia", "snapshot", "create", f.photos, "--start-time", start, "--config-file", oldCfg)
	_, emptyCfg := create("kopia-empty")
	goneDir, goneCfg := create("kopia-gone")
	realTool(t, env, "kopia", "snapshot", "create", f.photos, "--config-file", goneCfg)
	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}

	t.Run("covered", func(t *testing.T) {
		w.wantOK(t, watchSpec("kopia", cfg, "paths", dirs(f.photos)), pw, f.photos+": newest snapshot")
		w.wantOK(t, watchSpec("kopia", cfg, "paths", dirs(f.photos2024, f.docs)), pw)
		w.wantOK(t, watchSpec("kopia", cfg, "paths", dirs(f.games)), pw)
		w.wantOK(t, watchSpec("kopia", cfg), pw)
		w.wantOK(t, watchSpec("kopia", keptCfg, "paths", dirs(f.photos)), "")
	})
	t.Run("named folder missing", func(t *testing.T) {
		w.wantFail(t, watchSpec("kopia", cfg, "paths", dirs(f.photos, f.video)), pw, "no snapshot holds "+f.video)
		w.wantFail(t, watchSpec("kopia", cfg, "paths", dirs(f.data)), pw, "no snapshot holds "+f.data)
	})
	t.Run("old", func(t *testing.T) {
		w.wantFail(t, watchSpec("kopia", cfg, "paths", dirs(f.photos, f.music)), pw, "the newest snapshot of "+f.music+" is 10")
		w.wantFail(t, watchSpec("kopia", oldCfg), pw, "backup overdue: newest snapshot is 10")
		w.wantFail(t, watchSpec("kopia", oldCfg, "paths", dirs(f.photos)), pw, "the newest snapshot of "+f.photos+" is 10")
	})
	t.Run("empty", func(t *testing.T) {
		w.wantFail(t, watchSpec("kopia", emptyCfg), pw, "has no snapshots")
		w.wantFail(t, watchSpec("kopia", emptyCfg, "paths", dirs(f.photos)), pw, "no snapshot holds")
	})
	t.Run("wrong password", func(t *testing.T) {
		w.wantFail(t, watchSpec("kopia", cfg, "paths", dirs(f.photos)), w.secret(t), "invalid repository password")
	})
	t.Run("unreachable", func(t *testing.T) {
		w.wantFail(t, watchSpec("kopia", goneCfg, "paths", dirs(f.photos)), pw, "kopia snapshot failed")
		w.wantFail(t, watchSpec("kopia", filepath.Join(root, "kopia-missing.config"), "paths", dirs(f.photos)), pw, "kopia snapshot failed")
	})
}

func realPBSWatch(t *testing.T, w *realWatch, f realFolders) {
	repo, emptyRepo := os.Getenv("DISKYARD_PBS_REPO"), os.Getenv("DISKYARD_PBS_EMPTY_REPO")
	pw, fp := os.Getenv("DISKYARD_PBS_PASSWORD"), os.Getenv("DISKYARD_PBS_FINGERPRINT")
	if repo == "" || emptyRepo == "" || pw == "" || fp == "" {
		t.Skip("no Proxmox Backup Server: DISKYARD_PBS_REPO, DISKYARD_PBS_EMPTY_REPO, DISKYARD_PBS_PASSWORD, DISKYARD_PBS_FINGERPRINT")
	}
	w.secrets = append(w.secrets, pw)
	t.Log(strings.TrimSpace(realTool(t, nil, "proxmox-backup-client", "version")))
	env := []string{"PBS_PASSWORD=" + pw, "PBS_FINGERPRINT=" + fp, "PBS_REPOSITORY=" + repo}
	realTool(t, env, "proxmox-backup-client", "backup", "photos.pxar:"+f.photos, "docs.pxar:"+f.docs, "--backup-id", "nas")
	realTool(t, env, "proxmox-backup-client", "backup", "music.pxar:"+f.music, "--backup-id", "old",
		"--backup-time", strconv.FormatInt(oldTime().Unix(), 10))

	// user@realm@host:datastore -> user@realm@host:1:datastore, a closed port.
	at := strings.LastIndex(repo, "@")
	hostStore := repo[at+1:]
	colon := strings.Index(hostStore, ":")
	closed := repo[:at+1] + hostStore[:colon] + ":1" + hostStore[colon:]
	ctx := context.Background()
	for _, r := range []string{repo, emptyRepo, closed} {
		if err := SaveRepoCredentials(ctx, w.st, "pbs", r, map[string]string{"PBS_FINGERPRINT": fp}, nil); err != nil {
			t.Fatal(err)
		}
	}

	const notChecked = "listing does not say which folders a snapshot holds"
	t.Run("covered", func(t *testing.T) {
		got := w.wantOK(t, watchSpec("pbs", repo, "paths", dirs(f.photos, f.docs), "backupId", "host/nas"), pw, notChecked, "Counting only snapshots of host/nas")
		if !strings.Contains(got.summary, "folders not confirmed") {
			t.Errorf("the summary should say the folders were not confirmed: %s", got.summary)
		}
		w.wantOK(t, watchSpec("pbs", repo), pw)
	})
	t.Run("named folder not checked", func(t *testing.T) {
		w.wantOK(t, watchSpec("pbs", repo, "paths", dirs(f.games)), pw, notChecked)
	})
	t.Run("old", func(t *testing.T) {
		w.wantFail(t, watchSpec("pbs", repo, "backupId", "host/old"), pw, "backup overdue: newest snapshot is 10")
		w.wantFail(t, watchSpec("pbs", repo, "paths", dirs(f.music), "backupId", "host/old"), pw, "the newest snapshot of "+f.music+" is 10")
	})
	t.Run("empty", func(t *testing.T) {
		w.wantFail(t, watchSpec("pbs", emptyRepo), pw, "has no snapshots")
		w.wantFail(t, watchSpec("pbs", emptyRepo, "paths", dirs(f.photos)), pw, "no snapshot holds")
		w.wantFail(t, watchSpec("pbs", repo, "paths", dirs(f.photos), "backupId", "host/none"), pw, "no snapshot holds")
	})
	t.Run("wrong password", func(t *testing.T) {
		w.wantFail(t, watchSpec("pbs", repo, "paths", dirs(f.photos)), w.secret(t), "permission check failed")
	})
	t.Run("unreachable", func(t *testing.T) {
		w.wantFail(t, watchSpec("pbs", closed, "paths", dirs(f.photos)), pw, "proxmox-backup-client snapshot failed")
	})
}
