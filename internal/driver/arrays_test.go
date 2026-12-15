package driver

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestParseSnapRAIDConf(t *testing.T) {
	t.Parallel()

	confText := `
# SnapRAID multi-parity configuration
parity /mnt/parity1/snapraid.parity
2-parity "/mnt/parity 2/snapraid.2-parity"
3-parity '/mnt/parity 3/snapraid.3-parity'
4-parity /mnt/p4a/snapraid.4-parity,/mnt/p4b/snapraid.4-parity
5-parity /mnt/p5/snapraid.5-parity
6-parity /mnt/p6/snapraid.6-parity
z-parity /mnt/pz/snapraid.z-parity

content /var/snapraid/snapraid.content
content "/mnt/disk 1/snapraid.content"
content /mnt/disk2/snapraid.content

data d1 "/mnt/disk 1/"
data d2 /mnt/disk 2/
disk d3 /mnt/disk3/

exclude *.unrecoverable
exclude /tmp/
`

	got := parseSnapRAIDConf(confText)

	if len(got.Parity) != 7 {
		t.Fatalf("expected 7 parity entries, got %d: %+v", len(got.Parity), got.Parity)
	}
	wantParity := []snapRAIDDisk{
		{Name: "parity", Path: "/mnt/parity1/snapraid.parity"},
		{Name: "2-parity", Path: "/mnt/parity 2/snapraid.2-parity"},
		{Name: "3-parity", Path: "/mnt/parity 3/snapraid.3-parity"},
		{Name: "4-parity", Path: "/mnt/p4a/snapraid.4-parity,/mnt/p4b/snapraid.4-parity"},
		{Name: "5-parity", Path: "/mnt/p5/snapraid.5-parity"},
		{Name: "6-parity", Path: "/mnt/p6/snapraid.6-parity"},
		{Name: "z-parity", Path: "/mnt/pz/snapraid.z-parity"},
	}
	for i, w := range wantParity {
		if got.Parity[i] != w {
			t.Errorf("parity[%d] = %+v, want %+v", i, got.Parity[i], w)
		}
	}

	if len(got.Data) != 3 {
		t.Fatalf("expected 3 data entries, got %d: %+v", len(got.Data), got.Data)
	}
	wantData := []snapRAIDDisk{
		{Name: "d1", Path: "/mnt/disk 1"},
		{Name: "d2", Path: "/mnt/disk 2"},
		{Name: "d3", Path: "/mnt/disk3"},
	}
	for i, w := range wantData {
		if got.Data[i] != w {
			t.Errorf("data[%d] = %+v, want %+v", i, got.Data[i], w)
		}
	}

	if len(got.Content) != 3 {
		t.Fatalf("expected 3 content entries, got %d: %+v", len(got.Content), got.Content)
	}
	if got.Content[1] != "/mnt/disk 1/snapraid.content" {
		t.Errorf("content[1] = %q, want %q", got.Content[1], "/mnt/disk 1/snapraid.content")
	}
}

func TestParseSnapRAIDConf2ParityAndSplitPaths(t *testing.T) {
	t.Parallel()

	confText := `
parity /mnt/p1a/snapraid.parity, /mnt/p1b/snapraid.parity
2-PARITY "/mnt/parity 2a/snapraid.2-parity", "/mnt/parity 2b/snapraid.2-parity"
3-parity "/mnt/parity 3a/snapraid.3-parity,/mnt/parity 3b/snapraid.3-parity"
content /var/snapraid/a,b.content
data d1 /mnt/disk,1/
`

	got := parseSnapRAIDConf(confText)
	wantParity := []snapRAIDDisk{
		{Name: "parity", Path: "/mnt/p1a/snapraid.parity,/mnt/p1b/snapraid.parity"},
		{Name: "2-parity", Path: "/mnt/parity 2a/snapraid.2-parity,/mnt/parity 2b/snapraid.2-parity"},
		{Name: "3-parity", Path: "/mnt/parity 3a/snapraid.3-parity,/mnt/parity 3b/snapraid.3-parity"},
	}
	if len(got.Parity) != len(wantParity) {
		t.Fatalf("expected %d parity entries, got %d: %+v", len(wantParity), len(got.Parity), got.Parity)
	}
	for i, w := range wantParity {
		if got.Parity[i] != w {
			t.Errorf("parity[%d] = %+v, want %+v", i, got.Parity[i], w)
		}
	}
	if len(got.Content) != 1 || got.Content[0] != "/var/snapraid/a,b.content" {
		t.Errorf("content = %+v, want [/var/snapraid/a,b.content]", got.Content)
	}
	if len(got.Data) != 1 || got.Data[0].Path != "/mnt/disk,1" {
		t.Errorf("data = %+v, want [{Name:d1 Path:/mnt/disk,1}]", got.Data)
	}
}

func TestParseSnapRAIDStatus(t *testing.T) {
	t.Parallel()

	t.Run("healthy array with No error detected is online", func(t *testing.T) {
		out := `Self test...
Loading state from /var/snapraid/snapraid.content...
Using 12 MiB of memory for the file-system.
SnapRAID status report:

   Files Fragmented Excess  Wasted  Used    Free  Use Name
            Files  Fragments  GB      GB      GB
     121       0       0       -       0       2  11% d1
     200       1       2     0.1      10      90  10% d2
 --------------------------------------------------------------------------
     321       1       2     0.1      10      92  10%

The oldest block was scrubbed 5 days ago, the median 3, the newest 0.

No sync is in progress.
The 12% of the array is not scrubbed.
No file has a zero sub-second timestamp.
No rehash is in progress or needed.
No error detected.
`
		st := parseSnapRAIDStatus(out, 0)
		if st.State != "online" {
			t.Fatalf("state = %q, want online (problems: %v)", st.State, st.Problems)
		}
		if len(st.Problems) != 0 {
			t.Fatalf("expected no problems, got %v", st.Problems)
		}
		if st.OldestScrubDays != 5 {
			t.Errorf("OldestScrubDays = %d, want 5", st.OldestScrubDays)
		}
		if st.UnscrubbedPct != 12 {
			t.Errorf("UnscrubbedPct = %d, want 12", st.UnscrubbedPct)
		}
		if !strings.Contains(st.LastScrub, "oldest block was scrubbed 5 days ago") {
			t.Errorf("unexpected LastScrub: %q", st.LastScrub)
		}
	})

	t.Run("degraded sync in progress and unsynced blocks", func(t *testing.T) {
		out := `SnapRAID status report:
The 100% of the array is not scrubbed.
You have a sync in progress at 42%.
There are 18 unsynced blocks.
No error detected.
`
		st := parseSnapRAIDStatus(out, 0)
		if st.State != "degraded" {
			t.Fatalf("state = %q, want degraded", st.State)
		}
		if !st.SyncInProgress {
			t.Error("expected SyncInProgress = true")
		}
		if st.UnsyncedBlocks != 18 {
			t.Errorf("UnsyncedBlocks = %d, want 18", st.UnsyncedBlocks)
		}
		if st.UnscrubbedPct != 100 {
			t.Errorf("UnscrubbedPct = %d, want 100", st.UnscrubbedPct)
		}
		if len(st.Problems) != 1 || st.Problems[0] != domain.SnapRAIDOutOfDate {
			t.Errorf("one thing to do, got %v", st.Problems)
		}
	})

	t.Run("faulted array with DANGER errors", func(t *testing.T) {
		out := `SnapRAID status report:
The oldest block was scrubbed 14 days ago, the median 7, the newest 1.
No sync is in progress.
DANGER! In the array there are 3 errors!
They are from block 1024 to 1026, specifically at blocks: 1024 1025 1026
`
		st := parseSnapRAIDStatus(out, 1)
		if st.State != "faulted" {
			t.Fatalf("state = %q, want faulted", st.State)
		}
		if st.ErrorCount != 3 {
			t.Errorf("ErrorCount = %d, want 3", st.ErrorCount)
		}
		if len(st.Problems) == 0 || !strings.Contains(st.Problems[0], "DANGER!") {
			t.Errorf("expected DANGER problem, got %v", st.Problems)
		}
	})

	t.Run("a running sync holding the lock is not a reading", func(t *testing.T) {
		busy := "Self test...\nThe lock file '/var/snapraid/snapraid.content.lock' is already in use!\nSnapRAID is already in use!\n"
		if !snapRAIDBusy(busy, 1) {
			t.Fatal("not recognised as busy")
		}
		if snapRAIDBusy("Self test...\nDANGER! In the array there are 3 errors!\n", 1) || snapRAIDBusy("No error detected.\n", 0) {
			t.Fatal("a real reading was taken for busy")
		}
	})

	t.Run("nonzero exit code without explicit error message degrades pool", func(t *testing.T) {
		st := parseSnapRAIDStatus("Self test...\n", 1)
		if st.State != "degraded" {
			t.Fatalf("state = %q, want degraded", st.State)
		}
		if len(st.Problems) == 0 {
			t.Fatal("expected problem on nonzero exit code")
		}
	})
}

func TestParseAndEvaluateSnapRAIDDiff(t *testing.T) {
	t.Parallel()

	t.Run("clean diff permits syncing replacement identities", func(t *testing.T) {
		out := `Loading state from /var/snapraid/snapraid.content...
Comparing...

     120 equal
       0 added
       0 removed
       0 updated
       0 moved
       0 copied
       0 restored
No differences
`
		diff := parseSnapRAIDDiff(out, 0)
		if !diff.Complete || !diff.NoDifferences || diff.Equal != 120 {
			t.Fatalf("unexpected diff: %+v", diff)
		}
		err := evaluateSnapRAIDDiff(diff, DefaultSnapRAIDMaxDeleted)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("safe changes within delete threshold pass", func(t *testing.T) {
		out := `Comparing...
add films/new.mkv
remove films/old.mkv
     500 equal
       4 added
      12 removed
       2 updated
       1 moved
       0 copied
       0 restored
There are differences!
`
		diff := parseSnapRAIDDiff(out, 2)
		if !diff.Complete || !diff.Differences || diff.Removed != 12 || diff.Added != 4 {
			t.Fatalf("unexpected diff: %+v", diff)
		}
		err := evaluateSnapRAIDDiff(diff, 100)
		if err != nil {
			t.Fatalf("expected pass, got error: %v", err)
		}
	})

	t.Run("deleted files exceeding threshold refuse sync", func(t *testing.T) {
		out := `Comparing...
     100 equal
       0 added
     101 removed
       0 updated
       0 moved
       0 copied
       0 restored
There are differences!
`
		diff := parseSnapRAIDDiff(out, 2)
		err := evaluateSnapRAIDDiff(diff, 100)
		if err == nil {
			t.Fatal("expected refusal error when removed > threshold")
		}
		if !strings.Contains(err.Error(), "101 deleted files exceed safety threshold of 100") {
			t.Errorf("unexpected error message: %v", err)
		}
	})

	t.Run("all files missing warning refuses sync", func(t *testing.T) {
		out := `Comparing...
WARNING! All the files previously present in disk 'd1' at dir '/mnt/disk1/'
are now missing or have been rewritten!
       0 equal
       0 added
      25 removed
       0 updated
       0 moved
       0 copied
       0 restored
There are differences!
`
		diff := parseSnapRAIDDiff(out, 2)
		if !diff.AllMissing {
			t.Fatal("expected AllMissing=true")
		}
		err := evaluateSnapRAIDDiff(diff, 100)
		if err == nil {
			t.Fatalf("expected refusal when AllMissing, got err=%v", err)
		}
	})

	t.Run("spoofed filename cannot override final summary", func(t *testing.T) {
		out := `Comparing...
remove     0 removed
     100 equal
       0 added
     250 removed
       0 updated
       0 moved
       0 copied
       0 restored
There are differences!
`
		diff := parseSnapRAIDDiff(out, 2)
		if diff.Removed != 250 {
			t.Fatalf("Removed = %d, want 250", diff.Removed)
		}
		if err := evaluateSnapRAIDDiff(diff, 100); err == nil {
			t.Fatal("expected refusal for 250 removed files")
		}
	})

	t.Run("incomplete diff refuses sync", func(t *testing.T) {
		diff := parseSnapRAIDDiff("Loading state...\n", 2)
		if diff.Complete {
			t.Fatal("expected Complete=false")
		}
		if err := evaluateSnapRAIDDiff(diff, 100); err == nil {
			t.Fatal("expected error for incomplete diff")
		}
	})

	t.Run("single-line all files missing warning refuses sync", func(t *testing.T) {
		out := `Comparing...
WARNING! All the files previously present in disk 'd1' at dir '/mnt/disk1/' are now missing or have been rewritten!
       0 equal
       0 added
      10 removed
       0 updated
       0 moved
       0 copied
       0 restored
There are differences!
`
		diff := parseSnapRAIDDiff(out, 2)
		if !diff.AllMissing {
			t.Fatal("expected AllMissing=true for single-line warning")
		}
		err := evaluateSnapRAIDDiff(diff, 100)
		if err == nil {
			t.Fatalf("expected refusal when AllMissing, got err=%v", err)
		}
	})

	t.Run("removed equal to threshold is allowed and unexpected exit code refuses", func(t *testing.T) {
		out := `Comparing...
     500 equal
       0 added
     100 removed
       0 updated
       0 moved
       0 copied
       0 restored
There are differences!
`
		diff := parseSnapRAIDDiff(out, 2)
		err := evaluateSnapRAIDDiff(diff, 100)
		if err != nil {
			t.Fatalf("expected boundary removed==maxDeleted to allow sync, got err=%v", err)
		}

		errDiff := parseSnapRAIDDiff(out, 1)
		err = evaluateSnapRAIDDiff(errDiff, 100)
		if err == nil {
			t.Fatalf("expected exit code 1 to refuse sync, got err=%v", err)
		}
	})
}

func TestSnapRAIDSyncGuardAndMissingDisks(t *testing.T) {
	t.Parallel()

	t.Run("nonexistent parity and data disks with snapraid absent", func(t *testing.T) {
		base := t.TempDir()
		missingParity := filepath.Join(base, "no-parity", "snapraid.parity")
		missingData1 := filepath.Join(base, "no-disk1")
		missingData2 := filepath.Join(base, "no-disk2")

		confText := "parity " + missingParity + "\ndata d1 " + missingData1 + "\ndata d2 " + missingData2 + "\n"
		conf := parseSnapRAIDConf(confText)

		pool, problems, ok := inspectSnapRAIDPool(context.Background(), conf, snapRAIDEnv{
			stat:    os.Stat,
			hasTool: false,
		})
		if !ok {
			t.Fatal("expected pool to be reported")
		}
		if pool.State != "degraded" {
			t.Errorf("pool.State = %q, want degraded", pool.State)
		}
		if pool.CanSync {
			t.Error("expected CanSync = false when disks and snapraid binary are missing")
		}
		if pool.CanScrub {
			t.Error("expected CanScrub = false when snapraid binary is absent")
		}
		for _, m := range pool.Members {
			if m.State != "faulted" {
				t.Errorf("member %s state = %q, want faulted", m.Name, m.State)
			}
		}
		joined := strings.Join(problems, "\n")
		if !strings.Contains(joined, "snapraid is not installed") {
			t.Errorf("expected 'snapraid is not installed' problem, got: %v", problems)
		}
		if !strings.Contains(joined, "parity") || !strings.Contains(joined, "data disk d1") {
			t.Errorf("expected missing parity and data disk problems, got: %v", problems)
		}

		// Preflight must refuse both when snapraid is missing and when disks are missing.
		confPath := filepath.Join(base, "snapraid.conf")
		if err := os.WriteFile(confPath, []byte(confText), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := preflightSnapRAIDSync(confPath, false, nil); err == nil || !strings.Contains(err.Error(), "not installed") {
			t.Errorf("expected refusal when snapraid not installed, got: %v", err)
		}
		if err := preflightSnapRAIDSync(confPath, true, nil); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Errorf("expected refusal when disks missing, got: %v", err)
		}
	})

	t.Run("empty data mountpoint refuses sync before diff runs", func(t *testing.T) {
		base := t.TempDir()
		parityDir := filepath.Join(base, "parity1")
		dataDir := filepath.Join(base, "disk1")
		if err := os.MkdirAll(parityDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatal(err)
		}
		confPath := filepath.Join(base, "snapraid.conf")
		confText := "parity " + filepath.Join(parityDir, "snapraid.parity") + "\ndata d1 " + dataDir + "\n"
		if err := os.WriteFile(confPath, []byte(confText), 0o644); err != nil {
			t.Fatal(err)
		}

		diffCalled := false
		var logBuf bytes.Buffer
		err := runSnapRAIDSyncGuard(context.Background(), confPath, 100, nil, func(context.Context) (string, string, int, error) {
			diffCalled = true
			return "", "", 0, nil
		}, &logBuf)
		if err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("expected refusal for empty data dir, got: %v", err)
		}
		if diffCalled {
			t.Fatal("snapraid diff should not run when data mountpoint is empty")
		}
	})

	t.Run("unmounted data disk refuses sync", func(t *testing.T) {
		base := t.TempDir()
		parityDir := filepath.Join(base, "parity1")
		dataDir := filepath.Join(base, "disk1")
		_ = os.MkdirAll(parityDir, 0o755)
		_ = os.MkdirAll(dataDir, 0o755)
		_ = os.WriteFile(filepath.Join(dataDir, "file.bin"), []byte("data"), 0o644)

		confPath := filepath.Join(base, "snapraid.conf")
		confText := "parity " + filepath.Join(parityDir, "snapraid.parity") + "\ndata d1 " + dataDir + "\n"
		_ = os.WriteFile(confPath, []byte(confText), 0o644)

		notMounted := func(string) (bool, error) { return false, nil }
		if err := preflightSnapRAIDSync(confPath, true, notMounted); err == nil || !strings.Contains(err.Error(), "not mounted") {
			t.Fatalf("expected not mounted refusal, got: %v", err)
		}
	})

	t.Run("partial missing content file refuses sync", func(t *testing.T) {
		base := t.TempDir()
		parityDir := filepath.Join(base, "parity1")
		dataDir := filepath.Join(base, "disk1")
		c1Dir := filepath.Join(base, "c1")
		c2Dir := filepath.Join(base, "c2")
		for _, d := range []string{parityDir, dataDir, c1Dir, c2Dir} {
			_ = os.MkdirAll(d, 0o755)
		}
		_ = os.WriteFile(filepath.Join(dataDir, "movie.mkv"), []byte("x"), 0o644)
		_ = os.WriteFile(filepath.Join(c1Dir, "snapraid.content"), []byte("state"), 0o644)
		// c2/snapraid.content is intentionally missing while c1 exists.

		confPath := filepath.Join(base, "snapraid.conf")
		confText := strings.Join([]string{
			"parity " + filepath.Join(parityDir, "snapraid.parity"),
			"data d1 " + dataDir,
			"content " + filepath.Join(c1Dir, "snapraid.content"),
			"content " + filepath.Join(c2Dir, "snapraid.content"),
		}, "\n")
		_ = os.WriteFile(confPath, []byte(confText), 0o644)

		if err := preflightSnapRAIDSync(confPath, true, nil); err == nil || !strings.Contains(err.Error(), "content file") {
			t.Fatalf("expected missing content file refusal, got: %v", err)
		}
	})

	t.Run("full guard passes safe diff and refuses excessive deletes", func(t *testing.T) {
		base := t.TempDir()
		parityDir := filepath.Join(base, "parity1")
		dataDir := filepath.Join(base, "disk1")
		_ = os.MkdirAll(parityDir, 0o755)
		_ = os.MkdirAll(dataDir, 0o755)
		_ = os.WriteFile(filepath.Join(dataDir, "ok.mkv"), []byte("payload"), 0o644)

		confPath := filepath.Join(base, "snapraid.conf")
		confText := "parity " + filepath.Join(parityDir, "snapraid.parity") + "\ndata d1 " + dataDir + "\n"
		_ = os.WriteFile(confPath, []byte(confText), 0o644)
		alwaysMounted := func(string) (bool, error) { return true, nil }

		safeDiff := "   50 equal\n    2 added\n    5 removed\n    1 updated\n    0 moved\n    0 copied\n    0 restored\nThere are differences!\n"
		var logBuf bytes.Buffer
		err := runSnapRAIDSyncGuard(context.Background(), confPath, 100, alwaysMounted, func(context.Context) (string, string, int, error) {
			return safeDiff, "", 2, nil
		}, &logBuf)
		if err != nil {
			t.Fatalf("expected safe diff to allow sync, got err=%v", err)
		}

		dangerDiff := "   50 equal\n    0 added\n  150 removed\n    0 updated\n    0 moved\n    0 copied\n    0 restored\nThere are differences!\n"
		err = runSnapRAIDSyncGuard(context.Background(), confPath, 100, alwaysMounted, func(context.Context) (string, string, int, error) {
			return dangerDiff, "", 2, nil
		}, &logBuf)
		if err == nil {
			t.Fatalf("expected danger diff to refuse sync, got err=%v", err)
		}
	})
}

func TestSnapRAIDParityMountValidationAndInventory(t *testing.T) {
	t.Parallel()

	safeDiff := "   50 equal\n    1 added\n    0 removed\n    0 updated\n    0 moved\n    0 copied\n    0 restored\nThere are differences!\n"

	t.Run("unmounted parity directory with stale parity file refuses sync and degrades pool", func(t *testing.T) {
		base := t.TempDir()
		parityDir := filepath.Join(base, "parity1")
		dataDir := filepath.Join(base, "disk1")
		if err := os.MkdirAll(parityDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Stale parity file sitting on the underlying directory while parity mount is missing.
		if err := os.WriteFile(filepath.Join(parityDir, "snapraid.parity"), []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, "file.bin"), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}

		confText := "parity " + filepath.Join(parityDir, "snapraid.parity") + "\ndata d1 " + dataDir + "\n"
		confPath := filepath.Join(base, "snapraid.conf")
		if err := os.WriteFile(confPath, []byte(confText), 0o644); err != nil {
			t.Fatal(err)
		}

		checkMounted := func(dir string) (bool, error) {
			return dir == dataDir, nil
		}

		if err := preflightSnapRAIDSync(confPath, true, checkMounted); err == nil || !strings.Contains(err.Error(), "not mounted") {
			t.Fatalf("expected preflight refusal for unmounted parity with stale file, got: %v", err)
		}

		diffCalled := false
		var logBuf bytes.Buffer
		err := runSnapRAIDSyncGuard(context.Background(), confPath, 100, checkMounted, func(context.Context) (string, string, int, error) {
			diffCalled = true
			return safeDiff, "", 2, nil
		}, &logBuf)
		if err == nil || !strings.Contains(err.Error(), "not mounted") {
			t.Fatalf("expected sync guard refusal for unmounted parity, got err=%v", err)
		}
		if diffCalled {
			t.Fatal("snapraid diff must not run when parity mount is missing")
		}

		pool, problems, ok := inspectSnapRAIDPool(context.Background(), parseSnapRAIDConf(confText), snapRAIDEnv{
			stat:         os.Stat,
			checkMounted: checkMounted,
			hasTool:      true,
		})
		if !ok {
			t.Fatal("expected pool to be reported")
		}
		if pool.State != "degraded" || pool.CanSync {
			t.Fatalf("expected degraded pool with CanSync=false, got state=%q canSync=%v", pool.State, pool.CanSync)
		}
		if len(pool.Members) != 2 || pool.Members[0].State != "faulted" || pool.Members[1].State != "online" {
			t.Fatalf("unexpected member states: %+v", pool.Members)
		}
		if !strings.Contains(strings.Join(problems, "\n"), "is not mounted") {
			t.Fatalf("expected unmounted parity problem, got: %v", problems)
		}
	})

	t.Run("mount inspection error fails closed for parity and data disks", func(t *testing.T) {
		base := t.TempDir()
		parityDir := filepath.Join(base, "parity1")
		dataDir := filepath.Join(base, "disk1")
		_ = os.MkdirAll(parityDir, 0o755)
		_ = os.MkdirAll(dataDir, 0o755)
		_ = os.WriteFile(filepath.Join(parityDir, "snapraid.parity"), []byte("parity"), 0o644)
		_ = os.WriteFile(filepath.Join(dataDir, "file.bin"), []byte("data"), 0o644)

		confText := "parity " + filepath.Join(parityDir, "snapraid.parity") + "\ndata d1 " + dataDir + "\n"
		confPath := filepath.Join(base, "snapraid.conf")
		_ = os.WriteFile(confPath, []byte(confText), 0o644)

		parityMountErr := func(dir string) (bool, error) {
			if dir == parityDir {
				return false, errors.New("stat failed")
			}
			return true, nil
		}

		if err := preflightSnapRAIDSync(confPath, true, parityMountErr); err == nil || !strings.Contains(err.Error(), "cannot verify mount state") {
			t.Fatalf("expected fail-closed preflight error on parity mount inspection error, got: %v", err)
		}

		pool, problems, ok := inspectSnapRAIDPool(context.Background(), parseSnapRAIDConf(confText), snapRAIDEnv{
			stat:         os.Stat,
			checkMounted: parityMountErr,
			hasTool:      true,
		})
		if !ok || pool.State != "degraded" || pool.CanSync || pool.Members[0].State != "faulted" {
			t.Fatalf("expected fail-closed pool on parity mount error, got ok=%v pool=%+v", ok, pool)
		}
		if !strings.Contains(strings.Join(problems, "\n"), "mount state could not be verified") {
			t.Fatalf("expected mount verification error in problems, got: %v", problems)
		}

		dataMountErr := func(dir string) (bool, error) {
			if dir == dataDir {
				return false, errors.New("stat failed")
			}
			return true, nil
		}
		pool, problems, ok = inspectSnapRAIDPool(context.Background(), parseSnapRAIDConf(confText), snapRAIDEnv{
			stat:         os.Stat,
			checkMounted: dataMountErr,
			hasTool:      true,
		})
		if !ok || pool.State != "degraded" || pool.CanSync || pool.Members[1].State != "faulted" {
			t.Fatalf("expected fail-closed pool on data mount error, got ok=%v pool=%+v", ok, pool)
		}
		if !strings.Contains(strings.Join(problems, "\n"), "mount state could not be verified") {
			t.Fatalf("expected data mount verification error in problems, got: %v", problems)
		}
	})

	t.Run("2-parity unmounted degrades pool and refuses sync while 1-parity is mounted", func(t *testing.T) {
		base := t.TempDir()
		p1Dir := filepath.Join(base, "parity1")
		p2Dir := filepath.Join(base, "parity2")
		dataDir := filepath.Join(base, "disk1")
		for _, d := range []string{p1Dir, p2Dir, dataDir} {
			_ = os.MkdirAll(d, 0o755)
		}
		_ = os.WriteFile(filepath.Join(p1Dir, "snapraid.parity"), []byte("p1"), 0o644)
		_ = os.WriteFile(filepath.Join(p2Dir, "snapraid.2-parity"), []byte("stale-p2"), 0o644)
		_ = os.WriteFile(filepath.Join(dataDir, "file.bin"), []byte("data"), 0o644)

		confText := strings.Join([]string{
			"parity " + filepath.Join(p1Dir, "snapraid.parity"),
			"2-parity " + filepath.Join(p2Dir, "snapraid.2-parity"),
			"data d1 " + dataDir,
		}, "\n")
		confPath := filepath.Join(base, "snapraid.conf")
		_ = os.WriteFile(confPath, []byte(confText), 0o644)

		checkMounted := func(dir string) (bool, error) {
			return dir == p1Dir || dir == dataDir, nil
		}

		if err := preflightSnapRAIDSync(confPath, true, checkMounted); err == nil || !strings.Contains(err.Error(), "2-parity") {
			t.Fatalf("expected refusal mentioning 2-parity, got: %v", err)
		}

		pool, problems, ok := inspectSnapRAIDPool(context.Background(), parseSnapRAIDConf(confText), snapRAIDEnv{
			stat:         os.Stat,
			checkMounted: checkMounted,
			hasTool:      true,
		})
		if !ok || pool.State != "degraded" || pool.CanSync {
			t.Fatalf("expected degraded pool with CanSync=false, got ok=%v pool=%+v", ok, pool)
		}
		if pool.Members[0].State != "online" || pool.Members[1].State != "faulted" || pool.Members[2].State != "online" {
			t.Fatalf("expected parity=online, 2-parity=faulted, d1=online, got: %+v", pool.Members)
		}
		if !strings.Contains(strings.Join(problems, "\n"), "2-parity") {
			t.Fatalf("expected 2-parity problem, got: %v", problems)
		}
	})

	t.Run("multi-file split parity passes when mounted and refuses when any segment is unmounted", func(t *testing.T) {
		base := t.TempDir()
		p1aDir := filepath.Join(base, "p1a")
		p1bDir := filepath.Join(base, "p1b")
		dataDir := filepath.Join(base, "disk1")
		for _, d := range []string{p1aDir, p1bDir, dataDir} {
			_ = os.MkdirAll(d, 0o755)
		}
		_ = os.WriteFile(filepath.Join(dataDir, "file.bin"), []byte("data"), 0o644)
		// First sync: parity files do not exist yet, only their mounted directories exist.
		confText := "parity " + filepath.Join(p1aDir, "snapraid.parity") + ", " + filepath.Join(p1bDir, "snapraid.parity") + "\ndata d1 " + dataDir + "\n"
		confPath := filepath.Join(base, "snapraid.conf")
		_ = os.WriteFile(confPath, []byte(confText), 0o644)

		allMounted := func(dir string) (bool, error) {
			return dir == p1aDir || dir == p1bDir || dir == dataDir, nil
		}
		if err := preflightSnapRAIDSync(confPath, true, allMounted); err != nil {
			t.Fatalf("expected mounted multi-file parity to pass preflight, got: %v", err)
		}
		pool, problems, ok := inspectSnapRAIDPool(context.Background(), parseSnapRAIDConf(confText), snapRAIDEnv{
			stat:         os.Stat,
			checkMounted: allMounted,
			hasTool:      true,
		})
		if !ok || pool.State != "online" || !pool.CanSync || len(problems) != 0 {
			t.Fatalf("expected healthy pool for mounted split parity, got ok=%v pool=%+v problems=%v", ok, pool, problems)
		}

		// Two parity files sharing the same mounted directory must also pass.
		sameDirConf := "parity " + filepath.Join(p1aDir, "part1.parity") + "," + filepath.Join(p1aDir, "part2.parity") + "\ndata d1 " + dataDir + "\n"
		sameDirPath := filepath.Join(base, "snapraid-same.conf")
		_ = os.WriteFile(sameDirPath, []byte(sameDirConf), 0o644)
		if err := preflightSnapRAIDSync(sameDirPath, true, allMounted); err != nil {
			t.Fatalf("expected same-mount multi-file parity to pass preflight, got: %v", err)
		}

		// Drop second split parity mount (even with a stale file present).
		_ = os.WriteFile(filepath.Join(p1bDir, "snapraid.parity"), []byte("stale"), 0o644)
		missingSecond := func(dir string) (bool, error) {
			return dir == p1aDir || dir == dataDir, nil
		}
		if err := preflightSnapRAIDSync(confPath, true, missingSecond); err == nil || !strings.Contains(err.Error(), p1bDir) {
			t.Fatalf("expected refusal when second split parity mount is missing, got: %v", err)
		}
		pool, problems, ok = inspectSnapRAIDPool(context.Background(), parseSnapRAIDConf(confText), snapRAIDEnv{
			stat:         os.Stat,
			checkMounted: missingSecond,
			hasTool:      true,
		})
		if !ok || pool.State != "degraded" || pool.CanSync || pool.Members[0].State != "faulted" {
			t.Fatalf("expected degraded pool when second split parity mount is missing, got ok=%v pool=%+v", ok, pool)
		}
		if !strings.Contains(strings.Join(problems, "\n"), p1bDir) {
			t.Fatalf("expected problem mentioning %s, got: %v", p1bDir, problems)
		}
	})
}

func TestParseAndBuildMergerFS(t *testing.T) {
	t.Parallel()

	procMounts := `
/dev/sda1 / ext4 rw,relatime 0 0
/mnt/disk1:/mnt/disk2 /srv/storage fuse.mergerfs rw,relatime,user_id=0,group_id=0,allow_other 0 0
tank /mnt/pool fuse.mergerfs rw,relatime,allow_other 0 0
/mnt/data\040a:/mnt/data\040b /srv/my\040media fuse.mergerfs rw,relatime 0 0
`
	fstab := `
# mergerfs mounts
/mnt/disk1:/mnt/disk2 /srv/storage fuse.mergerfs defaults,allow_other 0 0
/mnt/disk* /mnt/pool fuse.mergerfs defaults,fsname=tank 0 0
/mnt/cold1=RW:/mnt/cold2=RO /srv/archive fuse.mergerfs defaults,allow_other,noauto 0 0
/mnt/missing* /srv/offline mergerfs defaults,noauto 0 0
`

	mounts := parseMergerFSMounts(procMounts, fstab)
	if len(mounts) != 5 {
		t.Fatalf("expected 5 deduplicated mergerfs mounts, got %d: %+v", len(mounts), mounts)
	}

	// Verify deduplication and fstab fallback enrichment on fsname=tank.
	byMP := map[string]mergerFSMount{}
	for _, m := range mounts {
		byMP[m.Mountpoint] = m
	}
	if !byMP["/srv/storage"].Mounted {
		t.Error("/srv/storage should be mounted")
	}
	if !byMP["/mnt/pool"].Mounted || len(byMP["/mnt/pool"].Branches) != 1 || byMP["/mnt/pool"].Branches[0] != "/mnt/disk*" {
		t.Errorf("/mnt/pool should be mounted with fstab fallback branch /mnt/disk*, got %+v", byMP["/mnt/pool"])
	}
	if byMP["/srv/my media"].Name != "my media" || len(byMP["/srv/my media"].Branches) != 2 || byMP["/srv/my media"].Branches[0] != "/mnt/data a" {
		t.Errorf("octal-escaped mount not parsed cleanly: %+v", byMP["/srv/my media"])
	}
	if byMP["/srv/archive"].Mounted {
		t.Error("/srv/archive should be unmounted (Mounted=false)")
	}
	if len(byMP["/srv/archive"].Branches) != 2 || byMP["/srv/archive"].Branches[0] != "/mnt/cold1" || byMP["/srv/archive"].Branches[1] != "/mnt/cold2" {
		t.Errorf("expected =RW/=RO stripped from archive branches, got %+v", byMP["/srv/archive"].Branches)
	}

	existingDirs := map[string]bool{
		"/mnt/disk1":  true,
		"/mnt/disk2":  true,
		"/mnt/disk3":  true,
		"/mnt/data a": true,
		// "/mnt/data b" intentionally missing -> degraded active mount
		"/mnt/cold1": true,
		// "/mnt/cold2" intentionally missing
	}

	env := mergerFSEnv{
		readXattr: func(mp string) (string, error) {
			if mp == "/mnt/pool" {
				return "/mnt/disk1=RW:/mnt/disk2=RW:/mnt/disk3=NC,10G\x00", nil
			}
			return "", errors.New("no xattr")
		},
		glob: func(pattern string) ([]string, error) {
			if pattern == "/mnt/disk*" {
				return []string{"/mnt/disk1", "/mnt/disk2", "/mnt/disk3"}, nil
			}
			return nil, nil
		},
		statDir: func(p string) (bool, error) {
			if existingDirs[p] {
				return true, nil
			}
			return false, os.ErrNotExist
		},
		statFS: func(mp string) (int64, int64, int64, error) {
			return 10_000, 4_000, 6_000, nil
		},
	}

	pools, problems := buildMergerFSPools(mounts, env)
	poolByMP := map[string]domain.Pool{}
	for _, p := range pools {
		poolByMP[p.Mountpoint] = p
	}

	// 1. Healthy active mount
	pStorage := poolByMP["/srv/storage"]
	if pStorage.State != "online" || len(pStorage.Members) != 2 || pStorage.SizeBytes != 10_000 {
		t.Errorf("unexpected /srv/storage pool: %+v", pStorage)
	}

	// 2. Active fsname=tank resolved via xattr into 3 branches
	pPool := poolByMP["/mnt/pool"]
	if pPool.State != "online" || len(pPool.Members) != 3 {
		t.Errorf("expected /mnt/pool online with 3 xattr branches, got: %+v", pPool)
	}

	// 3. Active mount with missing branch -> degraded
	pMedia := poolByMP["/srv/my media"]
	if pMedia.State != "degraded" {
		t.Errorf("expected /srv/my media degraded, got %q", pMedia.State)
	}
	if pMedia.Members[0].State != "online" || pMedia.Members[1].State != "faulted" {
		t.Errorf("unexpected /srv/my media member states: %+v", pMedia.Members)
	}

	// 4. Unmounted fstab pool -> inactive + member health still reported
	pArchive := poolByMP["/srv/archive"]
	if pArchive.State != "inactive" {
		t.Errorf("expected /srv/archive inactive, got %q", pArchive.State)
	}
	if pArchive.Members[0].State != "online" || pArchive.Members[1].State != "faulted" {
		t.Errorf("unexpected /srv/archive member states: %+v", pArchive.Members)
	}

	// 5. Unmounted fstab pool with empty glob -> inactive + faulted glob member
	pOffline := poolByMP["/srv/offline"]
	if pOffline.State != "inactive" || len(pOffline.Members) != 1 || pOffline.Members[0].State != "faulted" {
		t.Errorf("unexpected /srv/offline pool: %+v", pOffline)
	}

	joinedProbs := strings.Join(problems, "\n")
	if !strings.Contains(joinedProbs, "/srv/archive") || !strings.Contains(joinedProbs, "not mounted") {
		t.Errorf("expected unmounted fstab problem, got: %v", problems)
	}
	if n := strings.Count(joinedProbs, "without allow_other"); n != 1 || !strings.Contains(joinedProbs, "(/srv/my media) is mounted without allow_other") {
		t.Errorf("expected only /srv/my media flagged as owner-only, got: %v", problems)
	}
	if !strings.Contains(joinedProbs, "/mnt/data b") {
		t.Errorf("expected missing branch problem for /mnt/data b, got: %v", problems)
	}
}

func TestLinuxHostPlanStorageOpSnapRAIDRefusesWhenUnavailable(t *testing.T) {
	t.Parallel()

	// On test containers where snapraid or /etc/snapraid.conf is absent,
	// PlanStorageOp for sync_array must refuse instead of issuing a runnable plan.
	host := NewLinux()
	_, err := host.PlanStorageOp(context.Background(), domain.StorageOpRequest{
		Action: "sync_array",
		Kind:   "snapraid",
		Pool:   "snapraid",
	})
	if err == nil {
		t.Fatal("expected PlanStorageOp(sync_array) to refuse when snapraid or config/disks are unavailable")
	}
}

func TestSnapRAIDEmptyDiskFirstSync(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "new")
	if err := os.Mkdir(data, 0755); err != nil {
		t.Fatal(err)
	}
	parity := filepath.Join(base, "parity")
	content := filepath.Join(base, "content")
	conf := parseSnapRAIDConf("data d1 " + data + "/\nparity " + parity + "\ncontent " + content + "\n")
	if snapRAIDFirstSync(conf, data) {
		t.Fatal("empty disk without its own content copy accepted")
	}
	conf.Content = append(conf.Content, filepath.Join(data, "snapraid.content"))
	if !snapRAIDFirstSync(conf, data) {
		t.Fatal("new array with a local content copy rejected")
	}
	if err := validateSnapRAIDDisks(conf, func(string) (bool, error) { return true, nil }); err == nil {
		t.Fatal("empty subdirectory on a mounted filesystem accepted as a disk")
	}
	for _, path := range []string{content, parity} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if snapRAIDFirstSync(conf, data) {
			t.Fatalf("existing %s ignored", path)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}
