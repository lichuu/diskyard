package driver

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// Where nfs-utils keeps its configuration and the live exports.
var (
	nfsEtcDir   = "/etc"
	nfsLiveFile = "/var/lib/nfs/etab"
)

// exportsState is what the live NFS exports were made from, and the live
// file itself. exportfs replaces that file only when the exports differ, so
// while both are the same nobody has changed what is exported: no other
// exportfs, no restart of the NFS server and no edit still to be applied.
type exportsState struct {
	config [sha256.Size]byte
	live   exportsLive
}

type exportsLive struct {
	ino         uint64
	size        int64
	mtim, ctime unix.Timespec
}

// readExportsConfig sums up every file `exportfs -ra` reads its exports and
// settings from, path among them. It says no if one cannot be read, or if
// the live exports are kept somewhere else than nfsLiveFile.
func readExportsConfig(path string) (sum [sha256.Size]byte, ok bool) {
	files := []string{path, filepath.Join(nfsEtcDir, "exports"), filepath.Join(nfsEtcDir, "nfs.conf")}
	for _, dir := range []string{"exports.d", "nfs.conf.d"} {
		entries, err := os.ReadDir(filepath.Join(nfsEtcDir, dir))
		if err != nil && !os.IsNotExist(err) {
			return sum, false
		}
		for _, e := range entries {
			files = append(files, filepath.Join(nfsEtcDir, dir, e.Name()))
		}
	}
	slices.Sort(files)
	h := sha256.New()
	for _, f := range slices.Compact(files) {
		data, err := os.ReadFile(f)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return sum, false
		}
		if strings.HasPrefix(f, filepath.Join(nfsEtcDir, "nfs.conf")) {
			for line := range strings.Lines(string(data)) {
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "state-directory-path") {
					return sum, false
				}
			}
		}
		one := sha256.Sum256(data)
		h.Write([]byte(f + "\x00"))
		h.Write(one[:])
	}
	return [sha256.Size]byte(h.Sum(nil)), true
}

// exportsUpToDate reports whether running exportfs again could change
// nothing: content is what path holds, and since the last clean run neither
// the configuration nor the live exports were touched.
func (h *LinuxHost) exportsUpToDate(path, content string) bool {
	if h.exported == nil {
		return false
	}
	if cur, ok := readFileIfExists(path); !ok || string(cur) != content {
		return false
	}
	config, ok := readExportsConfig(path)
	live, liveOK := readExportsLive()
	return ok && liveOK && *h.exported == exportsState{config, live}
}

func readExportsLive() (exportsLive, bool) {
	var st unix.Stat_t
	if err := unix.Stat(nfsLiveFile, &st); err != nil {
		return exportsLive{}, false
	}
	return exportsLive{ino: st.Ino, size: st.Size, mtim: st.Mtim, ctime: st.Ctim}, true
}
