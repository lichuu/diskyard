package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"diskyard/internal/system"
)

// The replicate commands on the fake host: the key, trusting a server by
// the fingerprint shown, a first run in the terminal, then list, show and
// log, and removing it.
func TestReplicateCommands(t *testing.T) {
	dir := devDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "mnt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := system.WriteFakeVolumes(filepath.Join(dir, "volumes.json"), system.FakeVolumeData{
		Datasets: []system.FakeDataset{{Name: "tank", Mountpoint: "/mnt"}},
	}); err != nil {
		t.Fatal(err)
	}
	run := func(want int, args ...string) string {
		t.Helper()
		code, out, errOut := runCLI("", append(args, "--dev", dir)...)
		if code != want {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out, errOut)
		}
		return out + errOut
	}
	run(0, "folder", "add", "/mnt/films", "--as", "dataset")
	run(0, "share", "add", "films", "--path", "/mnt/films", "--public")
	run(0, "snapshot", "take", "films")
	if out := run(0, "replicate", "key"); !strings.Contains(out, "ssh-ed25519 ") || !strings.Contains(out, "diskyard-replication") {
		t.Errorf("key:\n%s", out)
	}
	out := run(0, "replicate", "trust", "backup.example.com")
	fp := regexp.MustCompile(`SHA256:[A-Za-z0-9+/]+`).FindString(out)
	if fp == "" || !strings.Contains(out, "ssh-keygen -lf") {
		t.Fatalf("trust:\n%s", out)
	}
	run(1, "replicate", "trust", "backup.example.com", "--fingerprint", "SHA256:wrong")
	if out := run(0, "replicate", "trust", "backup.example.com", "--fingerprint", fp); !strings.Contains(out, "(trusted)") {
		t.Errorf("trusted:\n%s", out)
	}
	run(1, "replicate", "show", "films")
	// Only the page and the config set replications up; this one is the
	// config's (replications.json on the fake host).
	if err := os.WriteFile(filepath.Join(dir, "replications.json"), []byte(`[{"share":"films","target":{"dataset":"tank2/copies/films"}}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "replication.json"), []byte(`{"servers":[{"host":"","datasets":[{"name":"tank2/copies","snapshots":[]}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := run(0, "replicate", "run", "films"); !strings.Contains(out, "finished: ok") {
		t.Errorf("run:\n%s", out)
	}
	if out := run(0, "replicate", "list"); !strings.Contains(out, "tank2/copies/films") || !strings.Contains(out, " ok") {
		t.Errorf("list:\n%s", out)
	}
	if out := run(0, "replicate", "show", "films"); !strings.Contains(out, "On copy:   diskyard-") || !strings.Contains(out, "in the config file") {
		t.Errorf("show:\n%s", out)
	}
	if out := run(0, "replicate", "log", "films"); !strings.Contains(out, "replication of films to tank2/copies/films started") {
		t.Errorf("log:\n%s", out)
	}
	run(1, "replicate", "stop", "films")
	if out := run(1, "replicate", "remove", "films"); !strings.Contains(out, "config file") {
		t.Errorf("remove:\n%s", out)
	}
	run(2, "replicate", "run-unit", "films")
}
