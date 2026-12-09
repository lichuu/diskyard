package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoteCommands(t *testing.T) {
	dir := devDir(t)
	run := func(stdin string, want int, args ...string) string {
		t.Helper()
		code, out, errOut := runCLI(stdin, append(args, "--dev", dir)...)
		if code != want {
			t.Fatalf("%v: exit %d, want %d\n%s%s", args, code, want, out, errOut)
		}
		return out + errOut
	}
	if out := run("", 0, "remote", "list"); !strings.Contains(out, "No folders from other servers") {
		t.Errorf("empty list:\n%s", out)
	}
	smb := []string{"remote", "add", "/srv/old-photos", "--smb", "//nas.example.com/Photos/2024", "--user", "alice", "--owner", "nobody", "--group", "users", "--read-only"}
	// The password comes from stdin: a wrong one fails with the reason, and
	// is never echoed.
	if out := run("a wrong password\n", 1, smb...); !strings.Contains(out, "refused the user name or password") || strings.Contains(out, "a wrong password") {
		t.Errorf("wrong password:\n%s", out)
	}
	if out := run("", 1, smb...); !strings.Contains(out, "no password given on stdin") {
		t.Errorf("no password:\n%s", out)
	}
	if out := run("right password\n", 0, smb...); !strings.Contains(out, "Connected //nas.example.com/Photos/2024 at /srv/old-photos.") {
		t.Errorf("add:\n%s", out)
	}
	run("", 0, "remote", "add", "/srv/archive", "--nfs", "[2001:db8::10]:/archive", "--on-demand")
	out := run("", 0, "remote", "list")
	for _, want := range []string{"/srv/old-photos", "//nas.example.com/Photos/2024", "connected", "[2001:db8::10]:/archive", "waiting to connect when first used"} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
	// set changes only what it is given and keeps the password.
	run("", 0, "remote", "set", "/srv/old-photos", "--read-only=false")
	creds, _ := filepath.Glob(filepath.Join(dir, "secrets", "remote-*"))
	if len(creds) != 1 {
		t.Fatalf("credentials files %v", creds)
	}
	if data, _ := os.ReadFile(creds[0]); !strings.Contains(string(data), "password=right password\n") {
		t.Errorf("credentials %q", data)
	}
	if out := run("", 0, "remote", "list", "--json"); !strings.Contains(out, `"readOnly": false`) || !strings.Contains(out, `"share": "Photos"`) {
		t.Errorf("json:\n%s", out)
	}
	if out := run("", 2, "remote", "set", "/srv/archive", "--user", "bob"); !strings.Contains(out, "--user does not apply to an NFS folder") {
		t.Errorf("smb flag on nfs:\n%s", out)
	}
	if out := run("", 1, "remote", "set", "/srv/nothing", "--read-only"); !strings.Contains(out, "no folder from another server is connected at /srv/nothing") {
		t.Errorf("unknown:\n%s", out)
	}
	// check exits 1 once one is down, and says why.
	run("", 0, "remote", "check")
	fake := filepath.Join(dir, "remote-mounts.json")
	data, err := os.ReadFile(fake)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake, []byte(strings.Replace(string(data), `"mounted": true`, `"mounted": false`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := run("", 1, "remote", "check"); !strings.Contains(out, "not connected") {
		t.Errorf("check:\n%s", out)
	}
	run("", 0, "remote", "connect", "/srv/old-photos")
	run("", 0, "remote", "check", "/srv/old-photos")
	if out := run("", 0, "remote", "rm", "/srv/old-photos"); !strings.Contains(out, "untouched") {
		t.Errorf("rm:\n%s", out)
	}
	run("", 0, "remote", "rm", "/srv/archive")
	if creds, _ := filepath.Glob(filepath.Join(dir, "secrets", "remote-*")); len(creds) != 0 {
		t.Errorf("credentials left %v", creds)
	}
	// Usage errors.
	for _, args := range [][]string{
		{"remote", "add", "/srv/x"},
		{"remote", "add", "/srv/x", "--smb", "nas/Photos"},
		{"remote", "add", "/srv/x", "--nfs", "nas"},
		{"remote", "add", "/srv/x", "--nfs", "192.0.2.1:/x", "--user", "a"},
		{"remote", "frobnicate"},
		{"remote", "do", "abcdefghijklmnop"},
	} {
		run("", 2, args...)
	}
	// The password is never a flag.
	if out := run("", 2, "remote", "add", "/srv/x", "--smb", "//nas.example.com/x", "--password", "p"); !strings.Contains(out, "flag provided but not defined: -password") {
		t.Errorf("password flag:\n%s", out)
	}
}
