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

// "In sync" means Diskyard's own files on the host are what the database
// would write. A missing file serves nothing, like one with no shares in it.
func TestStatusInSyncComparesTheGeneratedFilesWithTheDatabase(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"docs", "data"} {
		if err := os.Mkdir(filepath.Join(root, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	smbShare := domain.Share{Name: "docs", Path: filepath.Join(root, "docs"), SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}
	nfsShare := domain.Share{Name: "data", Path: filepath.Join(root, "data"), NFS: domain.NFSConfig{Enabled: true, Clients: []domain.NFSClient{{Host: "192.0.2.7", Squash: domain.SquashRoot}}}}
	leftoverSMB := "[leftover]\n    path = /srv/leftover\n    guest ok = yes\n"
	leftoverNFS := "/srv/leftover 192.0.2.0/24(rw,no_subtree_check)\n"

	for _, tc := range []struct {
		name     string
		shares   []domain.Share
		include  *string // nil: the file does not exist
		exports  *string
		applied  bool // the files are what ApplyShares wrote for these shares
		wantSync bool
	}{
		{name: "first start: no shares, no files", wantSync: true},
		{name: "no shares, files emptied by an apply", include: &leftoverSMB, exports: &leftoverNFS, applied: true, wantSync: true},
		{name: "no shares, the include still serves one", include: &leftoverSMB},
		{name: "no shares, the exports file still exports a folder", exports: &leftoverNFS},
		{name: "only an NFS share, the include still serves a share", shares: []domain.Share{nfsShare}, include: &leftoverSMB, applied: false},
		{name: "only an SMB share, the exports file still exports a folder", shares: []domain.Share{smbShare}, exports: &leftoverNFS},
		{name: "an SMB share that was never written to the host", shares: []domain.Share{smbShare}},
		{name: "an NFS share that was never written to the host", shares: []domain.Share{nfsShare}},
		{name: "shares of both kinds, applied", shares: []domain.Share{smbShare, nfsShare}, applied: true, wantSync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := domain.SystemConfig{
				ShareRoots:   []string{root},
				SambaMain:    filepath.Join(dir, "smb.conf"),
				SambaInclude: filepath.Join(dir, "diskyard.conf"),
				NFSExports:   filepath.Join(dir, "diskyard.exports"),
			}
			for path, content := range map[string]*string{cfg.SambaInclude: tc.include, cfg.NFSExports: tc.exports} {
				if content != nil {
					if err := os.WriteFile(path, []byte(*content), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			h := NewLinux()
			if tc.applied {
				if _, err := h.ApplyShares(context.Background(), cfg, tc.shares); err != nil {
					t.Fatalf("ApplyShares: %v", err)
				}
			}
			st, err := h.Status(context.Background(), cfg, tc.shares)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if st.InSync != tc.wantSync {
				smb, _ := os.ReadFile(cfg.SambaInclude)
				nfs, _ := os.ReadFile(cfg.NFSExports)
				t.Fatalf("inSync = %v, want %v\ninclude on the host:\n%s\nexports on the host:\n%s", st.InSync, tc.wantSync, smb, nfs)
			}
		})
	}
}
