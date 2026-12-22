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

func TestReadLiteralConfigFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config [backup]")
	shares := filepath.Join(dir, "shares")
	if err := os.MkdirAll(shares, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(shares, "films.cfg")
	if err := os.WriteFile(file, []byte("shareExport=e\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Shares) != 1 || cfg.Shares[0].File != file || cfg.Shares[0].SMBExport != Exported {
		t.Fatalf("read %q: %+v", dir, cfg)
	}
}

func TestReadReportsInvalidSharesFolder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shares"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(cfg.Notes, "\n"), "shares folder could not be listed") {
		t.Errorf("expected a folder error, got %+v", cfg)
	}
}

func TestReadPreviewsFirstSMBPasswordEntry(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "passwd"), []byte("ann:x:1000:100::/home/ann:/bin/false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const entries = "ann:1000:X:invalid:\nann:1000:X:0123456789abcdef0123456789abcdef:\n"
	if err := os.WriteFile(filepath.Join(dir, "smbpasswd"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Users) != 1 || cfg.Users[0].HasSMBPassword || !strings.Contains(strings.Join(cfg.Notes, "\n"), "a password must be set") {
		t.Errorf("preview should reflect the first entry used during import: %+v", cfg)
	}
}
