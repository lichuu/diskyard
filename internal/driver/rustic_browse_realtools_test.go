//go:build realtools

package driver

// Browses one repository, written by restic, with Rustic, and compares the
// folders with what restic lists. It holds what `rustic ls` answers for a
// file, a folder and a missing path, which browsing in one run of Rustic
// depends on, and counts the runs. See test/rustic_compare_realtools.sh:
//
//	DISKYARD_TEST=TestRealRusticBrowse test/rustic_compare_realtools.sh

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

func TestRealRusticBrowse(t *testing.T) {
	if os.Getenv("DISKYARD_RUSTIC_REALTOOLS") == "" {
		t.Skip("DISKYARD_RUSTIC_REALTOOLS is not set")
	}
	program := findTool("rustic")
	if findTool("restic") == "" || program == "" {
		t.Skip("restic or rustic is not installed")
	}
	ctx := context.Background()
	root := t.TempDir()
	data := filepath.Join(root, "data")
	for _, f := range []string{"docs/a.txt", "docs/b.txt", "docs/zz/c.txt", "same/same", "nest/nest/x", "first/first", "first/second", "odd/a:b", "odd/b[1]*.txt", "odd/sp ace ", "odd/ü €", "odd/-dash", `odd/back\slash`} {
		writeData(t, filepath.Join(data, f), []byte(f), 0o644)
	}
	mustOK(t, os.Mkdir(filepath.Join(data, "empty"), 0o755))
	mustOK(t, os.Symlink("docs", filepath.Join(data, "link")))
	mustOK(t, unix.Mkfifo(filepath.Join(data, "fifo"), 0o644))
	for i := range domain.MaxBackupFiles + 3 {
		writeData(t, filepath.Join(data, "big", fmt.Sprintf("f%05d", i)), nil, 0o644)
	}
	repo := filepath.Join(root, "repo")
	creds := domain.RepoCredentials{Password: "pw-" + hex.EncodeToString(randomBytes(t, 12))}
	env := []string{"RESTIC_REPOSITORY=" + repo, "RESTIC_PASSWORD=" + creds.Password}
	runCmd(t, env, "restic", "init")
	runCmd(t, env, "restic", "backup", data)
	snaps, err := NewLinux().ListBackupSnapshots(ctx, repo, creds, "rustic")
	mustOK(t, err)
	id := snaps[0].ID

	r := openEngine(t, "rustic", realRepo{"local", repo, creds}).(*rusticRepo)
	for _, c := range []struct {
		path, want string
	}{
		{"docs/a.txt", "a.txt file"},
		{"link", "link symlink"},
		{"fifo", "fifo fifo"},
		{"same", "same file"},
		{"same/same", "same file"},
		{"odd/a:b", "a:b file"},
		{"odd/b[1]*.txt", "b[1]*.txt file"},
		{"odd/sp ace ", "sp ace  file"},
		{"odd/ü €", "ü € file"},
		{"odd/-dash", "-dash file"},
		{`odd/back\slash`, `back\slash file`},
		{"empty", ""},
		{"nest", "nest dir"},
		{"nope", "not in the snapshot"},
		{"docs/a.txt/x", "is not a directory"},
	} {
		var got []string
		err := r.ls(ctx, id, filepath.Join(data, c.path), false, func(n rusticNode) bool {
			got = append(got, n.Path+" "+n.Type)
			return true
		})
		if err != nil {
			got = append(got, err.Error())
		}
		if s := strings.Join(got, ", "); s != c.want && (err == nil || !strings.Contains(s, c.want)) {
			t.Errorf("rustic ls of %s: %q, want %q", c.path, s, c.want)
		}
	}

	// As a person browses, through a rustic that counts its runs.
	count := filepath.Join(root, "runs")
	saved := toolDirs
	t.Cleanup(func() { toolDirs = saved })
	counting := t.TempDir()
	mustOK(t, os.WriteFile(filepath.Join(counting, "rustic"), []byte("#!/bin/sh\necho run >> '"+count+"'\nexec "+program+" \"$@\"\n"), 0o700))
	browse := func(engine, p string) (domain.BackupFilesResponse, string, int) {
		toolDirs = saved
		if engine == "rustic" {
			toolDirs = append([]string{counting}, saved...)
		}
		mustOK(t, os.WriteFile(count, nil, 0o600))
		res, err := NewLinux().ListBackupFiles(ctx, repo, creds, engine, id, p)
		b, readErr := os.ReadFile(count)
		mustOK(t, readErr)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		return res, msg, strings.Count(string(b), "\n")
	}
	isFile, notIn := "%s is a file, not a folder", "%s is not in snapshot "+id
	for _, c := range []struct {
		path, fail string
		runs       int
	}{
		{"", "", 1}, {"docs", "", 1}, {"docs/zz", "", 1}, {"empty", "", 1}, {"nest", "", 1},
		{"nest/nest", "", 1}, {"first", "", 1}, {"odd", "", 1}, {"big", "", 1}, {"same", "", 2},
		{"same/same", isFile, 2}, {"docs/a.txt", isFile, 2}, {"link", isFile, 2}, {"fifo", isFile, 2},
		{"odd/a:b", isFile, 2}, {"odd/sp ace ", isFile, 2}, {"odd/ü €", isFile, 2}, {`odd/back\slash`, isFile, 2},
		{"nope", notIn, 2}, {"nope/deeper", notIn, 2}, {"docs/a.txt/x", notIn, 2}, {"link/a.txt", notIn, 2},
	} {
		p := path.Join(data, c.path)
		got, fail, runs := browse("rustic", p)
		if c.fail != "" {
			c.fail = fmt.Sprintf(c.fail, p)
		}
		if fail != c.fail || got.Truncated != (c.path == "big") {
			t.Errorf("%q: %q, truncated %v, want %q", c.path, fail, got.Truncated, c.fail)
		}
		if runs != c.runs {
			t.Errorf("%q took %d runs of Rustic, want %d", c.path, runs, c.runs)
		}
		if c.fail != "" {
			continue
		}
		if want, fail, _ := browse("restic", p); fail != "" || fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
			t.Errorf("%q:\nrustic %+v\nrestic %+v %s", c.path, got, want, fail)
		}
	}

	// A repository that does not open is tried once, and says what List says.
	creds.Password = "wrong"
	p := filepath.Join(data, "docs")
	want := openEngine(t, "rustic", realRepo{"local", repo, creds}).List(ctx, id, p, func(snapshotEntry) bool { return true })
	if _, fail, runs := browse("rustic", p); want == nil || fail != want.Error() || runs != 1 {
		t.Errorf("a wrong password: %q after %d runs, want %v after one", fail, runs, want)
	}
}
