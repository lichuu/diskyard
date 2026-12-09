package system

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"
)

// Restoring from a snapshot (DESIGN.md, "Restoring from a snapshot"): list
// the folders of one snapshot of a share, and copy one file or folder of it
// back into the live share at the same place, never over anything.
//
// Both paths come from a browser. Every directory on the way is opened one
// component at a time with O_NOFOLLOW from a descriptor already checked: the
// snapshot's top from the share's folder (itself walked from / the same
// way), the place in the share from the share's folder. A symbolic link
// anywhere on either way is refused when it is met, and the copy is made
// between the two opened descriptors, never by path, so a link swapped in
// after the check leads nowhere. Inside what is copied, links are copied as
// links and never followed.
//
// The copy is made into a private folder diskyard makes in the destination
// (mode 0700, owned by root, so nobody else can put anything in it), then
// renamed to its final name with RENAME_NOREPLACE: what is there already is
// never replaced, and a copy that fails or is stopped never shows under the
// final name.

// Kinds of entry in a snapshot.
const (
	EntryFolder = "folder"
	EntryFile   = "file"
	EntryLink   = "link"
	EntryOther  = "other"
)

const (
	// MaxSnapshotEntries caps one listing of a snapshot's folder; the
	// rest are counted, up to maxSnapshotScan.
	MaxSnapshotEntries = 1000
	maxSnapshotScan    = 200000
	// RestoreStagingPrefix starts the name of the private folder a copy is
	// made in before it gets its final name.
	RestoreStagingPrefix = ".diskyard-restore-"
	maxRestoreNames      = 100
)

// SnapshotEntry is one entry of a folder in a snapshot.
type SnapshotEntry struct {
	Name string `json:"name"`
	// Kind is folder, file, link or other (a device, pipe or socket).
	Kind string `json:"kind"`
	// SizeBytes is a file's size; null for anything else.
	SizeBytes *int64     `json:"sizeBytes"`
	Modified  *time.Time `json:"modified"`
	// Target is where a link points, as written; it is never followed.
	Target string `json:"target,omitempty"`
	// CanRestore is false for what diskyard does not restore: anything
	// that is not a file, folder or link, and a name that is not valid
	// UTF-8 (it cannot travel through the page unchanged).
	CanRestore bool `json:"canRestore"`
}

// SnapshotFolder is one folder of a snapshot.
type SnapshotFolder struct {
	Entries []SnapshotEntry
	// Total is how many entries the folder has (up to the scan limit);
	// Entries holds the first MaxSnapshotEntries of them, folders first.
	Total int
	// More is set when the folder holds more entries than were counted.
	More bool
}

// RestoreNotFound is a path that is not in the snapshot.
type RestoreNotFound struct{ Msg string }

func (e *RestoreNotFound) Error() string { return e.Msg }

// SplitSnapshotPath checks a path inside a snapshot or share, relative to
// its top, as a browser sends it ("Projects/2026/report.docx"; "" is the
// top), and returns its components. Any name a filesystem allows is
// accepted except "." and "..": the components are opened one by one, so
// nothing in a name can climb out.
func SplitSnapshotPath(rel string) ([]string, error) {
	if rel == "" {
		return nil, nil
	}
	if len(rel) > 4096 || strings.ContainsRune(rel, 0) {
		return nil, &InputError{"The path is too long or holds a NUL character."}
	}
	if strings.HasPrefix(rel, "/") {
		return nil, &InputError{"Give the path inside the snapshot, without a leading /."}
	}
	comps := strings.Split(rel, "/")
	for _, c := range comps {
		switch {
		case c == "":
			return nil, &InputError{fmt.Sprintf("%q has an empty part; give a path such as Projects/report.docx.", rel)}
		case c == "." || c == "..":
			return nil, &InputError{fmt.Sprintf("%q holds %q; give the path inside the snapshot without . or .. parts.", rel, c)}
		case len(c) > 255:
			return nil, &InputError{"A name in the path is longer than 255 bytes."}
		}
	}
	return comps, nil
}

// snapshotTop is the folder that holds a snapshot's files: the share's
// folder, .zfs/snapshot or .snapshots, then the snapshot's name, which must
// be one plain name.
func snapshotTop(v Volume, snapshot string) (string, error) {
	dir := SnapshotDir(v)
	if dir == "" {
		return "", &InputError{NotSnapshottable(v)}
	}
	if snapshot == "" || snapshot == "." || snapshot == ".." || strings.ContainsAny(snapshot, "/\x00") {
		return "", &InputError{fmt.Sprintf("%q is not a snapshot name.", snapshot)}
	}
	return v.Path + "/" + dir + "/" + snapshot, nil
}

const dirOpenFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

// fdPath names an open descriptor as a path: the kernel resolves it to the
// very directory that was opened, wherever it has been moved since, and a
// child process given the descriptor sees the same.
func fdPath(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }

// reopen opens the directory open as dir again: a descriptor of its own,
// closed on exec.
func reopen(dir int) (int, error) { return syscall.Openat(dir, ".", dirOpenFlags, 0) }

// openBelow opens the folders comps below the directory open as dir, one at
// a time, never through a link. dir stays open. where names the place for
// messages ("the snapshot", "the share").
func openBelow(dir int, comps []string, where string) (int, error) {
	fd, err := reopen(dir)
	if err != nil {
		return -1, err
	}
	for i, c := range comps {
		next, err := syscall.Openat(fd, c, dirOpenFlags, 0)
		if err != nil {
			shown := strings.Join(comps[:i+1], "/")
			var st syscall.Stat_t
			isLink := syscall.Lstat(fdPath(fd)+"/"+c, &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFLNK
			_ = syscall.Close(fd) // read-only
			switch {
			case errors.Is(err, syscall.ENOENT):
				return -1, &RestoreNotFound{fmt.Sprintf("%s is not in %s.", shown, where)}
			case isLink:
				return -1, &InputError{fmt.Sprintf("%s in %s is a symbolic link; diskyard never follows links there.", shown, where)}
			case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP):
				return -1, &InputError{fmt.Sprintf("%s in %s is not a folder.", shown, where)}
			}
			return -1, fmt.Errorf("could not open %s in %s: %w", shown, where, err)
		}
		_ = syscall.Close(fd) // read-only
		fd = next
	}
	return fd, nil
}

// openSnapshot opens the folder rel (components) of a snapshot of the
// share's folder v.
func (s *System) openSnapshot(v Volume, snapshot string, comps []string) (int, error) {
	top, err := snapshotTop(v, snapshot)
	if err != nil {
		return -1, err
	}
	root, err := s.openDir(top)
	if err != nil {
		var in *InputError
		if errors.As(err, &in) && strings.HasSuffix(in.Msg, " does not exist") {
			return -1, &RestoreNotFound{fmt.Sprintf("The files of snapshot %s cannot be found at %s.", snapshot, top)}
		}
		return -1, err
	}
	defer func() { _ = syscall.Close(root) }()
	return openBelow(root, comps, "the snapshot")
}

func entryKind(m fs.FileMode) string {
	switch {
	case m.IsDir():
		return EntryFolder
	case m.IsRegular():
		return EntryFile
	case m&fs.ModeSymlink != 0:
		return EntryLink
	}
	return EntryOther
}

// ListSnapshotFolder lists the folder rel of a snapshot of the share's
// folder v: folders first, then by name, at most MaxSnapshotEntries.
func (s *System) ListSnapshotFolder(v Volume, snapshot, rel string) (SnapshotFolder, error) {
	comps, err := SplitSnapshotPath(rel)
	if err != nil {
		return SnapshotFolder{}, err
	}
	fd, err := s.openSnapshot(v, snapshot, comps)
	if err != nil {
		return SnapshotFolder{}, s.scrub(err)
	}
	f := os.NewFile(uintptr(fd), fdPath(fd))
	defer func() { _ = f.Close() }() // read-only
	type item struct {
		name string
		dir  bool
	}
	var items []item
	out := SnapshotFolder{Entries: []SnapshotEntry{}}
	for len(items) < maxSnapshotScan {
		batch, err := f.ReadDir(1024)
		for _, e := range batch {
			items = append(items, item{e.Name(), e.IsDir()})
		}
		if errors.Is(err, io.EOF) || (err == nil && len(batch) == 0) {
			break
		}
		if err != nil {
			return out, s.scrub(fmt.Errorf("could not list the snapshot's folder: %w", err))
		}
	}
	if len(items) >= maxSnapshotScan {
		out.More = true
	}
	out.Total = len(items)
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.dir != b.dir {
			return a.dir
		}
		la, lb := strings.ToLower(a.name), strings.ToLower(b.name)
		if la != lb {
			return la < lb
		}
		return a.name < b.name
	})
	if len(items) > MaxSnapshotEntries {
		items = items[:MaxSnapshotEntries]
	}
	for _, it := range items {
		e := SnapshotEntry{Name: it.name, Kind: EntryOther}
		p := fdPath(fd) + "/" + it.name
		if fi, err := os.Lstat(p); err == nil {
			e.Kind = entryKind(fi.Mode())
			t := fi.ModTime().UTC()
			e.Modified = &t
			if e.Kind == EntryFile {
				e.SizeBytes = i64p(fi.Size())
			}
			if e.Kind == EntryLink {
				e.Target, _ = os.Readlink(p) // shown only
			}
		}
		e.CanRestore = e.Kind != EntryOther && utf8.ValidString(it.name)
		out.Entries = append(out.Entries, e)
	}
	return out, nil
}

// RestoreSpec is one restore: Path (relative to the snapshot's top) out
// of Snapshot of the share's folder Volume, back to the same place in the
// share. Taken is when the snapshot was taken, for the name of a copy put
// beside something already there.
type RestoreSpec struct {
	Volume   Volume
	Snapshot string
	Path     string
	Taken    *time.Time
	// OnStaging is told the name of the private folder the copy is made
	// in, before anything is copied, so a restore that is killed can be
	// tidied up by the next one (RemoveRestoreLeftover).
	OnStaging func(into, staging string)
}

// RestorePlan is what a restore will do, before it does it.
type RestorePlan struct {
	// Kind is file, folder or link.
	Kind string
	// Into is the folder in the share the copy goes into, relative to the
	// share's folder ("" is its top); Name the name it has in the snapshot.
	Into string
	Name string
}

// RestoreDone is what a restore did.
type RestoreDone struct {
	RestorePlan
	// Final is the name it was given: Name, or a name saying where it came
	// from when something was there already.
	Final string
	// Bytes is what was copied, as the snapshot stores it.
	Bytes int64
	// Reflinked is set when no space was checked because the copy shares
	// its blocks with the snapshot (Btrfs).
	Reflinked bool
}

// restoreWays is a restore's opened ends: the folder in the snapshot that
// holds what is restored, and the folder in the share it goes into.
type restoreWays struct {
	plan     RestorePlan
	src, dst int
}

func (w *restoreWays) close() {
	if w.src >= 0 {
		_ = syscall.Close(w.src) // read-only
	}
	if w.dst >= 0 {
		_ = syscall.Close(w.dst) // read-only
	}
}

// open checks a restore and opens both ends.
func (s *System) openRestore(r RestoreSpec) (*restoreWays, error) {
	w := &restoreWays{src: -1, dst: -1}
	comps, err := SplitSnapshotPath(r.Path)
	if err != nil {
		return nil, err
	}
	if len(comps) == 0 {
		return nil, &InputError{"Choose a file or folder in the snapshot to restore; diskyard does not roll a whole share back."}
	}
	if dir := SnapshotDir(r.Volume); dir != "" && comps[0] == strings.Split(dir, "/")[0] {
		return nil, &InputError{fmt.Sprintf("%s holds snapshots, not files of the share; it cannot be restored.", comps[0])}
	}
	parent, name := comps[:len(comps)-1], comps[len(comps)-1]
	w.plan = RestorePlan{Into: strings.Join(parent, "/"), Name: name}
	if strings.HasPrefix(name, RestoreStagingPrefix) {
		return nil, &InputError{fmt.Sprintf("%s is a copy diskyard was making when the snapshot was taken; it is not restored.", name)}
	}
	if w.src, err = s.openSnapshot(r.Volume, r.Snapshot, parent); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(fdPath(w.src) + "/" + name)
	if err != nil {
		w.close()
		if errors.Is(err, os.ErrNotExist) {
			return nil, &RestoreNotFound{fmt.Sprintf("%s is not in the snapshot.", r.Path)}
		}
		return nil, fmt.Errorf("could not look at %s in the snapshot: %w", r.Path, err)
	}
	w.plan.Kind = entryKind(fi.Mode())
	if w.plan.Kind == EntryOther {
		w.close()
		return nil, &InputError{fmt.Sprintf("%s is not a file, folder or link (a device, pipe or socket); diskyard restores only those.", r.Path)}
	}
	share, err := s.openDir(r.Volume.Path)
	if err != nil {
		w.close()
		return nil, err
	}
	w.dst, err = openBelow(share, parent, "the share")
	_ = syscall.Close(share) // read-only
	if err != nil {
		w.close()
		var nf *RestoreNotFound
		if errors.As(err, &nf) {
			return nil, &InputError{fmt.Sprintf("The folder %s is no longer in the share, so %s has nowhere to go back to; restore the folder itself instead.", w.plan.Into, name)}
		}
		return nil, err
	}
	return w, nil
}

// PlanRestore checks a restore without copying anything: the path is in
// the snapshot, is a file, folder or link, and the folder it goes back to
// is still in the share, reached without a link.
func (s *System) PlanRestore(r RestoreSpec) (RestorePlan, error) {
	w, err := s.openRestore(r)
	if err != nil {
		return RestorePlan{}, s.scrub(err)
	}
	defer w.close()
	return w.plan, nil
}

// Restore copies Path out of the snapshot back into the share: into a
// private folder first, then renamed to its own name, or to a name saying
// where it came from when that name is taken. Nothing in the share is ever
// replaced, merged into or removed. Stopping ctx stops the copy and takes
// it away again. say gets each step, for the log.
func (s *System) Restore(ctx context.Context, r RestoreSpec, say func(string)) (RestoreDone, error) {
	if say == nil {
		say = func(string) {}
	}
	w, err := s.openRestore(r)
	if err != nil {
		return RestoreDone{}, s.scrub(err)
	}
	defer w.close()
	done := RestoreDone{RestorePlan: w.plan}
	src := fdPath(w.src) + "/" + w.plan.Name
	need, err := treeSize(ctx, src)
	if err != nil {
		return done, s.scrub(fmt.Errorf("could not measure %s in the snapshot: %w", r.Path, err))
	}
	done.Bytes = need
	say(fmt.Sprintf("%s is a %s of %s", r.Path, w.plan.Kind, SizeWords(need)))
	if r.Volume.Filesystem == "btrfs" {
		// The snapshot and the share are on one Btrfs filesystem, so the
		// copy shares the snapshot's blocks (reflink) and needs no room.
		done.Reflinked = true
	} else {
		free, err := freeBytes(w.dst, r.Volume)
		if err != nil {
			return done, s.scrub(err)
		}
		if need > free {
			where := "the share"
			if w.plan.Into != "" {
				where = w.plan.Into
			}
			return done, &InputError{fmt.Sprintf("%s needs about %s, and %s has only %s free. Make room first, or restore something smaller.", w.plan.Name, SizeWords(need), where, SizeWords(free))}
		}
	}
	final, err := s.viaStaging(w.dst, w.plan.Into, func(staging string) {
		if r.OnStaging != nil {
			r.OnStaging(w.plan.Into, staging)
		}
		say("copying into " + joinRel(w.plan.Into, staging))
	}, func(stage int) (int, string, string, error) {
		if err := s.copyOut(ctx, w.src, stage, w.plan.Name); err != nil {
			return -1, "", "", err
		}
		from, err := reopen(stage)
		return from, w.plan.Name, w.plan.Kind, err
	}, r.Taken, "", say)
	if err != nil {
		return done, err
	}
	done.Final = final
	return done, nil
}

// viaStaging makes a private folder (mode 0700, owned by root, so nobody
// else can put anything in it) in the folder open as dst, which into names
// for messages (relative to the share's folder, or the folder's own path),
// tells onStaging its name, and has fill put what is restored in it. fill
// returns the folder (a descriptor viaStaging closes) that holds it, its
// name there and its kind. That is then placed in dst with placeNoReplace
// under name, or a name saying where it came from (source: "" for a
// snapshot, "backup"), and the private folder is removed. On any failure
// the private folder goes with whatever was in it, so a partial copy never
// shows under a name of its own.
func (s *System) viaStaging(dst int, into string, onStaging func(staging string), fill func(stage int) (from int, got, kind string, err error), taken *time.Time, source string, say func(string)) (string, error) {
	staging, err := newStagingName()
	if err != nil {
		return "", err
	}
	onStaging(staging)
	if err := syscall.Mkdirat(dst, staging, 0o700); err != nil {
		return "", s.scrub(fmt.Errorf("could not make a folder to copy into: %w", err))
	}
	stage, err := syscall.Openat(dst, staging, dirOpenFlags, 0)
	if err != nil {
		_ = syscall.Rmdir(fdPath(dst) + "/" + staging)
		return "", s.scrub(fmt.Errorf("could not open the folder to copy into: %w", err))
	}
	defer func() { _ = syscall.Close(stage) }() // read-only
	cleanup := func(failure error) error {
		rmErr := os.RemoveAll(fdPath(dst) + "/" + staging)
		if rmErr != nil {
			return s.scrub(fmt.Errorf("%w; the partial copy could not be removed (%v), so %s is left in the share", failure, rmErr, joinRel(into, staging)))
		}
		return s.scrub(failure)
	}
	from, got, kind, err := fill(stage)
	if err != nil {
		return "", cleanup(err)
	}
	final, err := placeNoReplace(from, dst, got, kind, taken, source)
	_ = syscall.Close(from) // read-only
	if err != nil {
		return "", cleanup(err)
	}
	// What is left is the private folder, empty or holding only the empty
	// folders a backup restored on the way (restic restores the full path).
	if err := os.RemoveAll(fdPath(dst) + "/" + staging); err != nil {
		say(fmt.Sprintf("the empty folder %s could not be removed: %v", joinRel(into, staging), err))
	}
	return final, nil
}

func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func newStagingName() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[b[i]&31]
	}
	return RestoreStagingPrefix + string(b), nil
}

// treeSize is what path (a file, link or folder, never followed) takes on
// disk, as allocated blocks.
func treeSize(ctx context.Context, path string) (int64, error) {
	var total int64
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var st syscall.Stat_t
		if err := syscall.Lstat(p, &st); err != nil {
			return err
		}
		total += st.Blocks * 512
		return nil
	})
	return total, err
}

// freeBytes is the room left in the folder open as fd: what statfs gives an
// unprivileged writer, and no more than the share's limit leaves.
func freeBytes(fd int, v Volume) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Fstatfs(fd, &st); err != nil {
		return 0, fmt.Errorf("could not read the free space of the share: %w", err)
	}
	free := int64(st.Bavail) * st.Bsize
	if v.LimitBytes != nil && v.UsedBytes != nil {
		free = min(free, max(0, *v.LimitBytes-*v.UsedBytes))
	}
	return free, nil
}

// SizeWords writes a size for a sentence: 1.5 GB, 820 kB (decimal units,
// as the page shows them).
func SizeWords(n int64) string {
	units := []string{"bytes", "kB", "MB", "GB", "TB", "PB", "EB"}
	f := float64(n)
	i := 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if i == 0 {
		if n == 1 {
			return "1 byte"
		}
		return fmt.Sprintf("%d bytes", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// RestoredName is the name of a copy put back beside something already
// there: "report (from 2026-03-01 02-00).docx", then ", 2" and so on for
// n > 1; n == 0 is the name itself. Only characters every SMB client
// accepts are added (no colon), the extension stays last so the file
// still opens with the same program, and the result fits in 255 bytes.
func RestoredName(name string, taken *time.Time, n int) string {
	return RestoredNameFrom(name, "", taken, n)
}

// RestoredNameFrom is RestoredName for a copy from source: "" for a
// snapshot ("report (from 2026-03-01 02-00).docx"), "backup" for a backup
// ("report (from backup 2026-03-01 02-00).docx").
func RestoredNameFrom(name, source string, taken *time.Time, n int) string {
	if n == 0 {
		return name
	}
	tag := "from snapshot"
	if source != "" {
		tag = "from " + source
	}
	if taken != nil {
		stamp := taken.Local().Format("2006-01-02 15-04")
		if source == "" {
			tag = "from " + stamp
		} else {
			tag += " " + stamp
		}
	}
	if n > 1 {
		tag += ", " + strconv.Itoa(n)
	}
	stem, ext := name, ""
	if i := strings.LastIndex(name, "."); i > 0 && len(name)-i <= 10 && !strings.ContainsAny(name[i:], " ") {
		stem, ext = name[:i], name[i:]
	}
	suffix := " (" + tag + ")" + ext
	for len(stem)+len(suffix) > 255 && stem != "" {
		_, size := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-size]
	}
	return stem + suffix
}

// renameat2 numbers, by architecture; the syscall package has no constant.
var renameat2Nr = map[string]uintptr{"amd64": 316, "arm64": 276, "riscv64": 276, "loong64": 276, "386": 353, "arm": 382, "ppc64le": 357, "ppc64": 357, "s390x": 347}

const renameNoReplace = 1

func renameat2(olddir int, oldname string, newdir int, newname string, flags uint) error {
	nr, ok := renameat2Nr[runtime.GOARCH]
	if !ok {
		return syscall.ENOSYS
	}
	o, err := syscall.BytePtrFromString(oldname)
	if err != nil {
		return err
	}
	n, err := syscall.BytePtrFromString(newname)
	if err != nil {
		return err
	}
	_, _, e := syscall.Syscall6(nr, uintptr(olddir), uintptr(unsafe.Pointer(o)), uintptr(newdir), uintptr(unsafe.Pointer(n)), uintptr(flags), 0)
	runtime.KeepAlive(o)
	runtime.KeepAlive(n)
	if e != 0 {
		return e
	}
	return nil
}

func linkat(olddir int, oldname string, newdir int, newname string) error {
	o, err := syscall.BytePtrFromString(oldname)
	if err != nil {
		return err
	}
	n, err := syscall.BytePtrFromString(newname)
	if err != nil {
		return err
	}
	_, _, e := syscall.Syscall6(syscall.SYS_LINKAT, uintptr(olddir), uintptr(unsafe.Pointer(o)), uintptr(newdir), uintptr(unsafe.Pointer(n)), 0, 0)
	runtime.KeepAlive(o)
	runtime.KeepAlive(n)
	if e != 0 {
		return e
	}
	return nil
}

// placeNoReplace moves name from the folder open as from into the folder
// open as to, under name or, when that is taken, the first free
// RestoredName. It never replaces anything: RENAME_NOREPLACE, or where the
// filesystem lacks it (ZFS before 2.2.0 answers EINVAL), a hard link for a
// file or link, which fails on an existing name just the same. A folder
// then is renamed after checking the name is free; the only thing a rename
// can replace is an empty folder made in that instant, and it is never
// merged into.
func placeNoReplace(from, to int, name, kind string, taken *time.Time, source string) (string, error) {
	for n := 0; n < maxRestoreNames; n++ {
		cand := RestoredNameFrom(name, source, taken, n)
		err := renameat2(from, name, to, cand, renameNoReplace)
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) {
			err = placeFallback(from, to, name, cand, kind)
		}
		switch {
		case err == nil:
			return cand, nil
		case errors.Is(err, syscall.EEXIST), errors.Is(err, syscall.ENOTEMPTY):
			continue
		}
		return "", fmt.Errorf("could not give the copy its name %s: %w", cand, err)
	}
	what := "snapshots"
	if source != "" {
		what = source + "s"
	}
	return "", &InputError{fmt.Sprintf("%s and %d copies of it from %s are in the way; tidy some up and restore again.", name, maxRestoreNames-1, what)}
}

func placeFallback(from, to int, name, cand, kind string) error {
	if kind != EntryFolder {
		if err := linkat(from, name, to, cand); err != nil {
			return err
		}
		return syscall.Unlinkat(from, name)
	}
	var st syscall.Stat_t
	switch err := syscall.Lstat(fdPath(to)+"/"+cand, &st); {
	case err == nil:
		return syscall.EEXIST
	case !errors.Is(err, syscall.ENOENT):
		return err
	}
	return syscall.Renameat(from, name, to, cand)
}

// --- the copy ---

// restoreTools are the programs a restore runs: cp only, in the one shape
// CheckRestoreCommand allows.
var restoreTools = map[string]bool{"cp": true}

// RestoreToolPath is the absolute path of cp, or "".
func RestoreToolPath() string { return findTool(restoreTools, "cp") }

// RestoreArgs are cp's arguments for copying name from the folder passed
// as descriptor 3 into the one passed as 4: -a (recursive, links as links,
// owner, group, mode, times, hard links), --preserve=xattr so a lost
// extended attribute (Samba's Windows ACLs in security.NTACL, DOS
// attributes in user.DOSATTRIB) is an error and not silently dropped, as
// -a alone allows; --reflink=auto (shared blocks where the filesystem can,
// as Btrfs can between a snapshot and its subvolume); -T so an existing
// folder at the target is never copied into; and -- before the paths.
func RestoreArgs(name string) []string {
	return []string{"-a", "--preserve=xattr", "--reflink=auto", "--no-target-directory", "--",
		"/proc/self/fd/3/" + name, "/proc/self/fd/4/" + name}
}

// CheckRestoreCommand allows exactly RestoreArgs of one name: a single
// component, not . or .., without NUL, under fixed descriptors.
func CheckRestoreCommand(program string, args []string) error {
	ok := filepath.Clean(program) == program && filepath.Base(program) == "cp"
	inDir := false
	for _, d := range toolDirs {
		inDir = inDir || filepath.Dir(program) == d
	}
	if !ok || !inDir {
		return fmt.Errorf("refusing to run %q for a restore", program)
	}
	if len(args) == 7 {
		name := strings.TrimPrefix(args[5], "/proc/self/fd/3/")
		want := RestoreArgs(name)
		same := name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
		for i := range want {
			same = same && args[i] == want[i]
		}
		if same {
			return nil
		}
	}
	return fmt.Errorf("refusing to run cp with arguments %q", args)
}

// copyOut copies name from the folder open as src into the one open as
// dst: with cp on a host, in-process on the fake host (no command runs
// there, and there are no owners or extended attributes to keep).
func (s *System) copyOut(ctx context.Context, src, dst int, name string) error {
	if _, fake := s.Runner.(*DevRunner); fake {
		return copyTree(ctx, fdPath(src)+"/"+name, fdPath(dst)+"/"+name)
	}
	program := RestoreToolPath()
	if program == "" {
		return errors.New("cp is not installed")
	}
	args := RestoreArgs(name)
	if err := CheckRestoreCommand(program, args); err != nil {
		return err
	}
	// The child gets its own descriptors of both folders; os.File owns
	// and closes these, never the caller's.
	s3, err := reopen(src)
	if err != nil {
		return err
	}
	srcF := os.NewFile(uintptr(s3), "snapshot")
	defer func() { _ = srcF.Close() }() // read-only
	d4, err := reopen(dst)
	if err != nil {
		return err
	}
	dstF := os.NewFile(uintptr(d4), "share")
	defer func() { _ = dstF.Close() }() // read-only
	var errs strings.Builder
	code, err := JobExec{}.Run(ctx, JobCommand{Program: program, Args: args, ExtraFiles: []*os.File{srcF, dstF},
		Stderr: func(line string) {
			if errs.Len() < 2000 {
				errs.WriteString(strings.ReplaceAll(line, "/proc/self/fd/3/", "") + "\n")
			}
		}})
	if err != nil {
		return err
	}
	if code != 0 {
		msg := strings.TrimSpace(strings.ReplaceAll(errs.String(), "/proc/self/fd/4/", ""))
		if msg == "" {
			msg = "exit status " + strconv.Itoa(code)
		}
		return fmt.Errorf("cp failed: %s", msg)
	}
	return nil
}

// copyTree is the fake host's copy: folders, files and links (as links),
// with modes and modification times; never through a link.
func copyTree(ctx context.Context, from, to string) error {
	// A folder's mode and times are set once its entries are in, deepest
	// first, as writing into it changes them.
	type dirInfo struct {
		path string
		fi   fs.FileInfo
	}
	var dirs []dirInfo
	err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p) // p is under from
		target := filepath.Join(to, rel)
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case fi.IsDir():
			if err := os.Mkdir(target, fi.Mode().Perm()|0o700); err != nil {
				return err
			}
			dirs = append(dirs, dirInfo{target, fi})
			return nil
		case fi.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case fi.Mode().IsRegular():
			if err := copyFile(p, target, fi.Mode().Perm()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s is not a file, folder or link", rel)
		}
		return os.Chtimes(target, fi.ModTime(), fi.ModTime())
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if err := os.Chmod(d.path, d.fi.Mode().Perm()); err != nil {
			return err
		}
		if err := os.Chtimes(d.path, d.fi.ModTime(), d.fi.ModTime()); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(from, to string, perm fs.FileMode) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }() // read-only
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// RemoveRestoreLeftover removes the private folder a restore that was
// stopped before it finished left in the folder into (relative to the
// share's folder path), with what is in it. Only a name diskyard makes
// is accepted.
func (s *System) RemoveRestoreLeftover(sharePath, into, staging string) error {
	if !strings.HasPrefix(staging, RestoreStagingPrefix) || strings.ContainsAny(staging, "/\x00") || len(staging) != len(RestoreStagingPrefix)+12 {
		return fmt.Errorf("%q is not a folder diskyard copies into", staging)
	}
	comps, err := SplitSnapshotPath(into)
	if err != nil {
		return err
	}
	share, err := s.openDir(sharePath)
	if err != nil {
		return err
	}
	dir, err := openBelow(share, comps, "the share")
	_ = syscall.Close(share) // read-only
	if err != nil {
		return s.scrub(err)
	}
	defer func() { _ = syscall.Close(dir) }() // read-only
	return s.scrub(os.RemoveAll(fdPath(dir) + "/" + staging))
}

// WriteFakeSnapshotFiles copies the share folder's files into a snapshot of
// it on the fake host, where the files of a snapshot are kept as a plain
// copy (dev and demo); the snapshot folders themselves are left out.
func (s *System) WriteFakeSnapshotFiles(v Volume, snapshot string) error {
	return fakeSnapshotCopy(s.HostPath(v.Path), v, snapshot)
}

func fakeSnapshotCopy(hostFolder string, v Volume, snapshot string) error {
	top, err := snapshotTop(Volume{Path: hostFolder, Kind: v.Kind}, snapshot)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(top, 0o755); err != nil {
		return err
	}
	skip := strings.Split(SnapshotDir(v), "/")[0]
	entries, err := os.ReadDir(hostFolder)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == skip || strings.HasPrefix(e.Name(), RestoreStagingPrefix) {
			continue
		}
		if err := copyTree(context.Background(), filepath.Join(hostFolder, e.Name()), filepath.Join(top, e.Name())); err != nil {
			return err
		}
	}
	return nil
}
