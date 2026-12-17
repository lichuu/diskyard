//go:build linux

package driver

// Recalling NFSv4 delegations before a window closes the folder.
//
// An NFSv4 client that has closed a file may keep a delegation on it for
// minutes. nfsd keeps the file open for as long as the delegation lasts, in
// the mount it exports: the rule's view, or a pool over the same disks. So
// that mount's mergerfs process keeps the branch file open, and the drain
// waits for a file nobody uses. Once the view is closed, or the folder
// covered, the file can no longer be reached by any path, so the delegation
// can only be recalled before that.
//
// The recall is the kernel's own: an open for writing conflicts with the
// lease nfsd holds for a delegation, read or write. In Linux 6.12,
// do_dentry_open (fs/open.c) calls break_lease before the filesystem's
// ->open, and __break_lease (fs/locks.c) calls lm_break on every conflicting
// lease before it returns EWOULDBLOCK to an O_NONBLOCK opener. For nfsd's
// leases lm_break is nfsd_break_deleg_cb, which queues a CB_RECALL to the
// client and keeps the lease until the delegation comes back. So the open
// fails before mergerfs hears of it: nothing is opened on a branch, nothing
// written or truncated, no time stamp changes and no client is disconnected.
// A client whose applications closed the file returns the delegation; one
// where the file is still open turns it into an ordinary open state, which
// the drain waits for and refuses on as before. nfsd then refuses a new
// delegation on that file for 30 to 60 seconds (its blocked_delegations
// filter), longer than the window takes to close. FUSE has no setlease of
// its own, so nfsd gets its leases on a mergerfs file from generic_setlease,
// as on any filesystem.
//
// Only a file that has a delegation is opened, and only a regular one: the
// path is first opened with O_PATH (which neither breaks a lease nor reaches
// mergerfs) without following any symlink or leaving the mount, and its
// device and inode must be the ones nfsd names for the delegation. Should the
// delegation have gone between that look and the open, the open goes through
// to mergerfs, which opens the branch file for writing and closes it again;
// that writes nothing, though a watcher of the file sees it closed after
// writing.
//
// The candidates are what the window already saw in its check: branch files
// under the rule's directories held open by a mergerfs process, at their
// place in the view and in each kept pool. Failing to recall is never an
// error in itself: the drain decides.
//
// A run that closes the folder recalls too, before it asks for the window
// (recallIdle): it decides which files are idle before the folder closes,
// and a delegated file would count as open there. Its candidates are the
// files it would move now that only an open handle keeps back.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// placementGateRecallWait is how long the gate waits for clients to give
// their delegations back before it closes the folder.
const placementGateRecallWait = 5 * time.Second

// placementRecallPath is a file of the folder at its place in a mount the
// gate may recall through: rel under root.
type placementRecallPath struct{ root, rel string }

// recallPaths are the files a mergerfs process held open under the rule's
// directories when seen was taken, at their place in the view and in each
// kept pool.
func recallPaths(rec placementGateRecord, seen *AccessReport) []placementRecallPath {
	if seen == nil {
		return nil
	}
	var out []placementRecallPath
	for _, it := range seen.Processes.Items {
		if it.Kind != "process_open" || !isMergerfsCommand(it.Command) {
			continue
		}
		out = addRecallPlaces(out, rec, it.Path)
	}
	return out
}

// addRecallPlaces adds the places of a branch file of the rule (path) in the
// view and in each kept pool to out, each once.
func addRecallPlaces(out []placementRecallPath, rec placementGateRecord, path string) []placementRecallPath {
	add := func(root, rel string) {
		if p := (placementRecallPath{root, rel}); !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	path = filepath.Clean(path)
	for _, b := range rec.Branches {
		b = filepath.Clean(b)
		rel, ok := strings.CutPrefix(path, b+"/")
		if !ok || rel == "" {
			continue
		}
		add(rec.ClientPath, rel)
		for _, p := range rec.Pools {
			for i, d := range p.Dirs {
				if filepath.Clean(d) == b && i < len(p.Shown) {
					add(p.Shown[i], rel)
				}
			}
		}
	}
	return out
}

// isMergerfsCommand says whether a command line is mergerfs's, however it
// was started (mergerfs, mount.mergerfs, a full path).
func isMergerfsCommand(cmd string) bool {
	f := strings.Fields(cmd)
	return len(f) > 0 && strings.Contains(filepath.Base(f[0]), "mergerfs")
}

// recallDelegations asks NFSv4 clients to give back their delegations on the
// folder's files, waits a little for them, looks once more and recalls what
// was delegated meanwhile. It changes nothing and fails nothing: what is left
// is the drain's to wait for.
func (g *placementGate) recallDelegations(ctx context.Context, rec placementGateRecord, seen *AccessReport) {
	g.recall(ctx, recallPaths(rec, seen))
}

// recallIdle is the recall a run that closes the folder asks for before it
// decides which files are idle, before any window: files are branch files of
// the rule (placementBranchFile) that only an open handle keeps from moving.
// nfsd keeps a file open, through the view or a pool over the disks, for as
// long as a client holds a delegation on it, so a file nobody uses would
// look busy, and a run with nothing else to do would not close the folder.
// It is the same recall as the window's, through the rule's view when it is
// mounted and through every pool over the disks that shows the folder. It
// changes nothing and fails nothing; it says whether a client was asked.
func (g *placementGate) recallIdle(ctx context.Context, t PlacementGateTarget, files []placementBranchFile) bool {
	cp, err := placementPath(t.Rule.Rule.ClientPath, "client path")
	if err != nil || len(files) == 0 {
		return false
	}
	branches, err := placementViewBranches(t.Rule.Rule)
	if err != nil {
		return false
	}
	rec := placementGateRecord{ClientPath: cp, FSName: placementFSNamePrefix + t.Rule.ID}
	for _, b := range branches {
		rec.Branches = append(rec.Branches, b.Dir)
	}
	if g.host.viewMounted(cp, rec.FSName) != nil {
		rec.ClientPath = "" // not the rule's view: nothing is opened there
	}
	if pools, err := g.host.poolsOver(rec.Branches, cp, rec.FSName); err == nil {
		rec.Pools = pools
	}
	return len(g.recall(ctx, recallPlacesOf(rec, files))) > 0
}

// recallPlacesOf is addRecallPlaces for every file, leaving out a place
// under an empty root.
func recallPlacesOf(rec placementGateRecord, files []placementBranchFile) []placementRecallPath {
	var out []placementRecallPath
	for _, f := range files {
		out = addRecallPlaces(out, rec, filepath.Join(f.dir, f.rel))
	}
	return slices.DeleteFunc(out, func(p placementRecallPath) bool { return p.root == "" })
}

// recall asks for the delegations on the files at paths back, in up to two
// rounds, waiting up to recallWait in each for them to come back. It reports
// the files it asked about.
func (g *placementGate) recall(ctx context.Context, paths []placementRecallPath) []fileKey {
	if len(paths) == 0 {
		return nil
	}
	asked := map[fileKey]bool{}
	var all []fileKey
	for round := 0; round < 2; round++ {
		delegs, err := g.host.nfsDelegations()
		if err != nil {
			return all
		}
		want := map[fileKey]bool{}
		for k := range delegs {
			if !asked[k] {
				want[k] = true
			}
		}
		if len(want) == 0 {
			return all
		}
		var keys []fileKey
		for _, p := range paths {
			if k, ok, err := g.host.recallDelegation(p.root, p.rel, want); err == nil && ok && !slices.Contains(keys, k) {
				keys = append(keys, k)
				asked[k] = true
			}
		}
		if len(keys) == 0 {
			return all
		}
		all = append(all, keys...)
		deadline := g.now().Add(g.recallWait)
		for g.now().Before(deadline) {
			select {
			case <-ctx.Done():
				return all
			case <-time.After(g.poll):
			}
			delegs, err = g.host.nfsDelegations()
			if err != nil || !slices.ContainsFunc(keys, func(k fileKey) bool { return delegs[k] }) {
				break
			}
		}
	}
	return all
}

// nfsDelegations reads the delegations every NFSv4 client holds, by the
// device and inode nfsd names them with. Without nfsd there are none.
func nfsDelegations(procRoot string) (map[fileKey]bool, error) {
	clients, err := os.ReadDir(filepath.Join(procRoot, "fs", "nfsd", "clients"))
	if errors.Is(err, os.ErrNotExist) {
		return map[fileKey]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[fileKey]bool{}
	for _, cl := range clients {
		data, err := os.ReadFile(filepath.Join(procRoot, "fs", "nfsd", "clients", cl.Name(), "states"))
		if err != nil {
			if alive(err) {
				return nil, err
			}
			continue // the client went away meanwhile
		}
		parseNFSDelegations(string(data), out)
	}
	return out, nil
}

// parseNFSDelegations adds the files of the delegation lines of a client's
// states file to into. nfsd prints a delegation as one line (nfs4_show_deleg):
//
//	{ type: deleg, access: r, superblock: "00:3c:5078781533327500977", filename: "imports/seen.txt" }
//
// after "- " and its state id. The superblock is the hex major and minor
// of the filesystem, then the inode, printed signed (%ld), so a large inode
// number shows negative. The file name is its last two components only and
// identifies nothing.
func parseNFSDelegations(text string, into map[fileKey]bool) {
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "- ") || !strings.Contains(line, "type: deleg,") {
			continue
		}
		if k, ok := nfsStateFile(line); ok {
			into[k] = true
		}
	}
}

// nfsStateFile reads the superblock field of a state line.
func nfsStateFile(line string) (fileKey, bool) {
	_, rest, ok := strings.Cut(line, `superblock: "`)
	if !ok {
		return fileKey{}, false
	}
	sb, _, ok := strings.Cut(rest, `"`)
	f := strings.Split(sb, ":")
	if !ok || len(f) != 3 {
		return fileKey{}, false
	}
	maj, err1 := strconv.ParseUint(f[0], 16, 32)
	min, err2 := strconv.ParseUint(f[1], 16, 32)
	if err1 != nil || err2 != nil {
		return fileKey{}, false
	}
	var ino uint64
	if n, err := strconv.ParseInt(f[2], 10, 64); err == nil {
		ino = uint64(n)
	} else if ino, err = strconv.ParseUint(f[2], 10, 64); err != nil {
		return fileKey{}, false
	}
	return fileKey{unix.Mkdev(uint32(maj), uint32(min)), ino}, true
}

// recallNFSDelegation opens rel under root for writing without blocking, if
// it is a regular file in the same mount as root whose device and inode are
// in delegs: that starts the recall of its delegation. It reports the file
// and whether it was asked.
func recallNFSDelegation(root, rel string, delegs map[fileKey]bool) (fileKey, bool, error) {
	dir, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fileKey{}, false, err
	}
	defer unix.Close(dir)
	fd, err := unix.Openat2(dir, rel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return fileKey{}, false, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fileKey{}, false, err
	}
	k := fileKey{uint64(st.Dev), st.Ino}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || !delegs[k] {
		return k, false, nil
	}
	// Opened again through the handle, so it is this very file: no name is
	// looked up a second time. O_NOFOLLOW cannot go with it (the handle is
	// a link), and is not needed: the handle leads to one regular file.
	w, err := unix.Open(fmt.Sprintf("/proc/self/fd/%d", fd), unix.O_WRONLY|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	switch {
	case err == nil:
		unix.Close(w) // the delegation was gone already
	case errors.Is(err, unix.EWOULDBLOCK):
		// The lease is being broken: the client has been asked.
	default:
		return k, false, err
	}
	return k, true, nil
}

func (linuxGateHost) nfsDelegations() (map[fileKey]bool, error) { return nfsDelegations("/proc") }

func (linuxGateHost) recallDelegation(root, rel string, delegs map[fileKey]bool) (fileKey, bool, error) {
	return recallNFSDelegation(root, rel, delegs)
}
