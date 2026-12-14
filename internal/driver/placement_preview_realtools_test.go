//go:build realtools

package driver

// Qualifies the read-only placement preview on real mounted filesystems. It
// builds the specification's Preview test fixture (a closed 10 MiB file, an
// open 4 MiB file held by a live process, two hard links to one 2 MiB file
// and an empty directory on primary; an unrelated 8 MiB file on secondary)
// on ext4, XFS and Btrfs, with every filesystem in the primary role once
// and the secondary role once, and asserts the exact counts. Then it adds,
// one at a time: a duplicate path, an unreadable subtree, a loop-backed
// file, a file held open by a stopped process, a nested mount and a bind
// mount, a symlink out of the root, a Btrfs subvolume and a snapshot, the
// reverse direction, a file larger than the destination and a fixed policy.
// Every scan runs through LinuxHost.PlanStorageOp with the real /proc and
// /sys busy scan and real mount verification; each scan is bracketed by a
// recursive listing (sizes, mtimes, inode numbers) of both branches that
// must come out identical, and the returned plan must carry no planId,
// confirmPhrase, expiry or steps.
//
// Run as root in a throwaway privileged container, where DISKYARD_LOOPS
// names four attached blank loop devices (primary, secondary, nested, small
// destination) and free loop devices exist for the loop-backed case.
// test/placement_preview_realtools.sh does all of this.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"diskyard/internal/domain"

	"golang.org/x/sys/unix"
)

const (
	primBranch = "/mnt/pv-prim"
	secBranch  = "/mnt/pv-sec"
	destBranch = "/mnt/pv-dest"
)

type previewRig struct {
	t *testing.T
	h *LinuxHost
}

func (r previewRig) sh(cmd string) string {
	r.t.Helper()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if err != nil {
		r.t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
	return string(out)
}

// cleanup undoes a scenario; a failure is reported but does not mask an
// earlier one.
func (r previewRig) cleanup(cmd string) {
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if err != nil {
		r.t.Errorf("cleanup %s: %v\n%s", cmd, err, out)
	}
}

func (r previewRig) mkfsLoop(dev, fsType, dir string) {
	r.t.Helper()
	switch fsType {
	case "ext4":
		r.sh("mkfs.ext4 -qF " + dev)
	case "xfs":
		r.sh("mkfs.xfs -qf " + dev)
	case "btrfs":
		r.sh("mkfs.btrfs -f -q " + dev)
	default:
		r.t.Fatalf("unknown filesystem type %q", fsType)
	}
	r.sh("mkdir -p " + dir + " && mount -t " + fsType + " " + dev + " " + dir)
}

// tree lists a whole branch tree with types, sizes, mtimes, inode numbers
// and modes as one sorted block of text. Two listings differ only if
// something anywhere on the branch changed. Permission errors are dropped
// (a scan runs where an 000 directory is genuinely unreadable); the
// listing stays comparable because it is taken under the same rights.
func (r previewRig) tree(dirs ...string) string {
	r.t.Helper()
	return strings.TrimSpace(r.sh("find " + strings.Join(dirs, " ") + " -printf '%P|%y|%s|%T@|%i|%m\\n' 2>/dev/null | LC_ALL=C sort; exit 0"))
}

// scan runs the preview through the real agent path, checks the returned
// plan offers nothing to execute and that neither branch changed, and
// returns the preview.
func (r previewRig) scan(p domain.PlacementRule) *domain.PlacementPreview {
	r.t.Helper()
	dirs := append([]string{}, p.Primary.Directories...)
	if p.Secondary != nil {
		dirs = append(dirs, p.Secondary.Directories...)
	}
	before := r.tree(dirs...)
	req := domain.StorageOpRequest{Kind: "placement", Action: "preview", Placement: &domain.PlacementRequest{Proposed: &p}}
	plan, err := r.h.PlanStorageOp(context.Background(), req)
	if err != nil {
		r.t.Fatalf("plan: %v", err)
	}
	if plan.Placement == nil || plan.Kind != "placement" || plan.Action != "preview" || plan.PlanID != "" || plan.ConfirmPhrase != "" || plan.ExpiresAt != "" || len(plan.Steps) != 0 {
		r.t.Fatalf("preview issued an executable plan: %+v", plan)
	}
	if after := r.tree(dirs...); after != before {
		r.t.Fatalf("the scan changed the branches:\n--- before ---\n%s\n--- after ---\n%s", before, after)
	}
	return plan.Placement
}

func findingCount(list []domain.PlacementFinding, code string) int {
	for _, f := range list {
		if f.Code == code {
			return f.Count
		}
	}
	return 0
}

func findingHas(list []domain.PlacementFinding, code, path string) bool {
	for _, f := range list {
		if f.Code != code {
			continue
		}
		for _, e := range f.Examples {
			if e == path {
				return true
			}
		}
	}
	return false
}

func codes(list []domain.PlacementFinding) []string {
	var out []string
	for _, f := range list {
		out = append(out, f.Code+"="+strconv.Itoa(f.Count))
	}
	return out
}

func (r previewRig) file(path string, mib int64) {
	r.t.Helper()
	r.sh("truncate -s " + strconv.FormatInt(mib, 10) + "M " + path)
}

func (r previewRig) rule() domain.PlacementRule {
	return domain.PlacementRule{
		ClientPath: "/srv/imports",
		Direction:  "to_secondary",
		Primary:    domain.PlacementTier{Directories: []string{primBranch + "/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{secBranch + "/imports"}, ReserveBytes: 16 << 20},
	}
}

// hold opens path in a separate live process (descriptor 3 of a sleeping
// child) and returns its pid and a function that ends it.
func (r previewRig) hold(path string) (int, func()) {
	r.t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command("sleep", "600")
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	return cmd.Process.Pid, func() {
		cmd.Process.Kill()
		<-done
	}
}

// withoutDACOverride runs f on the calling OS thread with root's power to
// ignore file permissions taken away (both DAC capabilities, or a mode-000
// directory stays readable to uid 0), so an unreadable subtree really is
// unreadable while the scan walks it. Only the effective set is lowered,
// which DAC checks read and which can always be raised back while the
// permitted set keeps the bits (dropping them from permitted, by contrast,
// can never be undone here).
func withoutDACOverride(t *testing.T, f func()) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	drop := uint32(1)<<unix.CAP_DAC_OVERRIDE | uint32(1)<<unix.CAP_DAC_READ_SEARCH
	var hdr unix.CapUserHeader
	var caps, got unix.CapUserData
	hdr.Version = unix.LINUX_CAPABILITY_VERSION_1
	if err := unix.Capget(&hdr, &caps); err != nil {
		t.Fatalf("capget: %v", err)
	}
	orig := caps
	caps.Effective &^= drop
	if err := unix.Capset(&hdr, &caps); err != nil {
		t.Fatalf("capset drop: %v", err)
	}
	defer func() {
		if err := unix.Capset(&hdr, &orig); err != nil {
			t.Fatalf("capset restore: %v", err)
		}
	}()
	if err := unix.Capget(&hdr, &got); err != nil || got.Effective&drop != 0 {
		t.Fatalf("the DAC capabilities were not dropped: %+v %v", got, err)
	}
	f()
}

// fixture lays out the specification's Preview test from a clean start and
// returns the function ending the live holder of the open file.
func (r previewRig) fixture(p domain.PlacementRule) func() {
	r.t.Helper()
	a, b := p.Primary.Directories[0], p.Secondary.Directories[0]
	r.cleanup("rm -rf " + a + " " + b)
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			r.t.Fatal(err)
		}
	}
	r.file(a+"/closed", 10)
	r.file(a+"/open", 4)
	_, stop := r.hold(a + "/open")
	r.file(a+"/link", 2)
	r.sh("ln " + a + "/link " + a + "/alias")
	if err := os.Mkdir(a+"/empty", 0o755); err != nil {
		r.t.Fatal(err)
	}
	r.file(b+"/unrelated", 8)
	return stop
}

func TestPlacementPreviewRealTools(t *testing.T) {
	loops := strings.Fields(os.Getenv("DISKYARD_LOOPS"))
	if len(loops) < 4 {
		t.Skip("DISKYARD_LOOPS must name four attached blank loop devices")
	}
	h := NewLinux()
	// Three pairs put every filesystem in both roles once.
	for _, pair := range [][2]string{{"ext4", "xfs"}, {"xfs", "btrfs"}, {"btrfs", "ext4"}} {
		t.Run("primary_"+pair[0]+"_secondary_"+pair[1], func(t *testing.T) {
			r := previewRig{t: t, h: h}
			r.mkfsLoop(loops[0], pair[0], primBranch)
			r.mkfsLoop(loops[1], pair[1], secBranch)
			t.Cleanup(func() {
				r.cleanup("umount " + primBranch + " " + secBranch)
			})
			t.Run("Preview test", func(t *testing.T) {
				testPreviewSpec(t, previewRig{t: t, h: h})
			})
			t.Run("reverse direction", func(t *testing.T) {
				testToPrimary(t, previewRig{t: t, h: h})
			})
			if pair[0] == "btrfs" {
				t.Run("Btrfs subvolume and snapshot", func(t *testing.T) {
					testBtrfsSubvolumes(t, previewRig{t: t, h: h})
				})
			}
			if pair[0] == "ext4" {
				extra := previewRig{t: t, h: h}
				t.Run("unreadable subtree", func(t *testing.T) { testUnreadable(t, extra) })
				t.Run("loop-backed file", func(t *testing.T) { testLoopBacked(t, extra) })
				t.Run("stopped writer", func(t *testing.T) { testStoppedHolder(t, extra) })
				t.Run("nested and bind mounts", func(t *testing.T) { testMounts(t, extra, loops[2]) })
				t.Run("symlink outside the root", func(t *testing.T) { testSymlink(t, extra) })
				t.Run("file larger than the destination", func(t *testing.T) { testTooLarge(t, extra, loops[3]) })
				t.Run("fixed policy reports tiers", func(t *testing.T) { testFixedPolicy(t, extra) })
			}
		})
	}
}

// wantFixture asserts the specification's exact Preview test expectation:
// one eligible file totaling 10 MiB, three skipped file names, one empty
// directory, nothing blocked, and next writes landing on primary. skipCodes
// is the full set of skip categories the scenario may legitimately report
// (the plain fixture: open and hard_link).
func wantFixture(t *testing.T, v *domain.PlacementPreview, skipCodes int) {
	t.Helper()
	if !v.Complete || len(v.Blockers) != 0 {
		t.Fatalf("clean fixture blocked: blockers=%v complete=%v", codes(v.Blockers), v.Complete)
	}
	if v.EligibleFiles != 1 || v.EligibleBytes != 10<<20 {
		t.Fatalf("eligible = %d files %d bytes, want 1 file 10 MiB", v.EligibleFiles, v.EligibleBytes)
	}
	if got := findingCount(v.Skipped, "open"); got != 1 || findingCount(v.Skipped, "hard_link") != 2 || len(v.Skipped) != skipCodes {
		t.Fatalf("skipped %v, want one open and two hard-linked names", codes(v.Skipped))
	}
	if !findingHas(v.Skipped, "open", "open") || !findingHas(v.Skipped, "hard_link", "link") || !findingHas(v.Skipped, "hard_link", "alias") {
		t.Fatalf("wrong skipped names: %+v", v.Skipped)
	}
	if v.EmptyDirectories != 1 {
		t.Fatalf("emptyDirectories = %d, want 1", v.EmptyDirectories)
	}
	if v.NextWrite != "primary" {
		t.Fatalf("nextWrite = %q, want primary", v.NextWrite)
	}
}

func testPreviewSpec(t *testing.T, r previewRig) {
	rule := r.rule()
	stop := r.fixture(rule)
	defer stop()
	v := r.scan(rule)
	wantFixture(t, v, 2)
	// Each physical branch keeps its own identity and honest counts, and
	// the two are never merged.
	if len(v.Branches) != 2 {
		t.Fatalf("branches: %+v", v.Branches)
	}
	want := map[string]struct {
		files int
		bytes int64
	}{"primary": {4, 18 << 20}, "secondary": {1, 8 << 20}}
	for _, b := range v.Branches {
		w, ok := want[b.Tier]
		if !ok || b.Files != w.files || b.LogicalBytes != w.bytes {
			t.Fatalf("branch %s: %+v", b.Tier, b)
		}
		if !strings.HasPrefix(b.Identity, "uuid:") {
			t.Fatalf("branch %s has no verified physical identity: %q", b.Tier, b.Identity)
		}
		if b.Redundancy == "" || b.FreeBytes <= 0 {
			t.Fatalf("branch %s reports no redundancy state or no free space: %+v", b.Tier, b)
		}
	}
	if v.Branches[0].Identity == v.Branches[1].Identity {
		t.Fatalf("both branches share one identity: %+v", v.Branches)
	}
	// Preview changes no file, mount or policy: the scan helper compared
	// the listings and rejected an executable plan around every scan.

	// "Add a duplicate of the 10 MiB path on secondary and require a
	// blocked plan."
	r.file(secBranch+"/imports/closed", 10)
	v = r.scan(rule)
	if v.EligibleFiles != 0 || findingCount(v.Blockers, "conflict") != 1 || !findingHas(v.Blockers, "conflict", "closed") || v.NextWrite != "blocked" {
		t.Fatalf("duplicate name not blocked: blockers=%v eligible=%d next=%s", codes(v.Blockers), v.EligibleFiles, v.NextWrite)
	}
}

// testToPrimary runs the same fixture with the reverse direction: the
// secondary's file becomes the candidate with the same skips, and the plan
// is still not executable.
func testToPrimary(t *testing.T, r previewRig) {
	rule := r.rule()
	rule.Direction = "to_primary"
	rule.RecoveryTargetBytes = 32 << 20
	stop := r.fixture(rule)
	defer stop()
	v := r.scan(rule)
	if !v.Complete || len(v.Blockers) != 0 {
		t.Fatalf("reverse scan blocked: %+v", v)
	}
	if v.EligibleFiles != 1 || v.EligibleBytes != 8<<20 {
		t.Fatalf("reverse eligible = %d/%d, want the 8 MiB secondary file", v.EligibleFiles, v.EligibleBytes)
	}
	if got := findingCount(v.Skipped, "open") + findingCount(v.Skipped, "hard_link"); got != 3 {
		t.Fatalf("reverse skipped %v", codes(v.Skipped))
	}
	if v.NextWrite != "primary" {
		t.Fatalf("reverse nextWrite = %q", v.NextWrite)
	}
}

// withScenario builds the fixture, checks the plain scan, then runs one
// scenario on top of it.
func withScenario(t *testing.T, r previewRig, f func(domain.PlacementRule)) {
	rule := r.rule()
	stop := r.fixture(rule)
	defer stop()
	if v := r.scan(rule); !v.Complete || v.EligibleFiles != 1 || v.EmptyDirectories != 1 {
		t.Fatalf("base fixture wrong before the scenario: %+v", v)
	}
	f(rule)
}

func testUnreadable(t *testing.T, r previewRig) {
	withScenario(t, r, func(rule domain.PlacementRule) {
		vault := rule.Primary.Directories[0] + "/vault"
		r.sh("mkdir -p " + vault + "/inner && truncate -s 1M " + vault + "/inner/x && chmod 000 " + vault)
		defer r.cleanup("chmod 755 " + vault + " && rm -rf " + vault)
		var v *domain.PlacementPreview
		withoutDACOverride(t, func() { v = r.scan(rule) })
		if v.Complete || !findingHas(v.Blockers, "unreadable", "vault") || findingCount(v.Blockers, "unreadable") != 1 {
			t.Fatalf("unreadable subtree not reported as blocking: complete=%v blockers=%v", v.Complete, codes(v.Blockers))
		}
		if v.NextWrite != "blocked" {
			t.Fatalf("incomplete scan nextWrite = %q", v.NextWrite)
		}
		for _, b := range v.Branches {
			if b.Tier == "primary" && b.Files != 4 {
				t.Fatalf("files under the unreadable subtree were counted: %+v", b)
			}
		}
	})
}

func testLoopBacked(t *testing.T, r previewRig) {
	withScenario(t, r, func(rule domain.PlacementRule) {
		img := rule.Primary.Directories[0] + "/disk.img"
		r.file(img, 16)
		defer r.cleanup("rm " + img)
		loop := strings.TrimSpace(r.sh("losetup -f --show " + img))
		if loop == "" {
			t.Fatal("losetup attached no device")
		}
		defer r.cleanup("losetup -d " + loop)
		v := r.scan(rule)
		if findingCount(v.Skipped, "loop_backed") != 1 || !findingHas(v.Skipped, "loop_backed", "disk.img") {
			t.Fatalf("loop-backed file not skipped with its reason: %v", codes(v.Skipped))
		}
		if v.EligibleFiles != 1 || v.EligibleBytes != 10<<20 {
			t.Fatalf("loop-backed file counted as movable: eligible=%d/%d", v.EligibleFiles, v.EligibleBytes)
		}
	})
}

func testStoppedHolder(t *testing.T, r previewRig) {
	withScenario(t, r, func(rule domain.PlacementRule) {
		frozen := rule.Primary.Directories[0] + "/frozen"
		r.file(frozen, 4)
		defer r.cleanup("rm " + frozen)
		pid, stop := r.hold(frozen)
		defer stop()
		// A stopped process is still a writer the move may not race; it
		// must stay skipped exactly like the running holder.
		r.sh("kill -STOP " + strconv.Itoa(pid))
		if state := strings.TrimSpace(r.sh("cut -d' ' -f3 /proc/" + strconv.Itoa(pid) + "/stat")); state != "T" {
			t.Fatalf("holder not stopped: state %q", state)
		}
		v := r.scan(rule)
		if findingCount(v.Skipped, "open") != 2 || !findingHas(v.Skipped, "open", "frozen") {
			t.Fatalf("stopped writer not skipped as open: %v", codes(v.Skipped))
		}
		if v.EligibleFiles != 1 || v.EligibleBytes != 10<<20 {
			t.Fatalf("stopped-writer file counted as movable: eligible=%d/%d", v.EligibleFiles, v.EligibleBytes)
		}
	})
}

func testMounts(t *testing.T, r previewRig, nestedDev string) {
	withScenario(t, r, func(rule domain.PlacementRule) {
		dir := rule.Primary.Directories[0]
		// A nested mount: another real filesystem mounted inside the folder.
		r.mkfsLoop(nestedDev, "ext4", dir+"/mnt")
		defer r.cleanup("umount " + dir + "/mnt")
		r.sh("truncate -s 1M " + dir + "/mnt/inner.bin")
		// A bind mount inside the folder, from this very branch: the
		// device matches and only the mount identity tells it apart.
		r.sh("mkdir -p " + primBranch + "/bindsrc " + dir + "/bind && truncate -s 1M " + primBranch + "/bindsrc/bind.bin")
		r.sh("mount --bind " + primBranch + "/bindsrc " + dir + "/bind")
		defer r.cleanup("umount " + dir + "/bind && rm -rf " + primBranch + "/bindsrc " + dir + "/bind")
		v := r.scan(rule)
		if findingCount(v.Skipped, "nested_mount") != 2 || !findingHas(v.Skipped, "nested_mount", "mnt") || !findingHas(v.Skipped, "nested_mount", "bind") {
			t.Fatalf("nested/bind mounts not reported: %v", codes(v.Skipped))
		}
		if strings.Contains(fmt.Sprint(v), "inner.bin") || strings.Contains(fmt.Sprint(v), "bind.bin") {
			t.Fatalf("the walk traversed a mount: %+v", v)
		}
		for _, b := range v.Branches {
			if b.Tier == "primary" && b.Files != 4 {
				t.Fatalf("files below a mount were counted: %+v", b)
			}
		}
	})
}

func testSymlink(t *testing.T, r previewRig) {
	withScenario(t, r, func(rule domain.PlacementRule) {
		dir := rule.Primary.Directories[0]
		r.sh("ln -s /etc " + dir + "/escape && ln -s ../../../outside.bin " + dir + "/rel")
		defer r.cleanup("rm " + dir + "/escape " + dir + "/rel")
		v := r.scan(rule)
		if findingCount(v.Skipped, "symlink") != 2 || !findingHas(v.Skipped, "symlink", "escape") || !findingHas(v.Skipped, "symlink", "rel") {
			t.Fatalf("symlinks not skipped: %v", codes(v.Skipped))
		}
		// Never followed: nothing from /etc came back.
		for _, f := range append(append([]domain.PlacementFinding{}, v.Skipped...), v.Blockers...) {
			for _, e := range f.Examples {
				if strings.HasPrefix(e, "escape/") {
					t.Fatalf("a symlink out of the root was followed: %s", e)
				}
			}
		}
	})
}

// testBtrfsSubvolumes puts real Btrfs objects inside the folder the way a
// Btrfs host has them: a snapper-style .snapshots tree, a plain subvolume
// and a read-only snapshot, none of them mounted.
func testBtrfsSubvolumes(t *testing.T, r previewRig) {
	rule := r.rule()
	stop := r.fixture(rule)
	defer stop()
	dir := rule.Primary.Directories[0]
	r.sh("mkdir -p " + dir + "/.snapshots")
	r.sh("btrfs subvolume create " + dir + "/.snapshots/1 && truncate -s 1M " + dir + "/.snapshots/1/snapfile")
	r.sh("btrfs subvolume create " + dir + "/live && truncate -s 1M " + dir + "/live/in-subvol")
	r.sh("btrfs subvolume snapshot -r " + dir + "/live " + dir + "/ro-snap")
	defer r.cleanup("btrfs subvolume delete " + dir + "/.snapshots/1 " + dir + "/live " + dir + "/ro-snap && rmdir " + dir + "/.snapshots")
	v := r.scan(rule)
	if findingCount(v.Skipped, "snapshot") != 3 ||
		!findingHas(v.Skipped, "snapshot", ".snapshots") || !findingHas(v.Skipped, "snapshot", "live") || !findingHas(v.Skipped, "snapshot", "ro-snap") {
		t.Fatalf("Btrfs objects inside the folder not skipped with a reason: %v", codes(v.Skipped))
	}
	if v.EligibleFiles != 1 || v.EligibleBytes != 10<<20 || v.EmptyDirectories != 1 {
		t.Fatalf("Btrfs objects changed the counts: eligible=%d/%d empty=%d", v.EligibleFiles, v.EligibleBytes, v.EmptyDirectories)
	}
	wantFixture(t, v, 3)
}

// testTooLarge points the rule at a small destination that cannot fit a
// candidate: first-fit over the destination branches cannot place the
// file, so the plan is blocked.
func testTooLarge(t *testing.T, r previewRig, destDev string) {
	withScenario(t, r, func(rule domain.PlacementRule) {
		r.mkfsLoop(destDev, "ext4", destBranch)
		defer r.cleanup("umount " + destBranch)
		dest := destBranch + "/imports"
		r.sh("mkdir -p " + dest)
		free := branchFree(t, dest)
		r.sh("head -c " + strconv.FormatInt(free-44<<20, 10) + " /dev/zero > " + dest + "/filler")
		rule.Secondary = &domain.PlacementTier{Directories: []string{dest}, ReserveBytes: 16 << 20}
		r.file(rule.Primary.Directories[0]+"/big.bin", 60)
		v := r.scan(rule)
		if findingCount(v.Blockers, "insufficient_space") != 1 || v.NextWrite != "blocked" {
			t.Fatalf("a 60 MiB file fit a ~28 MiB destination: blockers=%v next=%s", codes(v.Blockers), v.NextWrite)
		}
		if b := v.Branches[1]; b.FreeBytes >= 60<<20 {
			t.Fatalf("destination free space not real: %+v", b)
		}
	})
}

// testFixedPolicy: direction off makes nothing eligible, yet data on a
// tier is still reported.
func testFixedPolicy(t *testing.T, r previewRig) {
	rule := r.rule()
	rule.Direction = "off"
	stop := r.fixture(rule)
	defer stop()
	v := r.scan(rule)
	if !v.Complete || len(v.Blockers) != 0 {
		t.Fatalf("fixed policy blocked: %v", codes(v.Blockers))
	}
	if v.EligibleFiles != 0 || v.EligibleBytes != 0 {
		t.Fatalf("fixed policy returned eligible files: %d/%d", v.EligibleFiles, v.EligibleBytes)
	}
	if len(v.Branches) != 2 {
		t.Fatalf("branches: %+v", v.Branches)
	}
	sec := map[string]int64{}
	for _, b := range v.Branches {
		if b.Tier == "secondary" {
			sec = map[string]int64{"files": int64(b.Files), "bytes": b.LogicalBytes}
		}
	}
	if sec["files"] != 1 || sec["bytes"] != 8<<20 {
		t.Fatalf("fixed policy hid the secondary tier: %v", sec)
	}
	if v.EmptyDirectories != 1 || findingCount(v.Skipped, "open") != 1 {
		t.Fatalf("fixed policy lost findings: empty=%d skipped=%v", v.EmptyDirectories, codes(v.Skipped))
	}
}

func branchFree(t *testing.T, dir string) int64 {
	t.Helper()
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		t.Fatal(err)
	}
	return int64(fs.Bavail) * fs.Bsize
}
