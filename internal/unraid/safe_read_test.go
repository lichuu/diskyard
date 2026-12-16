package unraid

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Others may be able to write to the folder the agent reads as root.
func TestReadRefusesLinksOutPipesAndNeverQuotesLines(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "shadow")
	if err := os.WriteFile(secret, []byte("root:$6$topsecret:1:0\nsam:1000:X:0123456789abcdef0123456789abcdef:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	shares := filepath.Join(dir, "shares")
	if err := os.Mkdir(shares, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		os.Symlink(secret, filepath.Join(shares, "link.cfg")),
		os.Symlink(secret, filepath.Join(dir, "smbpasswd")),
		syscall.Mkfifo(filepath.Join(shares, "pipe.cfg"), 0o600),
		os.WriteFile(filepath.Join(shares, "big.cfg"), make([]byte, maxFileSize+1), 0o600),
		os.WriteFile(filepath.Join(shares, "odd.cfg"), []byte("shareComment=\"x\"\nhunter2 stray\n"), 0o600),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Shares) != 1 || cfg.Shares[0].Name != "odd" {
		t.Errorf("shares = %+v, want only odd", cfg.Shares)
	}
	notes := strings.Join(cfg.Notes, "\n")
	if strings.Contains(notes, "topsecret") || strings.Contains(notes, "hunter2") {
		t.Errorf("notes quote file content:\n%s", notes)
	}
	if !strings.Contains(notes, "odd.cfg: line 2 ") {
		t.Errorf("notes don't number the odd line:\n%s", notes)
	}
	if _, err := ReadSMBPasswd(filepath.Join(dir, "smbpasswd")); err == nil {
		t.Error("ReadSMBPasswd followed a link out of the folder")
	}
}
