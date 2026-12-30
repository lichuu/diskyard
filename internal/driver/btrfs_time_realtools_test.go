//go:build realtools

package driver

// The creation times and order the kernel gives for real snapshots, against
// `btrfs subvolume show`. test/btrfs_snapshot_times_realtools.sh makes the
// filesystem on a named spare disk of the test VM and wipes it again.
//
//	DISKYARD_BTRFS_SNAPS=/mnt/dysnaps        a share with .snapshots, on Btrfs
//	DISKYARD_BTRFS_SNAPS_POOL=/mnt/dypool    the same share through mergerfs

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestRealBtrfsSnapshotTimes(t *testing.T) {
	for _, tc := range []struct {
		env    string
		kernel bool
	}{{"DISKYARD_BTRFS_SNAPS", true}, {"DISKYARD_BTRFS_SNAPS_POOL", false}} {
		share := os.Getenv(tc.env)
		if share == "" {
			t.Fatalf("%s is not set", tc.env)
		}
		ctx, h := context.Background(), NewLinux()
		snapDir := filepath.Join(share, ".snapshots")
		start := time.Now()
		got, err := h.ListSnapshots(ctx, "photos", share)
		took := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		gotOldest := listLocalBtrfsSnapshots(ctx, heldForTest(t, snapDir))

		saved := readBtrfsCreationTime
		readBtrfsCreationTime = func(string) (time.Time, bool) { return time.Time{}, false }
		start = time.Now()
		want, err := h.ListSnapshots(ctx, "photos", share)
		tookCommand := time.Since(start)
		wantOldest := listLocalBtrfsSnapshots(ctx, heldForTest(t, snapDir))
		readBtrfsCreationTime = saved
		if err != nil {
			t.Fatal(err)
		}
		if len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: newest first\n got %+v\nwant %+v", share, got, want)
		}
		if !reflect.DeepEqual(gotOldest, wantOldest) {
			t.Errorf("%s: oldest first\n got %q\nwant %q", share, gotOldest, wantOldest)
		}
		seconds := map[string]int{}
		answered := 0
		for _, s := range want {
			seconds[s.CreatedAt]++
			if _, ok := saved(filepath.Join(snapDir, s.Name)); ok {
				answered++
			}
		}
		if len(seconds) == len(want) {
			t.Errorf("%s: no two snapshots share a second, so ties were not tested", share)
		}
		if _, ok := saved(filepath.Join(snapDir, "plain")); ok {
			t.Errorf("%s: a plain folder was given a creation time", share)
		}
		// One entry in .snapshots is a plain folder.
		if tc.kernel && answered != len(want)-1 || !tc.kernel && answered != 0 {
			t.Errorf("%s: the kernel answered for %d of %d", share, answered, len(want))
		}
		t.Logf("%s: %d entries, %d different seconds, kernel answered %d; %v, with the command only %v",
			share, len(want), len(seconds), answered, took, tookCommand)
	}
}
