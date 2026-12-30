package driver

import (
	"context"
	"io"
	"testing"

	"diskyard/internal/domain"

	"golang.org/x/sys/unix"
)

// A disk that refuses the restored files must not be reported as a restore, and must not
// cost the version that is there now.
func TestRestoreReportsADiskThatRefusesTheFiles(t *testing.T) {
	refuse := true
	syncfs = func(int) error {
		if refuse {
			return unix.EIO
		}
		return nil
	}
	defer func() { syncfs = unix.Syncfs }()
	for _, c := range []struct{ inPlace, whole bool }{{inPlace: true}, {}, {whole: true}} {
		inPlace := c.inPlace
		repo := fakeResticRepo(t)
		live, target := t.TempDir(), t.TempDir()
		if inPlace {
			target = live
		}
		put(t, repo+live+"/doc.txt", "snapshot")
		put(t, live+"/doc.txt", "current")
		req := domain.BackupRestoreRequest{Repo: repo, SnapshotID: "a1b2c3d4", Path: live + "/doc.txt", TargetDir: target, InPlace: inPlace}
		if c.whole {
			req.Path = ""
		}
		refuse = true
		if _, err := NewLinux().RestoreBackup(context.Background(), req, testCreds, io.Discard); err == nil {
			t.Fatalf("%+v: reported as done", c)
		}
		want := 0
		if inPlace {
			want = 1
		}
		if got := entries(t, target); len(got) != want || readText(t, live+"/doc.txt") != "current" {
			t.Fatalf("%+v: left %v", c, got)
		}
		refuse = false
		if _, err := NewLinux().RestoreBackup(context.Background(), req, testCreds, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
}
