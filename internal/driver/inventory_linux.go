package driver

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// linuxStorageProbe reaches the real machine for the storage inventory.
func linuxStorageProbe() storageProbe {
	return storageProbe{
		has: func(tool string) bool { return findTool(tool) != "" },
		run: func(ctx context.Context, tool string, args ...string) (string, string, int, error) {
			return runTool(ctx, tool, args, "")
		},
		readFile: os.ReadFile,
		statfs:   statfsUsage,
		byID:     func() map[string]string { return readByIDLinks("/dev/disk/by-id") },
		now:      time.Now,
	}
}

// statfsUsage returns a mounted filesystem's size, used and free bytes as df
// shows them (free is what an unprivileged user can still write).
func statfsUsage(mp string) (int64, int64, int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(mp, &st); err != nil {
		return 0, 0, 0, err
	}
	bs := int64(st.Bsize)
	size := int64(st.Blocks) * bs
	return size, size - int64(st.Bfree)*bs, int64(st.Bavail) * bs, nil
}

// readByIDLinks maps each link in dir (/dev/disk/by-id) to the kernel
// device path it points at. Reading udev's links touches no disk.
func readByIDLinks(dir string) map[string]string {
	links := map[string]string{}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return links
	}
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		t, err := os.Readlink(p)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(t) {
			t = filepath.Join(dir, t)
		}
		links[p] = filepath.Clean(t)
	}
	return links
}
