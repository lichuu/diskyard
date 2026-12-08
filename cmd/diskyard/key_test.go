package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestKeyCommands(t *testing.T) {
	dir := devDir(t)
	code, out, errOut := runCLI("", "key", "list", "--dev", dir)
	if code != 0 || !strings.Contains(out, "No API keys.") {
		t.Fatalf("empty list: %d %q %q", code, out, errOut)
	}
	code, out, errOut = runCLI("", "key", "add", "reader", "--dev", dir)
	if code != 0 {
		t.Fatalf("add: %d %s", code, errOut)
	}
	// stdout is the key and nothing else; the warning is on stderr.
	key := strings.TrimSuffix(out, "\n")
	if !regexp.MustCompile(`^dy_[a-z2-7]{52}$`).MatchString(key) || !strings.Contains(errOut, "will not be shown again") || strings.Contains(errOut, key) {
		t.Fatalf("add printed %q / %q", out, errOut)
	}
	if code, _, errOut := runCLI("", "key", "add", "--role", "admin", "robot", "--dev", dir); code != 0 || !strings.Contains(errOut, `admin key "robot"`) {
		t.Fatalf("add admin: %d %s", code, errOut)
	}
	if code, _, errOut := runCLI("", "key", "add", "x", "--role", "root", "--dev", dir); code != 2 || !strings.Contains(errOut, "--role must be viewer, admin or monitor") {
		t.Fatalf("bad role: %d %s", code, errOut)
	}
	if code, _, errOut := runCLI("", "key", "add", "READER", "--dev", dir); code != 1 || !strings.Contains(errOut, "already exists") {
		t.Fatalf("duplicate: %d %s", code, errOut)
	}
	code, out, _ = runCLI("", "key", "list", "--dev", dir)
	if code != 0 || !strings.Contains(out, "reader") || !strings.Contains(out, "viewer") || !strings.Contains(out, key[:10]) || !strings.Contains(out, "never") || strings.Contains(out, key) {
		t.Fatalf("list:\n%s", out)
	}
	code, out, _ = runCLI("", "key", "list", "--json", "--dev", dir)
	var keys []map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &keys) != nil || len(keys) != 2 || keys[0]["name"] != "reader" || keys[1]["role"] != "admin" {
		t.Fatalf("list --json:\n%s", out)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "keys.json")); err != nil || strings.Contains(string(data), key) {
		t.Fatalf("keys.json: %v", err)
	}
	if code, out, _ := runCLI("", "key", "rm", "reader", "--dev", dir); code != 0 || !strings.Contains(out, `Revoked API key "reader".`) {
		t.Fatalf("rm: %d %s", code, out)
	}
	if code, _, errOut := runCLI("", "key", "rm", "reader", "--dev", dir); code != 1 || !strings.Contains(errOut, "There is no API key") {
		t.Fatalf("rm twice: %d %s", code, errOut)
	}
	_, out, _ = runCLI("", "log", "--json", "--dev", dir)
	if !strings.Contains(out, `"action": "key.create"`) || !strings.Contains(out, `"target": "reader (viewer)"`) || !strings.Contains(out, `"action": "key.revoke"`) || strings.Contains(out, key[3:]) {
		t.Fatalf("audit:\n%s", out)
	}
	for _, args := range [][]string{{"key"}, {"key", "bogus"}, {"key", "add"}, {"key", "rm"}} {
		if code, _, _ := runCLI("", append(args, "--dev", dir)...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}
