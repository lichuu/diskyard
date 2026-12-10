package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMirrorCommands(t *testing.T) {
	dir := t.TempDir()
	put := func(rel, body string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("mirrors.json", `[{"name":"photos","source":"/mnt/photos","destination":"offsite:photos","schedule":{"at":"03:00"}},
		{"name":"gone","source":"/mnt/photos","destination":"offsite:gone","mode":"mirror","max_delete":0,"schedule":{"at":"04:00"}}]`)
	put("fake/rclone-remotes.txt", "offsite:\n")
	put("mnt/photos/a.jpg", "aaaa")
	put("mnt/photos/b.jpg", "bb")
	put("fake/rclone/offsite/gone/old.jpg", "old")
	for _, s := range []struct {
		args     []string
		code     int
		out, err string
	}{
		{[]string{"mirror"}, 2, "", "usage: diskyard mirror list"},
		{[]string{"mirror", "nope"}, 2, "", "unknown mirror command"},
		{[]string{"mirror", "list", "--dev", dir}, 0, "03:00 every day", ""},
		{[]string{"mirror", "check", "photos", "--dev", dir}, 0, "A run would copy 2 new", ""},
		{[]string{"mirror", "run", "photos", "--allow-deletes", "5", "--dev", dir}, 1, "", "a copy, which never deletes"},
		{[]string{"mirror", "run", "photos", "--dev", dir}, 0, "Done: 2 new", ""},
		{[]string{"mirror", "check", "photos", "--dev", dir}, 0, "Nothing would change", ""},
		{[]string{"mirror", "run", "gone", "--dev", dir}, 1, "", "diskyard mirror run gone --allow-deletes 1"},
		{[]string{"mirror", "run", "gone", "--allow-deletes", "1", "--dev", dir}, 0, "1 file deleted", ""},
		{[]string{"mirror", "show", "gone", "--dev", dir}, 0, "last run:", ""},
		{[]string{"mirror", "log", "photos", "--dev", dir}, 0, "run of mirror photos started", ""},
		{[]string{"mirror", "stop", "photos", "--dev", dir}, 1, "", "is not running"},
		{[]string{"mirror", "run", "nosuch", "--dev", dir}, 1, "", "no cloud mirror called"},
	} {
		code, out, errOut := runCLI("", s.args...)
		if code != s.code || !strings.Contains(out, s.out) || !strings.Contains(errOut, s.err) {
			t.Errorf("%v: exit %d\nstdout: %s\nstderr: %s", s.args, code, out, errOut)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "fake/rclone/offsite/gone/old.jpg")); err == nil {
		t.Error("the allowed deletion did not happen")
	}
}
