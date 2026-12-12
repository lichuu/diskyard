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
		if len(st.Problems) < 2 {
			t.Errorf("expected at least 2 problems, got %v", st.Problems)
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

	t.Run("no differences skips sync cleanly", func(t *testing.T) {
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
		shouldSync, err := evaluateSnapRAIDDiff(diff, DefaultSnapRAIDMaxDeleted)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if shouldSync {
			t.Fatal("expected shouldSync=false when no differences")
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
		shouldSync, err := evaluateSnapRAIDDiff(diff, 100)
		if err != nil {
			t.Fatalf("expected pass, got error: %v", err)
		}
		if !shouldSync {
			t.Fatal("expected shouldSync=true")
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
		shouldSync, err := evaluateSnapRAIDDiff(diff, 100)
		if err == nil {
			t.Fatal("expected refusal error when removed > threshold")
		}
		if shouldSync {
			t.Fatal("expected shouldSync=false on refusal")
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
		shouldSync, err := evaluateSnapRAIDDiff(diff, 100)
		if err == nil || shouldSync {
			t.Fatalf("expected refusal when AllMissing, got shouldSync=%v err=%v", shouldSync, err)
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
		if _, err := evaluateSnapRAIDDiff(diff, 100); err == nil {
			t.Fatal("expected refusal for 250 removed files")
		}
	})

	t.Run("incomplete diff refuses sync", func(t *testing.T) {
		diff := parseSnapRAIDDiff("Loading state...\n", 2)
		if diff.Complete {
			t.Fatal("expected Complete=false")
		}
		if _, err := evaluateSnapRAIDDiff(diff, 100); err == nil {
			t.Fatal("expected error for incomplete diff")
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
		_, err := runSnapRAIDSyncGuard(context.Background(), confPath, 100, nil, func(context.Context) (string, string, int, error) {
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
		shouldSync, err := runSnapRAIDSyncGuard(context.Background(), confPath, 100, alwaysMounted, func(context.Context) (string, string, int, error) {
			return safeDiff, "", 2, nil
		}, &logBuf)
		if err != nil || !shouldSync {
			t.Fatalf("expected safe diff to allow sync, got shouldSync=%v err=%v", shouldSync, err)
		}

		dangerDiff := "   50 equal\n    0 added\n  150 removed\n    0 updated\n    0 moved\n    0 copied\n    0 restored\nThere are differences!\n"
		shouldSync, err = runSnapRAIDSyncGuard(context.Background(), confPath, 100, alwaysMounted, func(context.Context) (string, string, int, error) {
			return dangerDiff, "", 2, nil
		}, &logBuf)
		if err == nil || shouldSync {
			t.Fatalf("expected danger diff to refuse sync, got shouldSync=%v err=%v", shouldSync, err)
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

func TestInspectImportableSMBReadOnlyNeverEscalatesToWritable(t *testing.T) {
	t.Parallel()

	smbConf := `
[global]
    workgroup = WORKGROUP

[homes]
    path = /home

[managed-share]
    path = /srv/managed
    guest ok = yes
    read only = no

[ro-explicit]
    path = /srv/ro-explicit
    comment = Read-only archive
    guest ok = yes
    read only = yes

[ro-writable-no]
    path = /srv/ro-writable-no
    guest ok = yes
    writable = no

[ro-samba-default]
    path = /srv/ro-default
    guest ok = yes

[secure-writers]
    path = /srv/secure
    guest ok = yes
    read only = yes
    write list = alice bob

[private-ro]
    path = /srv/private-ro
    guest ok = no
    read only = yes
    valid users = alice bob
    write list = alice

[public-rw]
    path = /srv/public-rw
    guest ok = yes
    read only = no

[public-writable-yes]
    path = /srv/public-w
    guest ok = yes
    writable = yes
`
	managed := map[string]bool{"managed-share": true}
	got := parseImportableSMBConf(smbConf, managed)

	if _, exists := got["global"]; exists {
		t.Error("global section must not be imported")
	}
	if _, exists := got["homes"]; exists {
		t.Error("homes section must not be imported")
	}
	if _, exists := got["managed-share"]; exists {
		t.Error("already managed share must not be imported")
	}

	for _, name := range []string{"ro-explicit", "ro-writable-no", "ro-samba-default"} {
		imp, ok := got[name]
		if !ok {
			t.Fatalf("expected share %q to be imported", name)
		}
		if imp.Share.SMB.Access == domain.AccessPublic {
			t.Fatalf("SECURITY BUG: read-only share %q imported as writable AccessPublic!", name)
		}
		if imp.Share.SMB.Access != accessReadOnly {
			t.Errorf("share %q access = %q, want %q", name, imp.Share.SMB.Access, accessReadOnly)
		}
	}

	sec := got["secure-writers"]
	if sec == nil || sec.Share.SMB.Access != domain.AccessSecure {
		t.Fatalf("expected secure-writers as AccessSecure, got %+v", sec)
	}
	if sec.Share.SMB.Users["alice"] != domain.PermRW || sec.Share.SMB.Users["bob"] != domain.PermRW {
		t.Errorf("unexpected secure-writers users: %+v", sec.Share.SMB.Users)
	}

	priv := got["private-ro"]
	if priv == nil || priv.Share.SMB.Access != domain.AccessPrivate {
		t.Fatalf("expected private-ro as AccessPrivate, got %+v", priv)
	}
	if priv.Share.SMB.Users["alice"] != domain.PermRW || priv.Share.SMB.Users["bob"] != domain.PermRO {
		t.Errorf("unexpected private-ro users: %+v", priv.Share.SMB.Users)
	}

	for _, name := range []string{"public-rw", "public-writable-yes"} {
		imp := got[name]
		if imp == nil || imp.Share.SMB.Access != domain.AccessPublic {
			t.Errorf("expected writable public share %q as AccessPublic, got %+v", name, imp)
		}
	}

	// End-to-end check through LinuxHost.InspectImportableShares reading a real smb.conf file.
	tmp := t.TempDir()
	smbPath := filepath.Join(tmp, "smb.conf")
	if err := os.WriteFile(smbPath, []byte("[readonly-end2end]\n  path = /srv/ro\n  guest ok = yes\n  read only = yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	host := NewLinux()
	imports, err := host.InspectImportableShares(context.Background(), domain.SystemConfig{SambaMain: smbPath}, nil)
	if err != nil {
		t.Fatalf("InspectImportableShares failed: %v", err)
	}
	var foundRO *domain.ImportableShare
	for i := range imports {
		if imports[i].Share.Name == "readonly-end2end" {
			foundRO = &imports[i]
		}
	}
	if foundRO == nil {
		t.Fatalf("expected readonly-end2end in imports, got %+v", imports)
	}
	if foundRO.Share.SMB.Access != accessReadOnly {
		t.Fatalf("readonly-end2end imported with access %q, want %q", foundRO.Share.SMB.Access, accessReadOnly)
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

func TestInspectImportableSharesPathCollisionNeverMerges(t *testing.T) {
	t.Parallel()

	smbConf := `
[photos]
    path = /srv/photos
    guest ok = yes
    read only = yes

[media]
    path = /srv/media/
    guest ok = yes
    read only = no
`
	exports := `
# Different path with same basename as SMB [photos]: MUST NOT MERGE
/mnt/photos 10.0.0.0/24(rw,sync,no_subtree_check)
# Second different path with same basename: MUST disambiguate to photos-nfs-2
/data/photos 10.0.0.5(ro,sync,no_subtree_check)
# Exact same cleaned path as SMB [media]: MUST merge cleanly
/srv/media 10.0.0.0/24(ro,sync,no_subtree_check)
# Already managed path: skip
/srv/docs 10.0.0.0/24(rw,sync)
# Same basename as managed share docs, but different path: keep separate as docs-nfs
/mnt/docs 10.0.0.0/24(ro,sync)
`
	existing := []domain.Share{
		{Name: "docs", Path: "/srv/docs"},
	}

	got := parseAndMergeImportableShares(smbConf, exports, existing)
	byName := make(map[string]domain.ImportableShare, len(got))
	for _, imp := range got {
		byName[imp.Share.Name] = imp
	}

	// 1. SMB /srv/photos MUST NOT have NFS merged into it.
	smbPhotos, ok := byName["photos"]
	if !ok {
		t.Fatalf("missing SMB share 'photos' in %+v", got)
	}
	if smbPhotos.Share.Path != "/srv/photos" {
		t.Fatalf("photos path = %q, want /srv/photos", smbPhotos.Share.Path)
	}
	if !smbPhotos.Share.SMB.Enabled || smbPhotos.Share.NFS.Enabled {
		t.Fatalf("P0 BUG: SMB /srv/photos must not merge NFS from /mnt/photos: %+v", smbPhotos)
	}
	if smbPhotos.Source != "smb.conf" {
		t.Errorf("photos source = %q, want smb.conf", smbPhotos.Source)
	}

	// 2. NFS /mnt/photos kept separate as photos-nfs with a clear warning.
	nfsPhotos, ok := byName["photos-nfs"]
	if !ok {
		t.Fatalf("expected separate disambiguated 'photos-nfs' entry, got: %+v", got)
	}
	if nfsPhotos.Share.Path != "/mnt/photos" || nfsPhotos.Share.SMB.Enabled || !nfsPhotos.Share.NFS.Enabled {
		t.Fatalf("unexpected photos-nfs share: %+v", nfsPhotos)
	}
	if nfsPhotos.Source != "/etc/exports" {
		t.Errorf("photos-nfs source = %q, want /etc/exports", nfsPhotos.Source)
	}
	if len(nfsPhotos.Warnings) == 0 || !strings.Contains(nfsPhotos.Warnings[0], "/mnt/photos") || !strings.Contains(nfsPhotos.Warnings[0], "/srv/photos") {
		t.Errorf("expected clear collision warning on photos-nfs, got: %v", nfsPhotos.Warnings)
	}

	// 3. Second colliding NFS export /data/photos gets photos-nfs-2 with a warning.
	nfsPhotos2, ok := byName["photos-nfs-2"]
	if !ok {
		t.Fatalf("expected separate disambiguated 'photos-nfs-2' entry, got: %+v", got)
	}
	if nfsPhotos2.Share.Path != "/data/photos" || !nfsPhotos2.Share.NFS.Enabled {
		t.Fatalf("unexpected photos-nfs-2 share: %+v", nfsPhotos2)
	}
	if len(nfsPhotos2.Warnings) == 0 {
		t.Errorf("expected warning on photos-nfs-2, got none")
	}

	// 4. Matching cleaned path (/srv/media/ == /srv/media) merges SMB + NFS cleanly.
	media, ok := byName["media"]
	if !ok {
		t.Fatalf("missing merged 'media' share in %+v", got)
	}
	if media.Share.Path != "/srv/media" || !media.Share.SMB.Enabled || !media.Share.NFS.Enabled {
		t.Fatalf("expected SMB+NFS merged for matching path /srv/media, got: %+v", media)
	}
	if media.Source != "smb.conf + /etc/exports" {
		t.Errorf("media source = %q, want 'smb.conf + /etc/exports'", media.Source)
	}
	if len(media.Warnings) != 0 {
		t.Errorf("expected no warnings for matching-path merge, got: %v", media.Warnings)
	}

	// 5. Managed /srv/docs is skipped, while /mnt/docs is disambiguated to docs-nfs.
	if _, exists := byName["docs"]; exists {
		t.Errorf("already managed 'docs' should not be imported")
	}
	nfsDocs, ok := byName["docs-nfs"]
	if !ok || nfsDocs.Share.Path != "/mnt/docs" || len(nfsDocs.Warnings) == 0 {
		t.Fatalf("expected disambiguated docs-nfs for /mnt/docs with warning, got: %+v", nfsDocs)
	}
}
