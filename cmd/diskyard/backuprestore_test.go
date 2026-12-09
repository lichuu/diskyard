package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupLsAndRestore(t *testing.T) {
	dir := devDir(t)
	id := "4f1c2b7d9e0a3c5b6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c2d3e"
	for name, data := range map[string]string{
		"backups.json":                                        `[{"name":"offsite","kind":"restic","repository":"/srv/repo"},{"name":"local","kind":"borg","repository":"/mnt/borg"}]`,
		"fake/restic-offsite.json":                            `[{"time":"2026-03-01T02:00:00Z","hostname":"nas","paths":["/mnt/docs"],"tags":["nightly"],"id":"` + id + `","short_id":"4f1c2b7d"}]`,
		"fake/restic-offsite.files/mnt/docs/report.odt":       "then",
		"fake/restic-offsite.files/mnt/docs/new\nline.txt":    "nl",
		"fake/restic-offsite.files/mnt/docs/Letters/Bank.pdf": "bank",
		"mnt/docs/report.odt":                                 "now",
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(want int, args ...string) string {
		t.Helper()
		code, out, errOut := runCLI("", append(args, "--dev", dir)...)
		if code != want {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out, errOut)
		}
		return out + errOut
	}
	run(0, "share", "add", "docs", "--path", "/mnt/docs", "--public")
	if out := run(0, "backup", "ls", "offsite"); !strings.Contains(out, "4f1c2b7d") || !strings.Contains(out, "/mnt/docs") || !strings.Contains(out, "nightly") {
		t.Errorf("ls:\n%s", out)
	}
	// One folder; a name with a newline is quoted, so it stays on one line.
	out := run(0, "backup", "ls", "offsite", "latest", "/mnt/docs")
	if !strings.Contains(out, "Letters/") || !strings.Contains(out, `"new\nline.txt"`) || strings.Count(out, "\n") != 5 {
		t.Errorf("ls folder:\n%s", out)
	}
	if out := run(0, "backup", "ls", "--json", "offsite", "4f1c2b7d", "/mnt/docs"); !strings.Contains(out, `"original"`) || !strings.Contains(out, `"share": "docs"`) {
		t.Errorf("ls --json:\n%s", out)
	}
	if out := run(0, "backup", "restore", "offsite", "4f1c2b7d", "/mnt/docs/report.odt"); !strings.Contains(out, "as report (from backup 2026-03-01") {
		t.Errorf("restore:\n%s", out)
	}
	if err := os.Mkdir(filepath.Join(dir, "mnt", "docs", "back"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out := run(0, "backup", "restore", "offsite", "latest", "/mnt/docs/Letters", "--to", "/mnt/docs/back"); !strings.HasPrefix(out, "Put Letters back in /mnt/docs/back.\n") {
		t.Errorf("restore --to:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "mnt", "docs", "back", "Letters", "Bank.pdf")); string(b) != "bank" {
		t.Error("the restored folder")
	}
	// Refusals.
	for _, s := range []struct {
		code int
		args []string
		want string
	}{
		{2, []string{"backup", "ls"}, "needs NAME"},
		{2, []string{"backup", "restore", "offsite", "latest"}, "needs NAME SNAPSHOT PATH"},
		{1, []string{"backup", "ls", "local"}, "Borg backup"},
		{1, []string{"backup", "restore", "offsite", "latest", "/mnt/docs/report.odt", "--to", "/etc"}, "is not in a share"},
		{1, []string{"backup", "restore", "offsite", "latest", "/"}, "not the whole backup"},
		{2, []string{"backup", "restore-run", "offsite"}, "does not run on the fake host"},
	} {
		if out := run(s.code, s.args...); !strings.Contains(out, s.want) {
			t.Errorf("%v:\n%s", s.args, out)
		}
	}
}

func TestBackupRestoreNeedsRoot(t *testing.T) {
	old := geteuid
	geteuid = func() int { return 1000 }
	defer func() { geteuid = old }()
	path, _ := testConfig(t)
	for _, args := range [][]string{{"ls", "offsite"}, {"restore", "offsite", "latest", "/mnt/x"}, {"restore-run", "offsite"}} {
		code, _, errOut := runCLI("", append(append([]string{"backup"}, args...), "--config", path)...)
		if code != 1 || !strings.Contains(errOut, "must run as root") {
			t.Errorf("%v: exit %d: %s", args, code, errOut)
		}
	}
}
