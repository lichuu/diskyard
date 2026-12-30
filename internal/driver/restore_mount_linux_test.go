package driver

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMountInside(t *testing.T) {
	const table = `22 1 0:21 / / rw - btrfs /dev/sda1 rw
30 22 0:40 / /mnt/tank rw - zfs tank rw
31 30 0:41 / /mnt/tank/media/photos rw - zfs tank/photos rw
32 30 0:42 / /mnt/tank/media/with\040space/deep rw - zfs tank/deep rw
33 22 0:40 /media /srv/media rw - zfs tank rw
34 22 0:50 / /mnt/disk rw - ext4 /dev/sdb1 rw
35 34 0:50 /a /mnt/disk/b/again rw - ext4 /dev/sdb1 rw
36 22 0:60 / /mnt/other rw - xfs /dev/sdc1 rw
37 36 0:61 / /mnt/other/media/photos rw - xfs /dev/sdd1 rw
`
	for _, tc := range []struct{ dir, name, want string }{
		{"/mnt/tank", "media", "/mnt/tank/media/photos"},
		{"/mnt/tank/media", "photos", "/mnt/tank/media/photos"},
		{"/mnt/tank/media", "with space", "/mnt/tank/media/with space/deep"},
		{"/mnt/tank/media", "photo", ""}, // no more than the start of a name
		{"/mnt/tank/media", "music", ""},
		{"/mnt/tank/media/photos", "2026", ""},             // inside the mount
		{"/srv/media", "photos", "/mnt/tank/media/photos"}, // the same folder by another mount
		{"/srv/media", "music", ""},
		{"/mnt/disk", "b", "/mnt/disk/b/again"},
		{"/mnt/disk", "a", ""},
		{"/mnt/disk/b/again", "b", ""}, // is a/b, not b
		{"/", "mnt", "/mnt/tank"},
		{"/mnt/other", "media", "/mnt/other/media/photos"},
	} {
		if got := mountInside(table, tc.dir, tc.name); got != tc.want {
			t.Errorf("%s in %s: %q, want %q", tc.name, tc.dir, got, tc.want)
		}
	}
	if got := mountInside("", "/mnt/tank", "media"); got != "" {
		t.Errorf("no mounts: %q", got)
	}
}

// A folder that has a filesystem mounted in it stays where it is, also when
// that came while the backup was being read.
func TestRestoreInPlaceLeavesAFolderWithAMount(t *testing.T) {
	for _, engine := range []string{"", "rustic"} {
		for _, when := range []string{"before", "during", "elsewhere"} {
			t.Run(engine+" "+when, func(t *testing.T) {
				s := newRestoreSwap(t, engine, "team/a", "")
				item := filepath.Join(s.dest, "cron.d")
				table := func(point string) string {
					return fmt.Sprintf("22 1 0:21 / / rw - btrfs /dev/sda1 rw\n31 22 0:41 / %s rw - zfs tank/sub rw\n", point)
				}
				mounts := filepath.Join(t.TempDir(), "mountinfo")
				first := table("/mnt/elsewhere")
				if when == "before" {
					first = table(item + "/sub")
				}
				layFiles(t, map[string]string{mounts: first})
				saved := sourceMountinfoPath
				sourceMountinfoPath = mounts
				t.Cleanup(func() { sourceMountinfoPath = saved })
				if when == "during" {
					name := engine
					if name == "" {
						name = "restic"
					}
					tool := filepath.Join(toolDirs[0], name)
					mustOK(t, os.Rename(tool, tool+".real"))
					layFiles(t, map[string]string{mounts + ".new": table(item + "/sub")})
					mustOK(t, os.WriteFile(tool, []byte(fmt.Sprintf("#!/bin/sh\ncase \" $* \" in *\" restore \"*) cp %q %q ;; esac\nexec \"$0.real\" \"$@\"\n", mounts+".new", mounts)), 0o700))
				}
				before := contentOf(t, s.dest)
				s.req.InPlace = true
				var log strings.Builder
				_, err := NewLinux().RestoreBackup(t.Context(), s.req, testCreds, &log)
				if when == "elsewhere" {
					if err != nil {
						t.Fatalf("%v\n%s", err, log.String())
					}
					s.after = s.dest
					s.wantInPlace(t)
					return
				}
				if err == nil || !strings.Contains(err.Error(), "another filesystem is mounted at "+item+"/sub") {
					t.Fatalf("%v\n%s", err, log.String())
				}
				if started := strings.Contains(log.String(), "Restoring "); started != (when == "during") {
					t.Errorf("log %q", log.String())
				}
				wantUntouched(t, s.dest, before)
			})
		}
	}
}
