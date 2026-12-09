//go:build integration

package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

// Getting files back from a real restic repository, as root, with the
// distribution's own restic: a repository is made and a share's folder
// backed up with awkward names (spaces, a newline, bytes that are not
// UTF-8, a link pointing outside the share, a hard link), then browsed and
// restored through the app, as the page and the command line do.
func TestBackupRestoreWithRestic(t *testing.T) {
	requireTool(t, "testparm")
	requireTool(t, "restic")
	ctx := app.WithActor(context.Background(), app.Actor{Name: "integration", Via: "cli"})
	dir := t.TempDir()
	cfg := system.DevConfig(dir)
	docs := filepath.Join(dir, "mnt", "docs")
	repo := filepath.Join(dir, "repo")
	const password = "integration-restic-password"
	weird := "caf\xe9 \x01.txt" // Latin-1, not UTF-8, with a control byte
	must(t, os.MkdirAll(filepath.Join(docs, "Tax 2026"), 0o755))
	for name, data := range map[string]string{
		"report.odt":              "then",
		"Tax 2026/return one.pdf": "return",
		"Tax 2026/new\nline.txt":  "nl",
		"Tax 2026/" + weird:       "latin",
	} {
		must(t, os.WriteFile(filepath.Join(docs, name), []byte(data), 0o644))
	}
	must(t, os.Link(filepath.Join(docs, "Tax 2026", "return one.pdf"), filepath.Join(docs, "Tax 2026", "hard link.pdf")))
	must(t, os.Symlink("/etc/shadow", filepath.Join(docs, "shadow")))

	restic := func(env string, args ...string) {
		t.Helper()
		cmd := exec.Command("restic", append([]string{"--repo", repo}, args...)...)
		cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+env, "RESTIC_CACHE_DIR="+filepath.Join(dir, "cache"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restic %v: %v\n%s", args, err, out)
		}
	}
	restic(password, "init")
	restic(password, "backup", "--host", "nas", "--tag", "nightly", docs)

	envFile := filepath.Join(dir, "offsite.env")
	must(t, os.WriteFile(envFile, []byte("RESTIC_PASSWORD="+password+"\n"), 0o600))
	cfg.Backups = []system.BackupConfig{{Name: "offsite", Kind: system.BackupRestic, Repository: repo, EnvFile: envFile}}
	sys := &system.System{Cfg: cfg, Runner: runner}
	if _, err := sys.Setup(); err != nil {
		t.Fatal(err)
	}
	a := app.New(sys, &store.Store{Path: cfg.StateFile})
	if _, err := a.CreateShare(ctx, 0, shareAt("docs", docs)); err != nil {
		t.Fatal(err)
	}

	// The listing parses, every awkward name included.
	snaps, err := a.BackupSnapshots(ctx, "offsite")
	if err != nil || len(snaps.Snapshots) != 1 || snaps.Snapshots[0].Host != "nas" || strings.Join(snaps.Snapshots[0].Tags, ",") != "nightly" {
		t.Fatalf("%+v %v", snaps, err)
	}
	id := snaps.Snapshots[0].ID
	top, err := a.BackupFiles(ctx, "offsite", id, docs)
	if err != nil || top.Original == nil || top.Original.Share != "docs" || len(top.Entries) != 3 {
		t.Fatalf("%+v %v", top, err)
	}
	tax, err := a.BackupFiles(ctx, "offsite", id, docs+"/Tax 2026")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range tax.Entries {
		seen[e.Name] = true
		if !utf8.ValidString(e.Name) {
			t.Errorf("%q is not UTF-8 on the page", e.Name)
		}
		if strings.ContainsRune(e.Name, utf8.RuneError) && e.CanRestore {
			t.Errorf("%q is offered alone", e.Name)
		}
	}
	if len(tax.Entries) != 4 || !seen["return one.pdf"] || !seen["hard link.pdf"] || !seen["new\nline.txt"] {
		t.Errorf("%+v", tax.Entries)
	}

	// A file whose name is taken: beside it, under the no-overwrite name.
	must(t, os.WriteFile(filepath.Join(docs, "report.odt"), []byte("now"), 0o644))
	rec, err := a.StartBackupRestore(ctx, "offsite", id, docs+"/report.odt", "")
	if err != nil || rec.Outcome != app.RestoreOK || !strings.HasPrefix(rec.Name, "report (from backup ") || !strings.HasSuffix(rec.Name, ").odt") {
		t.Fatalf("%+v %v", rec, err)
	}
	if b, _ := os.ReadFile(filepath.Join(docs, "report.odt")); string(b) != "now" {
		t.Error("the file there now was changed")
	}
	if b, _ := os.ReadFile(filepath.Join(docs, rec.Name)); string(b) != "then" {
		t.Errorf("restored %q", b)
	}

	// A folder, into another folder of the share, with the name restic
	// could only show and the hard link.
	into := filepath.Join(docs, "back")
	must(t, os.Mkdir(into, 0o755))
	rec, err = a.StartBackupRestore(ctx, "offsite", "latest", docs+"/Tax 2026", into)
	if err != nil || rec.Name != "Tax 2026" || rec.Kind != system.EntryFolder {
		t.Fatalf("%+v %v", rec, err)
	}
	for name, want := range map[string]string{"return one.pdf": "return", "hard link.pdf": "return", "new\nline.txt": "nl", weird: "latin"} {
		if b, err := os.ReadFile(filepath.Join(into, "Tax 2026", name)); err != nil || string(b) != want {
			t.Errorf("%q: %q %v", name, b, err)
		}
	}
	var a1, a2 syscall.Stat_t
	if syscall.Stat(filepath.Join(into, "Tax 2026", "return one.pdf"), &a1) == nil && syscall.Stat(filepath.Join(into, "Tax 2026", "hard link.pdf"), &a2) == nil && a1.Ino != a2.Ino {
		t.Log("restic restored the hard link as two files")
	}

	// A link pointing outside comes back as that link, never followed.
	must(t, os.Remove(filepath.Join(docs, "shadow")))
	rec, err = a.StartBackupRestore(ctx, "offsite", id, docs+"/shadow", "")
	if err != nil || rec.Kind != system.EntryLink || rec.Name != "shadow" {
		t.Fatalf("%+v %v", rec, err)
	}
	if target, err := os.Readlink(filepath.Join(docs, "shadow")); err != nil || target != "/etc/shadow" {
		t.Errorf("%q %v", target, err)
	}
	for _, d := range []string{docs, into} {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), system.RestoreStagingPrefix) {
				t.Errorf("%s left in %s", e.Name(), d)
			}
		}
	}

	// A wrong password: a clean error, with no secret in it.
	const wrong = "not-the-password-at-all"
	must(t, os.WriteFile(envFile, []byte("RESTIC_PASSWORD="+wrong+"\n"), 0o600))
	_, err = a.BackupSnapshots(ctx, "offsite")
	if err == nil || !strings.Contains(err.Error(), "wrong password") || strings.Contains(err.Error(), wrong) || strings.Contains(err.Error(), password) {
		t.Errorf("%v", err)
	}
	_, err = a.StartBackupRestore(ctx, "offsite", id, docs+"/report.odt", "")
	if err == nil || strings.Contains(err.Error(), wrong) {
		t.Errorf("%v", err)
	}
	audit, _ := os.ReadFile(a.AuditPath())
	if strings.Contains(string(audit), wrong) || strings.Contains(string(audit), password) {
		t.Error("a password is in the audit log")
	}
}

func shareAt(name, path string) model.Share {
	return model.Share{Name: name, Path: path, SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic}}
}
