package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// diskyard-web applies the database's shares every time it starts. With no
// shares that must not create or change anything: not on a first start, and
// never in files Diskyard does not own.
func TestApplySharesWithNoSharesWritesNothing(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "smb.conf")
	handWritten := "[global]\n    workgroup = HOME\n\n[mine]\n    path = /srv/mine\n"
	if err := os.WriteFile(main, []byte(handWritten), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := domain.SystemConfig{
		ShareRoots:   []string{dir},
		SambaMain:    main,
		SambaInclude: filepath.Join(dir, "diskyard.conf"),
		NFSExports:   filepath.Join(dir, "exports.d", "diskyard.exports"),
	}
	if _, err := NewLinux().ApplyShares(context.Background(), cfg, nil); err != nil {
		t.Fatalf("ApplyShares: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "smb.conf" {
		t.Fatalf("applying no shares on a first start created files: %v", entries)
	}
	if got, _ := os.ReadFile(main); string(got) != handWritten {
		t.Fatalf("smb.conf was changed:\n%s", got)
	}
}

// A share left in Diskyard's own include that the database does not hold is
// removed by the apply; the hand-written smb.conf beside it is not touched.
func TestApplySharesWithNoSharesEmptiesOnlyItsOwnInclude(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "smb.conf")
	handWritten := "[global]\n    workgroup = HOME\n\n[mine]\n    path = /srv/mine\n"
	include := filepath.Join(dir, "diskyard.conf")
	if err := os.WriteFile(main, []byte(handWritten), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(include, []byte("[leftover]\n    path = /srv/leftover\n    guest ok = yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := domain.SystemConfig{
		ShareRoots:   []string{dir},
		SambaMain:    main,
		SambaInclude: include,
		NFSExports:   filepath.Join(dir, "diskyard.exports"),
	}
	if _, err := NewLinux().ApplyShares(context.Background(), cfg, nil); err != nil {
		t.Fatalf("ApplyShares: %v", err)
	}
	if got, _ := os.ReadFile(include); strings.Contains(string(got), "[") {
		t.Fatalf("the include still has a share the database does not hold:\n%s", got)
	}
	if got, _ := os.ReadFile(main); string(got) != handWritten {
		t.Fatalf("smb.conf was changed:\n%s", got)
	}
	if _, err := os.Stat(cfg.NFSExports); !os.IsNotExist(err) {
		t.Fatalf("an exports file was created with no NFS shares: %v", err)
	}
}
