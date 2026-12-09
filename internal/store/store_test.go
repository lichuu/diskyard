package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/model"
)

func TestMissingFileIsEmptyState(t *testing.T) {
	s := &Store{Path: filepath.Join(t.TempDir(), "sub", "state.json")}
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Revision != 0 || st.Shares == nil || len(st.Shares) != 0 {
		t.Fatalf("got %+v", st)
	}
}

func TestDamagedFileIsAnError(t *testing.T) {
	for name, content := range map[string]string{
		"empty":         "",
		"truncated":     `{"revision": 2, "shares": [`,
		"not json":      "revision=2",
		"unknown field": `{"revision": 2, "shares": [], "extra": 1}`,
		"trailing data": `{"revision": 2, "shares": []} {}`,
		"wrong type":    `{"revision": "2", "shares": []}`,
		"negative":      `{"revision": -1, "shares": []}`,
		"null":          `null`,
		"array":         `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if st, err := (&Store{Path: p}).Load(); err == nil {
				t.Fatalf("want error, got %+v", st)
			}
		})
	}
}

// Time Machine was in the state file, then removed (63fe113, which dropped
// the two fields on load), and is back. A file written before the removal
// loads with Time Machine as it was saved; one written after it loads with
// Time Machine off; both save and load again unchanged. Any other unknown
// field is still damage.
func TestTimeMachineStateFiles(t *testing.T) {
	before := `{"name": "backup", "path": "/mnt/backup", "comment": "", "smb": {"enabled": true, "browseable": true, "access": "private",
		"users": {"alice": "rw"}, "forceUser": "", "forceGroup": "", "createMask": "", "directoryMask": "",
		"timeMachine": true, "timeMachineMaxGB": 500, "recycleBin": false}, "nfs": {"enabled": false, "clients": [], "fsid": 0}}`
	after := `{"name": "backup", "path": "/mnt/backup", "comment": "", "smb": {"enabled": true, "browseable": true, "access": "private",
		"users": {"alice": "rw"}, "forceUser": "", "forceGroup": "", "createMask": "", "directoryMask": "",
		"recycleBin": false, "windowsAcls": false, "audit": false}, "nfs": {"enabled": false, "clients": [], "fsid": 0}}`
	for _, tt := range []struct {
		name, share string
		tm          bool
		maxGB       int
	}{{"before the removal", before, true, 500}, {"after the removal", after, false, 0}} {
		dir := t.TempDir()
		s := &Store{Path: filepath.Join(dir, "state.json")}
		if err := os.WriteFile(s.Path, []byte(`{"revision": 3, "shares": [`+tt.share+`]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := s.Load()
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		sh := st.Shares[0]
		if st.Revision != 3 || sh.Name != "backup" || sh.SMB.Users["alice"] != "rw" || sh.SMB.TimeMachine != tt.tm || sh.SMB.TimeMachineMaxGB != tt.maxGB {
			t.Fatalf("%s: got %+v", tt.name, st)
		}
		if err := st.Validate(); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if err := s.Save(st); err != nil {
			t.Fatal(err)
		}
		again, err := s.Load()
		if err != nil || again.Shares[0].SMB.TimeMachine != tt.tm || again.Shares[0].SMB.TimeMachineMaxGB != tt.maxGB {
			t.Fatalf("%s: after a save: %+v %v", tt.name, again, err)
		}
	}

	bad := strings.Replace(before, `"recycleBin": false`, `"recycleBin": false, "shadowCopy": true`, 1)
	s := &Store{Path: filepath.Join(t.TempDir(), "state.json")}
	if err := os.WriteFile(s.Path, []byte(`{"revision": 3, "shares": [`+bad+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err := s.Load(); err == nil {
		t.Fatalf("unknown field: want error, got %+v", st)
	}
}

func TestUnreadableFileIsAnError(t *testing.T) {
	// A directory where the file should be: read fails with something other
	// than "does not exist".
	p := t.TempDir()
	if _, err := (&Store{Path: p}).Load(); err == nil {
		t.Fatal("want error")
	}
}

func TestSaveRoundTripAndMode(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Path: filepath.Join(dir, "state.json")}
	want := model.State{Revision: 4, Shares: []model.Share{{Name: "media", Path: "/mnt/media",
		SMB: model.SMB{Enabled: true, Access: model.AccessPrivate, Users: map[string]string{"alice": "rw"}}}}}
	if err := s.Save(want); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(s.Path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v err %v", fi.Mode(), err)
	}
	got, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 4 || len(got.Shares) != 1 || got.Shares[0].SMB.Users["alice"] != "rw" {
		t.Fatalf("got %+v", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

func TestLock(t *testing.T) {
	s := &Store{Path: filepath.Join(t.TempDir(), "sub", "state.json")}
	other := &Store{Path: s.Path}
	unlock, err := s.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(s.LockPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("lock file: %v %v", fi, err)
	}
	short, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := other.Lock(short); !errors.Is(err, ErrBusy) {
		t.Fatalf("second lock while held: %v", err)
	}
	unlock()
	unlock2, err := other.Lock(context.Background())
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	unlock2()
	// The lock file stays, so a waiter never holds a lock on a deleted inode.
	if _, err := os.Stat(s.LockPath()); err != nil {
		t.Fatal(err)
	}
}
