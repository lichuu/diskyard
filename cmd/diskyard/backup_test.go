package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupCommand(t *testing.T) {
	dir := t.TempDir()
	backups := `[{"name":"offsite","kind":"restic","repository":"/srv/repo","job":{"schedule":{"at":"02:00"},"host":"nas","sources":[{"path":"/srv/documents"}],"verify":{"schedule":{"at":"12:00","day_of_month":1}}}},
		{"name":"local","kind":"borg","repository":"/mnt/borg"}]`
	if err := os.WriteFile(filepath.Join(dir, "backups.json"), []byte(backups), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		args     []string
		code     int
		out, err string
	}{
		{[]string{"backup"}, 2, "", "usage: diskyard backup list"},
		{[]string{"backup", "nope"}, 2, "", "unknown backup command"},
		{[]string{"backup", "list", "--dev", dir}, 0, "02:00 every day", ""},
		{[]string{"backup", "list", "--json", "--dev", dir}, 0, `"name": "offsite"`, ""},
		{[]string{"backup", "plan", "offsite", "--dev", dir}, 0, "restic --repo /srv/repo backup --json --host nas -- /srv/documents", ""},
		{[]string{"backup", "plan", "local", "--dev", dir}, 1, "", "has no job"},
		{[]string{"backup", "plan", "--dev", dir}, 2, "", "needs a NAME"},
		{[]string{"backup", "run", "offsite", "--dev", dir}, 2, "", "doesn't work on the fake host"},
		{[]string{"backup", "log", "offsite", "--dev", dir}, 0, "backup of offsite started", ""}, // the fake host seeds a log
	} {
		code, out, errOut := runCLI("", s.args...)
		if code != s.code || !strings.Contains(out, s.out) || !strings.Contains(errOut, s.err) {
			t.Errorf("%v: exit %d\nstdout: %s\nstderr: %s", s.args, code, out, errOut)
		}
	}
}

func TestBackupNeedsRoot(t *testing.T) {
	old := geteuid
	geteuid = func() int { return 1000 }
	defer func() { geteuid = old }()
	path, _ := testConfig(t)
	for _, sub := range []string{"list", "plan", "run", "verify", "log"} {
		args := []string{"backup", sub}
		if sub != "list" {
			args = append(args, "offsite")
		}
		code, _, errOut := runCLI("", append(args, "--config", path)...)
		if code != 1 || !strings.Contains(errOut, "must run as root") {
			t.Errorf("%s: exit %d: %s", sub, code, errOut)
		}
	}
}

// TestStorageHealthRefuses: the disk health reader runs as root on the real
// host only.
func TestStorageHealthRefuses(t *testing.T) {
	old := geteuid
	geteuid = func() int { return 1000 }
	defer func() { geteuid = old }()
	path, _ := testConfig(t)
	if code, _, errOut := runCLI("", "storage", "health", "--config", path); code != 1 || !strings.Contains(errOut, "must run as root") {
		t.Errorf("not root: exit %d: %s", code, errOut)
	}
	if code, _, errOut := runCLI("", "storage", "health", "--dev", t.TempDir()); code != 2 || !strings.Contains(errOut, "fake host") {
		t.Errorf("--dev: exit %d: %s", code, errOut)
	}
	if code, _, _ := runCLI("", "storage", "health", "extra"); code != 2 {
		t.Errorf("extra argument: exit %d", code)
	}
}
