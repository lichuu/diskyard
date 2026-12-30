//go:build linux

package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// --- a rule over two folders, with files the test knows everything about ---

type wantFile struct {
	sum   string
	mode  uint32
	mtime int64
	xattr string // "" where the filesystem keeps no user xattrs
}

type moveFixture struct {
	root, primary, secondary, journal string
	rule                              domain.PlacementRule
	parity                            bool
	want                              map[string]wantFile
	dirs                              map[string]wantFile // folders under the primary, by relative path
}

const testXattr = "user.diskyard.test"

func newMoveFixture(t *testing.T) *moveFixture {
	t.Helper()
	root, err := os.MkdirTemp("", "dymove")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	f := &moveFixture{
		root: root, primary: root + "/fast/imports", secondary: root + "/archive/imports",
		journal: root + "/state/placement-handoffs/r1",
		want:    map[string]wantFile{}, dirs: map[string]wantFile{},
	}
	for _, d := range []string{f.primary, f.secondary} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.rule = domain.PlacementRule{
		ClientPath: "/srv/imports", Direction: "to_secondary",
		Primary:   domain.PlacementTier{Directories: []string{f.primary}, ReserveBytes: 1},
		Secondary: &domain.PlacementTier{Directories: []string{f.secondary}, ReserveBytes: 1},
	}
	f.write(t, "done/2026/photos/a.raw", 2<<20+3, 0o600)
	f.writeSparse(t, "done/disk.img")
	f.write(t, "done/report.pdf", 300<<10+17, 0o640)
	f.settleDirs(t)
	return f
}

func (f *moveFixture) mkdirs(t *testing.T, rel string) {
	t.Helper()
	parts := strings.Split(rel, "/")
	for i := range parts {
		d := strings.Join(parts[:i+1], "/")
		if _, ok := f.dirs[d]; ok {
			continue
		}
		p := filepath.Join(f.primary, d)
		if err := os.Mkdir(p, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o750); err != nil {
			t.Fatal(err)
		}
		w := wantFile{mode: 0o750}
		if unix.Setxattr(p, testXattr, []byte("dir:"+d), 0) == nil {
			w.xattr = "dir:" + d
		}
		f.dirs[d] = w
	}
}

// settleDirs gives every folder a fixed time once its contents are written.
func (f *moveFixture) settleDirs(t *testing.T) {
	t.Helper()
	keys := slices.Sorted(func(yield func(string) bool) {
		for k := range f.dirs {
			if !yield(k) {
				return
			}
		}
	})
	for i, d := range keys {
		ts := time.Date(2024, 3, 1, 10, 0, i, 123456789, time.UTC)
		if err := os.Chtimes(filepath.Join(f.primary, d), ts, ts); err != nil {
			t.Fatal(err)
		}
		w := f.dirs[d]
		w.mtime = ts.UnixNano()
		f.dirs[d] = w
	}
}

func (f *moveFixture) finishFile(t *testing.T, rel string, mode uint32) {
	t.Helper()
	p := filepath.Join(f.primary, rel)
	w := wantFile{mode: mode}
	if unix.Setxattr(p, testXattr, []byte("file:"+rel), 0) == nil {
		w.xattr = "file:" + rel
	}
	if err := os.Chmod(p, fs.FileMode(mode)); err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2025, 1, 2, 3, 4, len(f.want), 987654321, time.UTC)
	if err := os.Chtimes(p, ts, ts); err != nil {
		t.Fatal(err)
	}
	w.mtime = ts.UnixNano()
	w.sum = sumFile(t, p)
	f.want[rel] = w
}

func (f *moveFixture) write(t *testing.T, rel string, size int, mode uint32) {
	t.Helper()
	f.mkdirs(t, filepath.Dir(rel))
	data := make([]byte, size)
	rand.New(rand.NewSource(int64(len(rel)))).Read(data)
	if err := os.WriteFile(filepath.Join(f.primary, rel), data, 0o600); err != nil {
		t.Fatal(err)
	}
	f.finishFile(t, rel, mode)
}

// writeSparse writes two islands of data in a 12 MiB file that is mostly hole.
func (f *moveFixture) writeSparse(t *testing.T, rel string) {
	t.Helper()
	f.mkdirs(t, filepath.Dir(rel))
	fh, err := os.Create(filepath.Join(f.primary, rel))
	if err != nil {
		t.Fatal(err)
	}
	island := bytes.Repeat([]byte("sparse!"), 10000)
	for _, off := range []int64{0, 8 << 20} {
		if _, err := fh.WriteAt(island, off); err != nil {
			t.Fatal(err)
		}
	}
	if err := fh.Truncate(12 << 20); err != nil {
		t.Fatal(err)
	}
	_ = fh.Close()
	f.finishFile(t, rel, 0o644)
}

func sumFile(t *testing.T, p string) string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(raw)
	return hex.EncodeToString(s[:])
}

func (f *moveFixture) job() placementMoveJob {
	return placementMoveJob{RuleID: "r1", Revision: 1, Rule: f.rule, Parity: f.parity, JournalDir: f.journal}
}

type allowAccess struct{}

func (allowAccess) Acquire(context.Context) (func() error, error) {
	return func() error { return nil }, nil
}

func testBusy(ctx context.Context) (map[fileKey]string, error) {
	return busyPlacementFiles(ctx, []string{"/proc/self/fd"}, nil)
}

func (f *moveFixture) deps(fault func(string)) placementMoveDeps {
	return placementMoveDeps{
		access: allowAccess{},
		probe:  func(path string, _ int) (string, int64, error) { return "fs:" + path, 1 << 40, nil },
		busy:   testBusy,
		fault:  fault,
	}
}

// moveCrash is what a fault hook throws to stop a move dead, as a crash
// would: no error handling, no cleanup, only open handles closed.
type moveCrash struct{ point string }

func crashAt(point string, nth int) func(string) {
	hits := 0
	return func(p string) {
		if p == point {
			if hits++; hits == nth {
				panic(moveCrash{p})
			}
		}
	}
}

func (f *moveFixture) runWith(ctx context.Context, deps placementMoveDeps) (rep *PlacementMoveReport, err error, crashed *moveCrash) {
	defer func() {
		if r := recover(); r != nil {
			c, ok := r.(moveCrash)
			if !ok {
				panic(r)
			}
			crashed = &c
		}
	}()
	rep, err = runPlacementMove(ctx, f.job(), deps)
	return rep, err, nil
}

func (f *moveFixture) run(fault func(string)) (*PlacementMoveReport, error, *moveCrash) {
	return f.runWith(context.Background(), f.deps(fault))
}

// reconcile is what a restart does before any new work: open the journal
// afresh and reconcile every unfinished handoff.
func (f *moveFixture) reconcile(t *testing.T) placementReconcile {
	t.Helper()
	j, err := OpenHandoffJournal(f.journal)
	if err != nil {
		t.Fatal(err)
	}
	m := &placementMover{ruleID: "r1", ruleRev: 1, journal: j, parity: f.parity, busy: testBusy}
	branches, err := placementViewBranches(f.rule)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range branches {
		s, err := openPlacementSide(b.Dir, b.Tier, b.Reserve, 0, true)
		if err != nil {
			t.Fatal(err)
		}
		defer s.close()
		m.sides = append(m.sides, s)
	}
	rr, err := m.reconcile(context.Background(), true)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return rr
}

func (f *moveFixture) branches() []string { return []string{f.primary, f.secondary} }

// visible is the file a client sees under rel: mergerfs looks the name up on
// each branch in order and serves the first that has it.
func (f *moveFixture) visible(rel string) (string, bool) {
	for _, b := range f.branches() {
		if _, err := os.Lstat(filepath.Join(b, rel)); err == nil {
			return filepath.Join(b, rel), true
		}
	}
	return "", false
}

func checkFile(t *testing.T, p string, w wantFile, what string) {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Errorf("%s: %v", what, err)
		return
	}
	if got := sumFile(t, p); got != w.sum {
		t.Errorf("%s: contents %s, want %s", what, got[:12], w.sum[:12])
	}
	if st.Mode&0o7777 != w.mode {
		t.Errorf("%s: mode %04o, want %04o", what, st.Mode&0o7777, w.mode)
	}
	if st.Mtim.Nano() != w.mtime {
		t.Errorf("%s: mtime %d, want %d", what, st.Mtim.Nano(), w.mtime)
	}
	if st.Nlink != 1 {
		t.Errorf("%s: %d links", what, st.Nlink)
	}
	if w.xattr != "" {
		buf := make([]byte, 256)
		n, err := unix.Lgetxattr(p, testXattr, buf)
		if err != nil || string(buf[:n]) != w.xattr {
			t.Errorf("%s: xattr %q %v, want %q", what, buf[:max(n, 0)], err, w.xattr)
		}
	}
}

// userFiles lists every regular file on a branch outside the private area.
func userFiles(t *testing.T, branch string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	err := filepath.WalkDir(branch, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(branch, p)
		if d.IsDir() && rel == placementPrivateName {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			out[rel] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func privateFiles(t *testing.T, branch, area string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(branch, placementPrivateName, area))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// checkVisible: every fixture file a client can see by name is whole and
// right, and nothing else (a partial copy) is visible on any branch.
func (f *moveFixture) checkVisible(t *testing.T, except ...string) {
	t.Helper()
	for rel, w := range f.want {
		if slices.Contains(except, rel) {
			continue
		}
		p, ok := f.visible(rel)
		if !ok {
			t.Errorf("%s is visible nowhere", rel)
			continue
		}
		checkFile(t, p, w, "visible "+rel)
	}
	for _, b := range f.branches() {
		for rel := range userFiles(t, b) {
			if _, known := f.want[rel]; !known && !slices.Contains(except, rel) {
				t.Errorf("%s on %s is not a file the test made", rel, b)
			}
		}
	}
}

// settled checks the end state of reconciliation: each file on exactly one
// branch, whole, with its metadata; nothing staged or retired; nothing left
// in the journal. It returns which files moved.
func (f *moveFixture) settled(t *testing.T) map[string]bool {
	t.Helper()
	f.checkVisible(t)
	moved := map[string]bool{}
	for rel, w := range f.want {
		_, errP := os.Lstat(filepath.Join(f.primary, rel))
		_, errS := os.Lstat(filepath.Join(f.secondary, rel))
		switch {
		case errP == nil && errS == nil:
			t.Errorf("%s is on both branches", rel)
		case errS == nil:
			moved[rel] = true
			checkFile(t, filepath.Join(f.secondary, rel), w, "moved "+rel)
		case errP == nil:
			checkFile(t, filepath.Join(f.primary, rel), w, "unmoved "+rel)
		}
	}
	for _, b := range f.branches() {
		for _, area := range []string{placementStagingName, placementRecoveryName} {
			if left := privateFiles(t, b, area); len(left) > 0 && !(f.parity && area == placementRecoveryName) {
				t.Errorf("%s/%s still holds %v", b, area, left)
			}
		}
	}
	j, err := OpenHandoffJournal(f.journal)
	if err != nil {
		t.Fatal(err)
	}
	if u, c := j.Unfinished(), j.Corrupt(); (len(u) > 0 && !f.parity) || len(c) > 0 {
		t.Errorf("journal still holds %+v %+v", u, c)
	}
	return moved
}

// checkMovedDirs: folders the publish made carry the source folders'
// ownership, mode, times and extended attributes.
func (f *moveFixture) checkMovedDirs(t *testing.T) {
	t.Helper()
	for d, w := range f.dirs {
		p := filepath.Join(f.secondary, d)
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			t.Errorf("folder %s: %v", d, err)
			continue
		}
		if st.Mode&0o7777 != w.mode || int(st.Uid) != os.Getuid() {
			t.Errorf("folder %s: mode %04o uid %d", d, st.Mode&0o7777, st.Uid)
		}
		// "done" receives later files, which moves its time as any write would.
		if d != "done" && st.Mtim.Nano() != w.mtime {
			t.Errorf("folder %s: mtime %d, want %d", d, st.Mtim.Nano(), w.mtime)
		}
		if w.xattr != "" {
			buf := make([]byte, 256)
			n, err := unix.Lgetxattr(p, testXattr, buf)
			if err != nil || string(buf[:n]) != w.xattr {
				t.Errorf("folder %s: xattr %q %v", d, buf[:max(n, 0)], err)
			}
		}
	}
}

// --- the behaviour ---

func TestPlacementMoveMovesABatch(t *testing.T) {
	f := newMoveFixture(t)
	rep, err, crashed := f.run(nil)
	if err != nil || crashed != nil {
		t.Fatalf("run: %v %v", err, crashed)
	}
	var total int64 = 2<<20 + 3 + 12<<20 + 300<<10 + 17
	if rep.MovedFiles != 3 || rep.PendingFiles != 0 || rep.PendingBytes != 0 || rep.CopiedBytes != total ||
		rep.VerifiedBytes != total || rep.ReclaimedBytes != total || rep.AwaitingParityBytes != 0 || len(rep.Blocked) != 0 {
		t.Fatalf("report %+v (want %d bytes each)", rep, total)
	}
	moved := f.settled(t)
	if len(moved) != 3 {
		t.Fatalf("moved %v", moved)
	}
	f.checkMovedDirs(t)
	// The hole stayed a hole.
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(f.secondary, "done/disk.img"), &st); err != nil || st.Blocks*512 >= 4<<20 {
		t.Errorf("sparse file allocates %d bytes on the destination: %v", st.Blocks*512, err)
	}
	// The private area exists, is the agent's own and nobody else's.
	for _, b := range f.branches() {
		fi, err := os.Lstat(filepath.Join(b, placementPrivateName))
		if err != nil || fi.Mode().Perm() != 0o700 || !fi.IsDir() {
			t.Errorf("private area on %s: %v %v", b, fi, err)
		}
	}
	// A second pass finds nothing to do and changes nothing.
	rep, err, _ = f.run(nil)
	if err != nil || rep.MovedFiles != 0 || rep.PendingFiles != 0 {
		t.Fatalf("second run %+v %v", rep, err)
	}
	f.settled(t)
}

func TestPlacementMoveToPrimaryUsesTheSameCode(t *testing.T) {
	f := newMoveFixture(t)
	f.primary, f.secondary = f.secondary, f.primary // the files start on secondary
	f.rule.Primary.Directories, f.rule.Secondary.Directories = []string{f.primary}, []string{f.secondary}
	f.rule.Direction, f.rule.RecoveryTargetBytes = "to_primary", 2
	rep, err, _ := f.run(nil)
	if err != nil || rep.MovedFiles != 3 {
		t.Fatalf("%+v %v", rep, err)
	}
	for rel, w := range f.want {
		checkFile(t, filepath.Join(f.primary, rel), w, rel)
		if _, err := os.Lstat(filepath.Join(f.secondary, rel)); err == nil {
			t.Errorf("%s still on secondary", rel)
		}
	}
}

// TestPlacementMoveCrashAtEveryPoint kills the move at every point a handoff
// passes, on its second file, then restarts twice. Whatever the point:
// clients see one whole, correct copy of every file, no partial file, the
// source until the move completed, and after reconciliation every file sits
// on exactly one branch with nothing left staged, retired or journaled.
func TestPlacementMoveCrashAtEveryPoint(t *testing.T) {
	for _, point := range placementFaultPoints {
		t.Run(strings.ReplaceAll(point, " ", "_"), func(t *testing.T) {
			t.Parallel()
			f := newMoveFixture(t)
			_, _, crashed := f.run(crashAt(point, 2))
			if crashed == nil {
				t.Fatalf("never reached %q", point)
			}
			f.checkVisible(t)
			first := f.reconcile(t)
			second := f.reconcile(t)
			if len(first.blocked)+len(second.blocked) > 0 {
				t.Fatalf("reconciliation blocked: %v %v", first.blocked, second.blocked)
			}
			if second.finished != 0 {
				t.Errorf("the second reconciliation still had work: %+v", second)
			}
			moved := f.settled(t)
			if !moved["done/2026/photos/a.raw"] {
				t.Errorf("the file before the crash did not stay moved: %v", moved)
			}
			// The mover then finishes the job.
			rep, err, _ := f.run(nil)
			if err != nil {
				t.Fatalf("run after restart: %v", err)
			}
			if moved = f.settled(t); len(moved) != 3 {
				t.Fatalf("after the rerun moved %v (%+v)", moved, rep)
			}
		})
	}
}

// TestPlacementMoveCrashThenReplacement crashes at every point, then gives the
// file's name to a new file on the source branch before the restart, as a
// user saving a new version would. The replacement is never touched and is
// what clients see; anything reconciliation cannot explain is kept and
// blocked, never resolved by deleting.
func TestPlacementMoveCrashThenReplacement(t *testing.T) {
	const rel = "done/disk.img" // the second file in path order
	replacement := []byte("a new version saved while the mover was down")
	for _, point := range placementFaultPoints {
		t.Run(strings.ReplaceAll(point, " ", "_"), func(t *testing.T) {
			t.Parallel()
			f := newMoveFixture(t)
			if _, _, crashed := f.run(crashAt(point, 2)); crashed == nil {
				t.Fatalf("never reached %q", point)
			}
			p := filepath.Join(f.primary, rel)
			tmp := p + ".saving"
			if err := os.WriteFile(tmp, replacement, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, p); err != nil {
				t.Fatal(err)
			}
			first, second := f.reconcile(t), f.reconcile(t)
			if len(first.blocked) != len(second.blocked) {
				t.Errorf("reconciliation is not stable: %v then %v", first.blocked, second.blocked)
			}
			if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, replacement) {
				t.Fatalf("the replacement was not preserved: %q %v", got, err)
			}
			if v, _ := f.visible(rel); v != p {
				t.Errorf("clients see %s, not the replacement", v)
			}
			f.checkVisible(t, rel)
			// A published copy of the old version is the original, whole.
			if _, err := os.Lstat(filepath.Join(f.secondary, rel)); err == nil {
				checkFile(t, filepath.Join(f.secondary, rel), f.want[rel], "published old version")
			}
			// Anything still journaled is blocked and keeps its files.
			j, err := OpenHandoffJournal(f.journal)
			if err != nil {
				t.Fatal(err)
			}
			if n := len(j.Unfinished()); n != len(second.blocked) {
				t.Errorf("%d unfinished handoffs, %d reported blocked", n, len(second.blocked))
			}
			if len(second.blocked) > 0 {
				if _, err, _ := f.run(nil); err == nil || !strings.Contains(err.Error(), "need review") {
					t.Errorf("a run with a blocked handoff went ahead: %v", err)
				}
			}
		})
	}
}

// TestPlacementMoveCrashWhileAborting: a name taken at the destination during
// the copy aborts the handoff, and a crash at any point of that abort still
// leaves the intruder and the source alone.
func TestPlacementMoveCrashWhileAborting(t *testing.T) {
	const rel = "done/2026/photos/a.raw"
	intruder := []byte("someone else's file")
	for _, point := range []string{"before journal aborted", "after journal aborted", "before discard", "after discard", "before forget", "after forget"} {
		t.Run(strings.ReplaceAll(point, " ", "_"), func(t *testing.T) {
			f := newMoveFixture(t)
			crash := crashAt(point, 1)
			_, _, crashed := f.run(func(p string) {
				if p == "before publish" {
					if err := os.WriteFile(filepath.Join(f.secondary, rel), intruder, 0o644); err != nil && !errors.Is(err, fs.ErrExist) {
						panic(err)
					}
				}
				crash(p)
			})
			if crashed == nil {
				t.Fatalf("never reached %q", point)
			}
			f.reconcile(t)
			f.reconcile(t)
			if got, err := os.ReadFile(filepath.Join(f.secondary, rel)); err != nil || !bytes.Equal(got, intruder) {
				t.Fatalf("the intruder was touched: %q %v", got, err)
			}
			checkFile(t, filepath.Join(f.primary, rel), f.want[rel], "source")
		})
	}
}

// failNthFS fails the n-th journal save (counting record writes and
// removals) at one of its steps: before anything is written ("create"), or
// after the record is renamed into place but before its folder is flushed
// ("dirsync"), when the save may or may not have reached the disk.
type failNthFS struct {
	handoffFS
	n, count int
	at       string
}

func (f *failNthFS) tick(kind string) error {
	if kind == "create" || kind == "remove" {
		f.count++
	}
	if f.count == f.n && (kind == f.at || (f.at == "create" && kind == "remove")) {
		f.count = -1000
		return errors.New("injected journal failure")
	}
	return nil
}

func (f *failNthFS) Create(p string) (handoffWrite, error) {
	if err := f.tick("create"); err != nil {
		return nil, err
	}
	return f.handoffFS.Create(p)
}

func (f *failNthFS) Remove(p string) error {
	if strings.HasSuffix(p, ".tmp") {
		return f.handoffFS.Remove(p)
	}
	if err := f.tick("remove"); err != nil {
		return err
	}
	return f.handoffFS.Remove(p)
}

func (f *failNthFS) SyncDir(dir string) error {
	if err := f.tick("dirsync"); err != nil {
		return err
	}
	return f.handoffFS.SyncDir(dir)
}

// TestPlacementMoveJournalFailureAtEachTransition makes each journal save of
// one handoff fail in turn (planned, copied, published, retired, released,
// forgotten). The move stops there with an error, every copy is kept, and a
// restart reconciles to one whole copy per file.
func TestPlacementMoveJournalFailureAtEachTransition(t *testing.T) {
	for _, at := range []string{"create", "dirsync"} {
		for n := 1; n <= 6; n++ {
			t.Run(at+"_"+string(rune('0'+n)), func(t *testing.T) {
				t.Parallel()
				f := newMoveFixture(t)
				deps := f.deps(nil)
				deps.journal = func(dir string) (*HandoffJournal, error) {
					return openHandoffJournal(dir, &failNthFS{handoffFS: osHandoffFS{}, n: n, at: at})
				}
				_, err, _ := f.runWith(context.Background(), deps)
				if err == nil || !strings.Contains(err.Error(), "every copy") {
					t.Fatalf("a failed save did not stop the move in plain words: %v", err)
				}
				f.checkVisible(t)
				const rel = "done/2026/photos/a.raw"
				if _, err := os.Lstat(filepath.Join(f.primary, rel)); err != nil {
					// The original left its name: it must be in recovery.
					if left := privateFiles(t, f.primary, placementRecoveryName); n < 5 && len(left) != 1 {
						t.Errorf("the original is neither at its name nor in recovery: %v", left)
					}
				}
				f.reconcile(t)
				f.reconcile(t)
				f.settled(t)
				if _, err, _ := f.run(nil); err != nil {
					t.Fatal(err)
				}
				if moved := f.settled(t); len(moved) != 3 {
					t.Fatalf("moved %v", moved)
				}
			})
		}
	}
}

func TestPlacementMoveSourceChangedMidCopy(t *testing.T) {
	f := newMoveFixture(t)
	const rel = "done/2026/photos/a.raw"
	p := filepath.Join(f.primary, rel)
	once := false
	placementCopyHook = func() error {
		if !once {
			once = true
			fh, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				return err
			}
			_, _ = fh.Write([]byte("appended while copying"))
			_ = fh.Close()
		}
		return nil
	}
	defer func() { placementCopyHook = nil }()
	rep, err, _ := f.run(nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.MovedFiles != 2 || !hasFinding(rep.Skipped, "changed", rel) {
		t.Fatalf("%+v", rep)
	}
	raw, _ := os.ReadFile(p)
	if !bytes.HasSuffix(raw, []byte("appended while copying")) || len(raw) != 2<<20+3+22 {
		t.Fatalf("the source lost its append: %d bytes", len(raw))
	}
	if _, err := os.Lstat(filepath.Join(f.secondary, rel)); err == nil {
		t.Fatal("a copy of the changed file was published")
	}
	if left := privateFiles(t, f.secondary, placementStagingName); len(left) != 0 {
		t.Fatalf("staging holds %v", left)
	}
}

func hasFinding(list []domain.PlacementFinding, code, path string) bool {
	for _, f := range list {
		if f.Code == code && slices.Contains(f.Examples, path) {
			return true
		}
	}
	return false
}

func TestPlacementMoveDestinationNameAppears(t *testing.T) {
	f := newMoveFixture(t)
	const rel = "done/report.pdf"
	hits := 0
	rep, err, _ := f.run(func(p string) {
		// The report is the third file: its name is taken after its own
		// checks passed and its copy was made, just before it is published.
		if p == "before publish" {
			if hits++; hits == 3 {
				_ = os.WriteFile(filepath.Join(f.secondary, rel), []byte("arrived first"), 0o644)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !hasFinding(rep.Skipped, "destination_exists", rel) {
		t.Fatalf("%+v", rep)
	}
	if got, _ := os.ReadFile(filepath.Join(f.secondary, rel)); string(got) != "arrived first" {
		t.Fatalf("the destination file was replaced: %q", got)
	}
	checkFile(t, filepath.Join(f.primary, rel), f.want[rel], "source")
	if left := privateFiles(t, f.secondary, placementStagingName); len(left) != 0 {
		t.Fatalf("staging holds %v", left)
	}
}

func TestPlacementMoveDestinationFull(t *testing.T) {
	f := newMoveFixture(t)
	// The scan thinks there is room; the destination itself has less than
	// its reserve plus the smallest file.
	var sfs unix.Statfs_t
	if err := unix.Statfs(f.secondary, &sfs); err != nil {
		t.Fatal(err)
	}
	f.rule.Secondary.ReserveBytes = int64(sfs.Bavail)*sfs.Bsize + 1<<30 // others may free some meanwhile
	rep, err, _ := f.run(nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.MovedFiles != 0 || rep.PendingFiles != 3 || !strings.Contains(rep.Stopped, "reserve") {
		t.Fatalf("%+v", rep)
	}
	if moved := f.settled(t); len(moved) != 0 {
		t.Fatalf("moved %v", moved)
	}
}

// The scan saw a closed single-link file; by the time it moves it is hard
// linked, open, or renamed. Each is left exactly where it is.
func TestPlacementMoveRechecksEachFileByHandle(t *testing.T) {
	const rel = "done/report.pdf"
	for name, change := range map[string]func(t *testing.T, f *moveFixture) func(){
		"hard_link": func(t *testing.T, f *moveFixture) func() {
			if err := os.Link(filepath.Join(f.primary, rel), filepath.Join(f.primary, "done/alias")); err != nil {
				t.Fatal(err)
			}
			return func() {}
		},
		"open": func(t *testing.T, f *moveFixture) func() {
			fh, err := os.Open(filepath.Join(f.primary, rel))
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = fh.Close() }
		},
		"changed": func(t *testing.T, f *moveFixture) func() {
			if err := os.Rename(filepath.Join(f.primary, rel), filepath.Join(f.primary, "done/renamed.pdf")); err != nil {
				t.Fatal(err)
			}
			return func() {}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMoveFixture(t)
			deps := f.deps(nil)
			done := func() {}
			probe := deps.probe
			// The secondary branch is scanned after the primary: change the
			// primary's file then, after the scan saw it and before the move.
			deps.probe = func(path string, fd int) (string, int64, error) {
				if path == f.secondary {
					done = change(t, f)
				}
				return probe(path, fd)
			}
			rep, err, _ := f.runWith(context.Background(), deps)
			done()
			if err != nil {
				t.Fatal(err)
			}
			if !hasFinding(rep.Skipped, name, rel) || rep.MovedFiles != 2 {
				t.Fatalf("%+v", rep)
			}
			if _, err := os.Lstat(filepath.Join(f.secondary, rel)); err == nil {
				t.Fatal("it moved anyway")
			}
		})
	}
}

func TestPlacementMoveCancel(t *testing.T) {
	t.Run("mid_copy", func(t *testing.T) {
		f := newMoveFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		placementCopyHook = func() error { cancel(); return nil }
		defer func() { placementCopyHook = nil }()
		rep, err, _ := f.runWith(ctx, f.deps(nil))
		if !errors.Is(err, context.Canceled) || !strings.Contains(rep.Stopped, "cancelled") || rep.MovedFiles != 0 {
			t.Fatalf("%+v %v", rep, err)
		}
		if moved := f.settled(t); len(moved) != 0 {
			t.Fatalf("moved %v", moved)
		}
	})
	t.Run("between_files", func(t *testing.T) {
		f := newMoveFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rep, err, _ := f.runWith(ctx, f.deps(func(p string) {
			if p == "after forget" {
				cancel()
			}
		}))
		if !errors.Is(err, context.Canceled) || rep.MovedFiles != 1 || rep.PendingFiles != 2 {
			t.Fatalf("%+v %v", rep, err)
		}
		if moved := f.settled(t); len(moved) != 1 {
			t.Fatalf("moved %v", moved)
		}
	})
}

// "Rename and reuse the original name mid-copy. Preserve the replacement."
func TestPlacementMoveRenameAndReuseMidCopy(t *testing.T) {
	const rel = "done/report.pdf"
	replacement := []byte("the new report under the old name")
	reuse := func(f *moveFixture) {
		p := filepath.Join(f.primary, rel)
		if err := os.Rename(p, p+".old"); err != nil {
			panic(err)
		}
		if err := os.WriteFile(p, replacement, 0o644); err != nil {
			panic(err)
		}
	}
	check := func(t *testing.T, f *moveFixture) {
		t.Helper()
		p := filepath.Join(f.primary, rel)
		if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, replacement) {
			t.Fatalf("the replacement was not preserved: %q %v", got, err)
		}
		checkFile(t, p+".old", f.want[rel], "renamed original")
		if v, _ := f.visible(rel); v != p {
			t.Fatalf("clients see %s, not the replacement", v)
		}
	}
	t.Run("during_the_copy", func(t *testing.T) {
		f := newMoveFixture(t)
		done := false
		placementCopyHook = func() error {
			// The report is the third file in path order: once the second
			// is published, the copy running is the report's.
			if _, err := os.Lstat(filepath.Join(f.secondary, "done/disk.img")); err == nil && !done {
				done = true
				reuse(f)
			}
			return nil
		}
		defer func() { placementCopyHook = nil }()
		rep, err, _ := f.run(nil)
		if err != nil {
			t.Fatal(err)
		}
		check(t, f)
		if !hasFinding(rep.Skipped, "changed", rel) || rep.MovedFiles != 2 {
			t.Fatalf("%+v", rep)
		}
		if _, err := os.Lstat(filepath.Join(f.secondary, rel)); err == nil {
			t.Fatal("a copy was published under the reused name")
		}
	})
	t.Run("after_publication", func(t *testing.T) {
		f := newMoveFixture(t)
		hits := 0
		rep, err, _ := f.run(func(p string) {
			if p == "before retire" {
				if hits++; hits == 3 {
					reuse(f)
				}
			}
		})
		if err == nil || len(rep.Blocked) != 1 {
			t.Fatalf("%+v %v", rep, err)
		}
		check(t, f)
		// The published copy is the original, whole, and the handoff stays
		// journaled until someone decides.
		checkFile(t, filepath.Join(f.secondary, rel), f.want[rel], "published")
		rr := f.reconcile(t)
		if len(rr.blocked) != 1 {
			t.Fatalf("reconcile: %+v", rr)
		}
		check(t, f)
	})
}

func TestPlacementMoveParityKeepsRecoveryCopies(t *testing.T) {
	f := newMoveFixture(t)
	f.parity = true
	rep, err, _ := f.run(nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.MovedFiles != 3 || rep.AwaitingParityFiles != 3 || rep.ReclaimedBytes != 0 || rep.VerifiedBytes != rep.AwaitingParityBytes {
		t.Fatalf("%+v", rep)
	}
	if left := privateFiles(t, f.primary, placementRecoveryName); len(left) != 3 {
		t.Fatalf("recovery holds %v", left)
	}
	f.settled(t)
	rr := f.reconcile(t)
	if len(rr.blocked) != 0 || len(rr.awaiting) != 3 || rr.verified != 0 {
		t.Fatalf("reconcile %+v", rr)
	}
	if left := privateFiles(t, f.primary, placementRecoveryName); len(left) != 3 {
		t.Fatalf("reconciliation released a copy parity still needs: %v", left)
	}
	rep, err, _ = f.run(nil)
	if err != nil || rep.AwaitingParityFiles != 3 || rep.MovedFiles != 0 {
		t.Fatalf("second run %+v %v", rep, err)
	}
}

func TestPlacementMoveRefusedAccessTouchesNothing(t *testing.T) {
	f := newMoveFixture(t)
	deps := f.deps(nil)
	deps.access = checkOnlyAccess{check: func(context.Context, []string) (*AccessReport, error) {
		r := &AccessReport{}
		r.Processes = AccessCategory{Status: AccessInUse, Items: []AccessItem{{Kind: "process_open", PID: 42, Command: "rsync", Path: f.primary + "/done/report.pdf"}}}
		r.Samba.Status, r.Mounts.Status, r.Block.Status, r.NFS.Status = AccessClear, AccessClear, AccessClear, AccessClear
		return r, nil
	}}
	_, err, _ := f.runWith(context.Background(), deps)
	if err == nil || !strings.Contains(err.Error(), "rsync") {
		t.Fatalf("%v", err)
	}
	for _, b := range f.branches() {
		if _, err := os.Lstat(filepath.Join(b, placementPrivateName)); err == nil {
			t.Errorf("a refused run made the private area on %s", b)
		}
	}
	if _, err := os.Stat(f.journal); err == nil {
		t.Error("a refused run opened a journal")
	}
	deps.access = checkOnlyAccess{check: func(context.Context, []string) (*AccessReport, error) {
		return nil, errors.New("cannot read /proc")
	}}
	if _, err, _ := f.runWith(context.Background(), deps); err == nil || !strings.Contains(err.Error(), "cannot tell") {
		t.Fatalf("%v", err)
	}
	deps.access = checkOnlyAccess{check: func(context.Context, []string) (*AccessReport, error) {
		return &AccessReport{Exclusive: true}, nil
	}}
	if rep, err, _ := f.runWith(context.Background(), deps); err != nil || rep.MovedFiles != 3 {
		t.Fatalf("%+v %v", rep, err)
	}
}

// The private area is passed over by the scan only when it is the mover's
// own: a folder of that name someone else made blocks the plan and the mover.
func TestPlacementPrivateAreaMustBeTheMovers(t *testing.T) {
	f := newMoveFixture(t)
	if _, err, _ := f.run(nil); err != nil {
		t.Fatal(err)
	}
	v, err := scanPlacement(context.Background(), f.rule, func(path string, _ int) (string, int64, error) { return "fs:" + path, 1 << 40, nil }, map[fileKey]string{})
	if err != nil || len(v.Blockers) != 0 || v.Branches[1].Files != 3 {
		t.Fatalf("the private area showed in the scan: %+v %v", v, err)
	}
	priv := filepath.Join(f.primary, placementPrivateName)
	if err := os.Chmod(priv, 0o755); err != nil {
		t.Fatal(err)
	}
	v, _ = scanPlacement(context.Background(), f.rule, func(path string, _ int) (string, int64, error) { return "fs:" + path, 1 << 40, nil }, map[fileKey]string{})
	if !hasFinding(v.Blockers, "private_area", placementPrivateName) {
		t.Fatalf("a private area anyone can read was passed over: %+v", v.Blockers)
	}
	if _, err, _ := f.run(nil); err == nil || !strings.Contains(err.Error(), "0755") {
		t.Fatalf("the mover used a private area it did not make: %v", err)
	}
}

// Linux accepts arbitrary bytes, while JSON replaces invalid UTF-8. A name
// that cannot round-trip through the journal must stay on the source.
func TestPlacementMoveSkipsUnrecordableNames(t *testing.T) {
	f := newMoveFixture(t)
	f.parity = true
	const bad = "done/bad\xff"
	const valid = "done/bad\uFFFD"
	for _, rel := range []string{bad, valid} {
		f.write(t, rel, 20, 0640)
	}
	rep, err, _ := f.run(nil)
	if err != nil || rep.MovedFiles != 4 || len(rep.Skipped) != 1 || rep.Skipped[0].Code != "invalid_utf8" {
		t.Fatalf("move: %+v %v", rep, err)
	}
	checkFile(t, filepath.Join(f.primary, bad), f.want[bad], "unrecordable source")
	checkFile(t, filepath.Join(f.secondary, valid), f.want[valid], "valid destination")
	j := openJournal(t, f.journal)
	if len(j.Corrupt()) != 0 || j.Len() != 4 {
		t.Fatalf("journal: %d records, corrupt: %v", j.Len(), j.Corrupt())
	}
}

// After a process crash a rename can be visible but still unflushed. A path-only
// descriptor supports the same lookups but makes fsync fail deterministically.
func TestPlacementReconcileFlushesObservedRenames(t *testing.T) {
	for _, tc := range []struct {
		point string
		phase HandoffPhase
	}{
		{"after publish", PhaseCopied},
		{"after retire", PhasePublished},
	} {
		t.Run(tc.point, func(t *testing.T) {
			f := newMoveFixture(t)
			if _, _, crashed := f.run(crashAt(tc.point, 1)); crashed == nil {
				t.Fatal("never reached rename")
			}
			m := &placementMover{ruleID: "r1", journal: openJournal(t, f.journal)}
			defer m.closeSides()
			for _, dir := range f.branches() {
				side, err := openPlacementSide(dir, "", 0, 0, false)
				if err != nil {
					t.Fatal(err)
				}
				m.sides = append(m.sides, side)
			}
			fd := &m.sides[1].staging
			if tc.phase == PhasePublished {
				fd = &m.sides[0].recovery
			}
			pathOnly, err := unix.Openat(*fd, ".", unix.O_PATH|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			unix.Close(*fd)
			*fd = pathOnly
			if _, err := m.reconcile(context.Background(), true); !errors.Is(err, unix.EBADF) {
				t.Fatalf("reconciliation ignored failed directory flush: %v", err)
			}
			if left := m.journal.Unfinished(); len(left) != 1 || left[0].Phase != tc.phase {
				t.Fatalf("advanced before flush: %+v", left)
			}
			if r := f.reconcile(t); r.finished != 1 {
				t.Fatalf("retry: %+v", r)
			}
			f.checkVisible(t)
		})
	}
}

// A program the agent starts during a move, such as testparm, must not hold
// a disk's folders open.
func TestDupFolderIsNotInherited(t *testing.T) {
	fd, err := unix.Open(t.TempDir(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	twin, err := dupFolder(fd)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(twin)
	flags, err := unix.FcntlInt(uintptr(twin), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Errorf("flags %#x (%v)", flags, err)
	}
	var a, b unix.Stat_t
	if err := errors.Join(unix.Fstat(fd, &a), unix.Fstat(twin, &b)); err != nil || a.Ino != b.Ino {
		t.Errorf("another folder: %d, %d (%v)", a.Ino, b.Ino, err)
	}
}
