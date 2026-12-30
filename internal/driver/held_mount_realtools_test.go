//go:build realtools

package driver

// Shares of another machine mounted on a folder held open:
// test/held_mount_realtools.sh exports a folder with a file "hello" over NFS
// and SMB on this machine and names both in DISKYARD_MOUNT_SOURCES.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestRealMountOnAHeldFolder(t *testing.T) {
	sources := strings.Fields(os.Getenv("DISKYARD_MOUNT_SOURCES"))
	if len(sources) == 0 {
		t.Fatal("DISKYARD_MOUNT_SOURCES is not set")
	}
	for _, s := range sources {
		protocol, source, _ := strings.Cut(s, "=")
		for _, swap := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, swapped %v", protocol, swap), func(t *testing.T) {
				ctx, h, base := context.Background(), NewLinux(), t.TempDir()
				h.ShareRoots = []string{base}
				team, victim := filepath.Join(base, "team"), filepath.Join(base, "victim")
				mustOK(t, os.Mkdir(team, 0o755))
				mustOK(t, os.MkdirAll(filepath.Join(victim, "far/away"), 0o755))
				// People may name the folder through a link.
				mustOK(t, os.Symlink(team, filepath.Join(base, "link")))
				path, at := filepath.Join(base, "link/far/away"), filepath.Join(team, "far/away")
				if swap {
					real := findTool("mount")
					saved := toolDirs
					defer func() { toolDirs = saved }()
					bin := fakeTools(t, map[string]string{"mount": fmt.Sprintf("mv %[1]s %[1]s.held; ln -s %[2]s %[1]s\nexec %[3]s \"$@\"\n", team, victim, real)})
					toolDirs = append([]string{bin}, saved...)
					at = filepath.Join(team+".held", "far/away")
				}
				err := h.MountRemote(ctx, domain.RemoteMount{ID: "held", Name: "held", Protocol: protocol, Source: source, Mountpoint: path}, "")
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := h.UnmountRemote(ctx, at); err != nil {
						t.Error(err)
					}
				}()
				if folder, types, err := mountsAt(at); err != nil || folder != at || len(types) != 1 {
					t.Errorf("mounted at %s: %q, %v", folder, types, err)
				}
				if !isMountpoint(at) || !h.IsMounted(ctx, at) {
					t.Errorf("%s is not listed as a mount point", at)
				}
				if got := readText(t, filepath.Join(at, "hello")); got != "hello\n" {
					t.Errorf("the share holds %q", got)
				}
				if left := entries(t, filepath.Join(victim, "far/away")); len(left) != 0 {
					t.Errorf("mounted on the other folder: %q", left)
				}
				for _, table := range []string{"/proc/self/mountinfo", "/run/mount/utab"} {
					b, _ := os.ReadFile(table)
					if strings.Contains(string(b), "/proc/self/fd") {
						t.Errorf("%s:\n%s", table, b)
					}
				}
				if !swap {
					if !h.IsMounted(ctx, path) {
						t.Errorf("%s is not a mount point", path)
					}
					if err := h.UnmountRemote(ctx, path); err != nil {
						t.Error(err)
					}
					if _, types, _ := mountsAt(at); len(types) != 0 {
						t.Errorf("still mounted: %q", types)
					}
				}
			})
		}
	}
}
