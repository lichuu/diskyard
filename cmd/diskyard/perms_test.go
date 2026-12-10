package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/app"
)

func TestFolderPermsCommand(t *testing.T) {
	dir := devDir(t)
	run := func(want int, args ...string) (string, string) {
		t.Helper()
		code, out, errOut := runCLI("", append(args, "--dev", dir)...)
		if code != want {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out, errOut)
		}
		if strings.Contains(out, dir) {
			t.Errorf("%v shows the dev directory:\n%s", args, out)
		}
		return out, errOut
	}
	if code, _, errOut := runCLI("a good password\n", "user", "add", "alice", "--dev", dir); code != 0 {
		t.Fatal(errOut)
	}
	run(0, "folder", "add", "/mnt/team", "--mode", "0755")
	run(0, "folder", "add", "/mnt/team/inside", "--mode", "0755")

	out, _ := run(0, "folder", "perms", "/mnt/team")
	for _, want := range []string{"/mnt/team\n", "  owner root: read and write\n", "  group users: read only\n", "  everyone else: read only\n", "  mode 0755\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("perms lacks %q:\n%s", want, out)
		}
	}
	out, _ = run(0, "folder", "perms", "/mnt/team", "--json")
	var v app.FolderPermsView
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Version == "" || v.Path != "/mnt/team" {
		t.Errorf("json: %v %s", err, out)
	}

	// --dry-run changes nothing.
	out, _ = run(0, "folder", "perms", "/mnt/team", "--grant", "alice:rw", "--others-can", "none", "--dry-run")
	if !strings.Contains(out, "alice will be able to read and write here.") {
		t.Errorf("dry run:\n%s", out)
	}
	if out, _ = run(0, "folder", "perms", "/mnt/team"); strings.Contains(out, "alice") {
		t.Errorf("a dry run changed something:\n%s", out)
	}

	out, _ = run(0, "folder", "perms", "/mnt/team", "--grant", "alice:rw", "--grant", "@family:r", "--others-can", "none")
	if !strings.HasPrefix(out, "Changed /mnt/team:\n") || !strings.Contains(out, "alice will be able to read and write here.") {
		t.Errorf("grant:\n%s", out)
	}
	out, _ = run(0, "folder", "perms", "/mnt/team")
	for _, want := range []string{"  alice: read and write\n", "  group family: read only\n", "  everyone else: nothing\n", "  mask: read and write"} {
		if !strings.Contains(out, want) {
			t.Errorf("after grant lacks %q:\n%s", want, out)
		}
	}
	out, _ = run(0, "folder", "perms", "/mnt/team", "--default", "--grant", "alice:rw")
	if out, _ = run(0, "folder", "perms", "/mnt/team"); !strings.Contains(out, "New files and folders inside inherit:") {
		t.Errorf("defaults:\n%s", out)
	}

	out, errOut := run(0, "folder", "perms", "/mnt/team", "--group-can", "rw", "--recursive")
	if !strings.Contains(errOut, "the 1 folder and 0 files inside") || !strings.Contains(errOut, "cannot be undone as a whole") || !strings.Contains(out, "Done: 1 of 1") {
		t.Errorf("recursive:\n%s%s", out, errOut)
	}

	// Refusals: root, a typed number, a bad level, a share root, bad usage.
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--owner", "root"}, "root"},
		{[]string{"--owner", "1000"}, "1000"},
		{[]string{"--grant", "alice:all"}, "is not rw, r or none"},
		{[]string{"--grant", "alice"}, "give NAME:rw"},
		{[]string{"--revoke", "alice", "--grant", "alice:r"}, "both given access and taken out of"},
		{[]string{"--new-files-take-group", "maybe"}, "yes or no"},
		{[]string{"--recursive"}, "go with a change"},
		{[]string{"--default"}, "give at least one"},
	} {
		code, _, errOut := runCLI("", append(append([]string{"folder", "perms", "/mnt/team"}, c.args...), "--dev", dir)...)
		if code == 0 || !strings.Contains(errOut, c.want) {
			t.Errorf("%v: exit %d, want %q in:\n%s", c.args, code, c.want, errOut)
		}
	}
	if _, errOut := run(1, "folder", "perms", "/mnt", "--group-can", "rw"); !strings.Contains(errOut, "share root") {
		t.Errorf("share root:\n%s", errOut)
	}
	if _, errOut := run(1, "folder", "perms", "/etc"); errOut == "" {
		t.Error("/etc was read")
	}

	// A hard-linked file is left as it is unless --hard-links, and its
	// name is printed quoted: terminal escapes in it never reach the screen.
	evil := filepath.Join(dir, "mnt", "team", "inside", "evil\x1b[2Jname")
	if err := os.WriteFile(evil, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(evil, filepath.Join(dir, "mnt", "other-name")); err != nil {
		t.Fatal(err)
	}
	out, errOut = run(0, "folder", "perms", "/mnt/team", "--others-can", "r", "--recursive")
	if strings.Contains(errOut, "\x1b") || !strings.Contains(errOut, `left as it is (hard link): "/mnt/team/inside/evil\x1b[2Jname"`) ||
		!strings.Contains(out, "1 file has another name elsewhere on the disk (hard links) and was left as it was") {
		t.Errorf("hard link:\n%s%q", out, errOut)
	}
	out, errOut = run(0, "folder", "perms", "/mnt/team", "--others-can", "none", "--recursive", "--hard-links")
	if strings.Contains(errOut, "left as it is (hard link)") || !strings.Contains(errOut, "changed under every name") || !strings.Contains(out, "Done: 2 of 2") {
		t.Errorf("--hard-links:\n%s%s", out, errOut)
	}
	if code, _, errOut := runCLI("", "folder", "perms", "/mnt/team", "--others-can", "r", "--hard-links", "--dev", dir); code == 0 || !strings.Contains(errOut, "goes with --recursive") {
		t.Errorf("--hard-links alone: %d %s", code, errOut)
	}
}
