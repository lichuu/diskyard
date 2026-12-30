//go:build realtools

package driver

// Snapshots and local replication on a real Btrfs filesystem, in folders held
// open: test/btrfs_snapshot_times_realtools.sh makes the filesystem and names
// it in DISKYARD_BTRFS_FS.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRealBtrfsReplicationIntoAHeldFolder(t *testing.T) {
	base := os.Getenv("DISKYARD_BTRFS_FS")
	if base == "" {
		t.Fatal("DISKYARD_BTRFS_FS is not set")
	}
	ctx, h := context.Background(), NewLinux()
	h.ShareRoots = []string{base}
	btrfs := func(args ...string) {
		t.Helper()
		if _, stderr, code, err := runTool(ctx, "btrfs", args, ""); err != nil || code != 0 {
			t.Fatalf("btrfs %q: %s %v", args, stderr, err)
		}
	}
	share, target := filepath.Join(base, "docs"), filepath.Join(base, "team/backup/copy")
	btrfs("subvolume", "create", share)
	btrfs("subvolume", "create", filepath.Join(base, "team"))
	names := func(dir string) (out []string) {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return out
	}
	big := bytes.Repeat([]byte("0123456789abcdef"), 1<<18)
	replicate := func(content string) (sent string, log string, err error) {
		t.Helper()
		layFiles(t, map[string]string{filepath.Join(share, "who"): content, filepath.Join(share, "big"): content + string(big)})
		time.Sleep(1100 * time.Millisecond) // the names carry the second
		var buf bytes.Buffer
		_, err = h.RunReplication(ctx, "job", share, target, "", 2, &buf)
		here := names(filepath.Join(share, ".snapshots"))
		if len(here) != 1 {
			t.Errorf("on the share: %q\n%s", here, buf.String())
			return "", buf.String(), err
		}
		if strings.Contains(buf.String(), "/proc/") {
			t.Errorf("log:\n%s", buf.String())
		}
		return here[0], buf.String(), err
	}

	var sent []string
	for i, content := range []string{"one", "two", "three"} {
		name, log, err := replicate(content)
		if err != nil {
			t.Fatalf("%v\n%s", err, log)
		}
		if want := []string{"initial full stream", "incremental", "incremental"}[i]; !strings.Contains(log, want) {
			t.Errorf("run %d: want %s:\n%s", i+1, want, log)
		}
		if who, err := os.ReadFile(filepath.Join(target, name, "who")); string(who) != content {
			t.Errorf("the copy holds %q, %v", who, err)
		}
		sent = append(sent, name)
	}
	if got := names(target); !slices.Equal(got, sent[1:]) {
		t.Errorf("the copy holds %q, want %q", got, sent[1:])
	}

	// A link among the snapshots is no snapshot, wherever it leads.
	snaps := filepath.Join(share, ".snapshots")
	if err := os.Symlink(filepath.Join(target, sent[2]), filepath.Join(snaps, "link")); err != nil {
		t.Fatal(err)
	}
	if err := h.DeleteSnapshot(ctx, "docs", share, "link"); err == nil {
		t.Error("a link was deleted as a snapshot")
	}
	if got := names(target); !slices.Equal(got, sent[1:]) {
		t.Errorf("deleting the link changed the copy: %q", got)
	}
	if err := os.Remove(filepath.Join(snaps, "link")); err != nil {
		t.Fatal(err)
	}

	// Nor is anything made where a link or a folder has the name already.
	inside := filepath.Join(base, "inside")
	if err := errors.Join(os.Mkdir(inside, 0o755), os.Mkdir(filepath.Join(snaps, "folder"), 0o755), os.Symlink(inside, filepath.Join(snaps, "link"))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"folder", "link"} {
		if _, err := h.CreateSnapshot(ctx, "docs", share, name); !errors.Is(err, os.ErrExist) {
			t.Errorf("a snapshot named like a %s: %v", name, err)
		}
		if got := names(filepath.Join(snaps, name)); len(got) != 0 {
			t.Errorf("made in the %s: %q", name, got)
		}
	}
	if err := h.DeleteSnapshot(ctx, "docs", share, "folder"); !errors.Is(err, errNotSubvolume) {
		t.Errorf("a folder was deleted as a snapshot: %v", err)
	}
	if err := errors.Join(os.Remove(filepath.Join(snaps, "folder")), os.Remove(filepath.Join(snaps, "link"))); err != nil {
		t.Fatal(err)
	}
	if _, err := h.CreateSnapshot(ctx, "inside", inside, "s1"); !errors.Is(err, errNotSubvolume) {
		t.Errorf("a snapshot of a plain folder: %v", err)
	}
	if _, err := h.CreateSnapshot(ctx, "docs", share, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snaps, "s1/new"), nil, 0o644); !errors.Is(err, unix.EROFS) {
		t.Errorf("writing into a snapshot: %v", err)
	}
	if err := h.DeleteSnapshot(ctx, "docs", share, "s1"); err != nil {
		t.Fatal(err)
	}

	// The folder above the target makes way for a link while the stream is on
	// its way: the rest still arrives where the stream began.
	victim := filepath.Join(base, "victim")
	if err := os.MkdirAll(filepath.Join(victim, "copy"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin, backup := t.TempDir(), filepath.Dir(target)
	script := `#!/bin/sh
[ "$1" = receive ] || exec ` + findTool("btrfs") + ` "$@"
{ head -c 100000; sleep 1; mv ` + backup + ` ` + backup + `.held; ln -s ` + victim + ` ` + backup + `; cat; } | ` + findTool("btrfs") + ` "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "btrfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := toolDirs
	toolDirs = append([]string{bin}, toolDirs...)
	defer func() { toolDirs = saved }()
	name, log, err := replicate("four")
	if err != nil {
		t.Errorf("%v\n%s", err, log)
	}
	if got := names(filepath.Join(victim, "copy")); len(got) != 0 {
		t.Errorf("received elsewhere: %q", got)
	}
	held := filepath.Join(backup+".held", "copy")
	if who, err := os.ReadFile(filepath.Join(held, name, "who")); string(who) != "four" {
		t.Errorf("the copy holds %q, %v", who, err)
	}
	if got := names(held); !slices.Equal(got, []string{sent[2], name}) {
		t.Errorf("the copy holds %q", got)
	}
}

// A share's subvolume and its quota, made while the folder above it makes way
// for a link to another folder of the same filesystem.
func TestRealBtrfsEnsureSubvolumeInAHeldFolder(t *testing.T) {
	fs := os.Getenv("DISKYARD_BTRFS_FS")
	if fs == "" {
		t.Fatal("DISKYARD_BTRFS_FS is not set")
	}
	ctx, base := context.Background(), filepath.Join(fs, "ensure")
	path, victim := filepath.Join(base, "team/new"), filepath.Join(base, "victim")
	mustOK(t, os.MkdirAll(victim, 0o755))
	limit := func(dir string) string {
		t.Helper()
		out, stderr, code, err := runTool(ctx, "btrfs", []string{"qgroup", "show", "-r", "-f", "--raw", dir}, "")
		if err != nil || code != 0 {
			t.Fatalf("qgroup show %s: %s %v", dir, stderr, err)
		}
		return out
	}
	ensure := func(quota int) {
		t.Helper()
		if err := NewLinux().EnsureShareDataset(ctx, []string{base}, path, "btrfs", quota); err != nil {
			t.Fatal(err)
		}
	}
	ensure(2)
	if out := limit(path); !strings.Contains(out, "2147483648") {
		t.Errorf("no limit of 2 GiB:\n%s", out)
	}
	ensure(0)
	if out := limit(path); strings.Contains(out, "2147483648") {
		t.Errorf("the limit is still there:\n%s", out)
	}
	mustOK(t, os.Mkdir(filepath.Join(base, "team/plain"), 0o755))
	if err := NewLinux().EnsureShareDataset(ctx, []string{base}, filepath.Join(base, "team/plain"), "btrfs", 1); err == nil || !strings.Contains(err.Error(), "is not a Btrfs subvolume") {
		t.Errorf("a plain folder: %v", err)
	}

	path = filepath.Join(base, "team/second")
	real, team := findTool("btrfs"), filepath.Join(base, "team")
	saved := toolDirs
	defer func() { toolDirs = saved }()
	fakeTools(t, map[string]string{"btrfs": `if [ "$1 $2" = "subvolume create" ]; then mv ` + team + ` ` + team + `.held; ln -s ` + victim + ` ` + team + `; fi
exec ` + real + ` "$@"
`})
	ensure(3)
	toolDirs = saved
	if left := entries(t, victim); len(left) != 0 {
		t.Errorf("made in the other folder: %q", left)
	}
	if out := limit(team + ".held/second"); !strings.Contains(out, "3221225472") {
		t.Errorf("no limit of 3 GiB:\n%s", out)
	}
}
