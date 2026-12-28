package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// os.FileInfo holds a syscall.Stat_t. The check once looked for the one from
// x/sys/unix, never found it and let every owner pass.
func TestPolicyOfAnotherUserIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	owner := os.Geteuid()
	if owner == 0 {
		owner = 1234
		if err := os.Chown(path, owner, owner); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadPolicy(path); err == nil || !strings.Contains(err.Error(), "must be owned by root") {
			t.Fatalf("LoadPolicy as root of a file of uid %d = %v, want a refusal", owner, err)
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkPolicyOwner(fi, path, owner); err != nil {
		t.Errorf("its own user may not read it: %v", err)
	}
	if err := checkPolicyOwner(fi, path, owner+1); err == nil || !strings.Contains(err.Error(), "chown root:root "+path) {
		t.Errorf("another user's file: %v, want a refusal that says how to fix it", err)
	}
}
