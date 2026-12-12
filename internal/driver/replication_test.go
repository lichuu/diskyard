package driver

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// fakeZFSScript stands in for zfs. It keeps each dataset's snapshots in a
// file beside itself, one "name guid" line per snapshot, oldest first, and
// follows the rules replication depends on: a full stream is refused by a
// dataset that exists, an incremental one by a dataset whose newest snapshot
// is not the one the stream starts from.
const fakeZFSScript = `#!/bin/sh
S=$(dirname "$0")/state
file() { echo "$S/$(echo "$1" | tr / _)"; }
cmd=$1; shift
case "$cmd" in
list)
  case "$*" in
  *"-t snapshot"*)
    for ds; do :; done
    [ -f "$(file "$ds")" ] || { echo "cannot open '$ds': dataset does not exist" >&2; exit 1; }
    case "$*" in
    *name,guid*) awk -v d="$ds" '{ print d "@" $1 "\t" $2 }' "$(file "$ds")" ;;
    *) awk -v d="$ds" '{ print d "@" $1 }' "$(file "$ds")" ;;
    esac ;;
  *) cat "$S/mounts" ;;
  esac ;;
snapshot)
  ds=${1%@*}; snap=${1#*@}
  grep -q "^$snap " "$(file "$ds")" && { echo "cannot create snapshot '$1': dataset already exists" >&2; exit 1; }
  n=$(cat "$S/guid"); echo $((n + 1)) > "$S/guid"
  echo "$snap $n" >> "$(file "$ds")" ;;
send)
  base=-
  [ "$1" = -i ] && { base=${2#*@}; shift 2; }
  ds=${1%@*}; snap=${1#*@}
  line=$(grep "^$snap " "$(file "$ds")") || { echo "cannot open '$1': dataset does not exist" >&2; exit 1; }
  [ "$base" = - ] || grep -q "^$base " "$(file "$ds")" || { echo "cannot open '$ds@$base': dataset does not exist" >&2; exit 1; }
  echo "$line $base" ;;
receive)
  [ "$1" = -F ] && shift
  read -r snap guid base
  [ -e "$S/refuse-receive" ] && { echo "cannot receive: out of space" >&2; exit 1; }
  [ -e "$S/lose-receive" ] && exit 0
  t=$(file "$1")
  if [ "$base" = - ]; then
    [ -e "$t" ] && { echo "cannot receive new filesystem stream: destination '$1' exists" >&2; exit 1; }
  else
    [ "$(tail -n 1 "$t" 2>/dev/null | cut -d' ' -f1)" = "$base" ] || { echo "cannot receive incremental stream: most recent snapshot of $1 does not match incremental source" >&2; exit 1; }
  fi
  echo "$snap $guid" >> "$t" ;;
destroy)
  ds=${1%@*}; snap=${1#*@}; t=$(file "$ds")
  grep -q "^$snap " "$t" || { echo "could not find any snapshots to destroy; check snapshot names." >&2; exit 1; }
  grep -v "^$snap " "$t" > "$t.new"; mv "$t.new" "$t" ;;
*) echo "fake zfs: unexpected command $cmd" >&2; exit 2 ;;
esac
`

type fakeZFS struct {
	t     *testing.T
	state string
}

// newFakeZFS makes the driver find the fake zfs and nothing else, with one
// dataset mounted at mountpoint.
func newFakeZFS(t *testing.T, dataset, mountpoint string) *fakeZFS {
	t.Helper()
	dir := t.TempDir()
	z := &fakeZFS{t: t, state: filepath.Join(dir, "state")}
	if err := os.Mkdir(z.state, 0o755); err != nil {
		t.Fatal(err)
	}
	z.write("mounts", dataset+"\t"+mountpoint+"\n")
	z.write("guid", "1000\n")
	z.write(strings.ReplaceAll(dataset, "/", "_"), "")
	if err := os.WriteFile(filepath.Join(dir, "zfs"), []byte(fakeZFSScript), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := toolDirs
	toolDirs = []string{dir}
	t.Cleanup(func() { toolDirs = saved })
	return z
}

func (z *fakeZFS) write(name, content string) {
	z.t.Helper()
	if err := os.WriteFile(filepath.Join(z.state, name), []byte(content), 0o644); err != nil {
		z.t.Fatal(err)
	}
}

func (z *fakeZFS) remove(name string) {
	z.t.Helper()
	if err := os.Remove(filepath.Join(z.state, name)); err != nil {
		z.t.Fatal(err)
	}
}

// snaps lists a dataset's snapshot names, oldest first.
func (z *fakeZFS) snaps(dataset string) []string {
	z.t.Helper()
	raw, err := os.ReadFile(filepath.Join(z.state, strings.ReplaceAll(dataset, "/", "_")))
	if err != nil {
		return nil
	}
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if name, _, ok := strings.Cut(line, " "); ok {
			names = append(names, name)
		}
	}
	return names
}

// snapshot takes a snapshot the way anything other than replication would.
func (z *fakeZFS) snapshot(dataset, name string) {
	z.t.Helper()
	if _, stderr, code, err := runTool(context.Background(), "zfs", []string{"snapshot", dataset + "@" + name}, ""); err != nil || code != 0 {
		z.t.Fatalf("zfs snapshot %s@%s: %s %v", dataset, name, stderr, err)
	}
}

func replSnaps(names []string) []string {
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, "repl-") {
			out = append(out, n)
		}
	}
	return out
}

func without(names []string, drop func(string) bool) []string {
	var out []string
	for _, n := range names {
		if !drop(n) {
			out = append(out, n)
		}
	}
	return out
}

// nextSecond waits for the clock to reach a new second: a snapshot's name
// carries the time to the second.
func nextSecond() {
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 10*time.Millisecond)))
}

const (
	replSource = "tank/docs"
	replPath   = "/mnt/tank/docs"
)

func replicate(t *testing.T, jobID, target string) (string, error) {
	t.Helper()
	nextSecond()
	return runReplicationForJob(NewLinux(), jobID, replPath, target)
}

func mustReplicate(t *testing.T, jobID, target string, wantIncremental bool) {
	t.Helper()
	sum, err := replicate(t, jobID, target)
	if err != nil {
		t.Fatalf("replication to %s failed: %v", target, err)
	}
	if got := strings.Contains(sum, "incrementally"); got != wantIncremental {
		t.Fatalf("replication to %s: incremental = %v, want %v (%s)", target, got, wantIncremental, sum)
	}
}

// Incremental replication needs one snapshot: the newest that both sides
// have. After every run that is all a job leaves behind of its own, and it
// touches nothing that is not its own.
func TestReplicationKeepsOnlyTheSnapshotTheNextRunNeeds(t *testing.T) {
	z := newFakeZFS(t, replSource, replPath)
	// Not this job's: taken by hand, by a snapshot job, by another
	// replication job, and by a version that did not name the job.
	others := []string{"by-hand", "auto-3f9a1c2b4d5e6f70-20261201-020000", "repl-0123456789abcdef-20261201-030000", "repl-20261201-040000"}
	for _, name := range others {
		z.snapshot(replSource, name)
	}

	for run := 1; run <= 4; run++ {
		mustReplicate(t, "aaaa000011112222", "tank/copy", run > 1)
		src := without(z.snaps(replSource), func(n string) bool { return slices.Contains(others, n) })
		dst := z.snaps("tank/copy")
		if len(src) != 1 || len(dst) != 1 || src[0] != dst[0] {
			t.Fatalf("after run %d each side should hold the one snapshot both have\n source: %v\n copy:   %v", run, src, dst)
		}
		if !domain.SnapNameRe.MatchString(src[0]) || !strings.HasPrefix(src[0], "repl-aaaa000011112222-") {
			t.Fatalf("after run %d the snapshot is not named after the job: %q", run, src[0])
		}
		if kept := without(z.snaps(replSource), func(n string) bool { return n == src[0] }); strings.Join(kept, " ") != strings.Join(others, " ") {
			t.Fatalf("after run %d snapshots that are not this job's changed\n have: %v\n want: %v", run, kept, others)
		}
	}
}

// A run that fails must leave the snapshot both sides share, so that the
// next run is still incremental. What the failed run left behind goes once a
// later run has succeeded.
func TestAFailedReplicationKeepsTheSnapshotBothSidesShare(t *testing.T) {
	z := newFakeZFS(t, replSource, replPath)
	mustReplicate(t, "aaaa000011112222", "tank/copy", false)
	common := z.snaps("tank/copy")

	z.write("refuse-receive", "")
	for range 2 {
		if sum, err := replicate(t, "aaaa000011112222", "tank/copy"); err == nil {
			t.Fatalf("expected the run to fail while the copy refuses the stream, got %q", sum)
		}
		if src, dst := z.snaps(replSource), z.snaps("tank/copy"); !slices.Contains(src, common[0]) || strings.Join(dst, " ") != common[0] {
			t.Fatalf("a failed run lost the snapshot both sides share (%s)\n source: %v\n copy:   %v", common[0], src, dst)
		}
	}
	z.remove("refuse-receive")

	mustReplicate(t, "aaaa000011112222", "tank/copy", true)
	if src, dst := z.snaps(replSource), z.snaps("tank/copy"); len(src) != 1 || len(dst) != 1 || src[0] != dst[0] || src[0] == common[0] {
		t.Fatalf("after the run that worked each side should hold the one new snapshot both have\n source: %v\n copy:   %v", src, dst)
	}
}

// zfs receive can report success for a stream that never became a snapshot
// on the copy (a full pipe to a remote shell that drops it, say). The
// snapshot the next run would start from is only removed once the newer one
// is seen on the copy.
func TestReplicationKeepsTheBaseUntilTheNewSnapshotIsOnTheCopy(t *testing.T) {
	z := newFakeZFS(t, replSource, replPath)
	mustReplicate(t, "aaaa000011112222", "tank/copy", false)
	common := z.snaps("tank/copy")

	z.write("lose-receive", "")
	_, _ = replicate(t, "aaaa000011112222", "tank/copy")
	if src, dst := z.snaps(replSource), z.snaps("tank/copy"); !slices.Contains(src, common[0]) || strings.Join(dst, " ") != common[0] {
		t.Fatalf("the snapshot both sides share (%s) was removed though the newer one never arrived\n source: %v\n copy:   %v", common[0], src, dst)
	}
	z.remove("lose-receive")

	mustReplicate(t, "aaaa000011112222", "tank/copy", true)
	if src, dst := z.snaps(replSource), z.snaps("tank/copy"); len(src) != 1 || len(dst) != 1 || src[0] != dst[0] {
		t.Fatalf("after the run that worked each side should hold the one snapshot both have\n source: %v\n copy:   %v", src, dst)
	}
}

// Two replication jobs on one dataset each keep their own snapshot and never
// remove the other's, also when they run within the same second.
func TestTwoReplicationJobsOnOneDatasetLeaveEachOtherAlone(t *testing.T) {
	z := newFakeZFS(t, replSource, replPath)
	h := NewLinux()
	for run := 1; run <= 3; run++ {
		nextSecond()
		for _, job := range []struct{ id, target string }{{"aaaa000011112222", "tank/copy-a"}, {"bbbb000011112222", "tank/copy-b"}} {
			sum, err := runReplicationForJob(h, job.id, replPath, job.target)
			if err != nil {
				t.Fatalf("run %d to %s failed: %v", run, job.target, err)
			}
			if got := strings.Contains(sum, "incrementally"); got != (run > 1) {
				t.Fatalf("run %d to %s: incremental = %v (%s)", run, job.target, got, sum)
			}
		}
		a, b, src := z.snaps("tank/copy-a"), z.snaps("tank/copy-b"), replSnaps(z.snaps(replSource))
		if len(a) != 1 || len(b) != 1 || len(src) != 2 || !slices.Contains(src, a[0]) || !slices.Contains(src, b[0]) || a[0] == b[0] {
			t.Fatalf("after run %d the source should hold one snapshot for each job, each copy its own\n source: %v\n copy a: %v\n copy b: %v", run, src, a, b)
		}
	}
}

// runReplicationForJob is the call under test.
func runReplicationForJob(h *LinuxHost, jobID, sharePath, target string) (string, error) {
	return h.RunReplication(context.Background(), jobID, sharePath, target, "", nil)
}
