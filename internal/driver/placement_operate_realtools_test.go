//go:build realtools

package driver

// Drains and detaches an active placement rule on a real machine: two real
// disks as tiers, the view activated by the real plan, files on both tiers,
// a detach refused because it would hide files, a drain after which a new
// file lands on the kept tier while an old file is still edited where it is,
// a detach whose step fails and whose undo puts the view back, and finally a
// detach that leaves the client path serving every file from the kept
// branch, with the view and its fstab line gone. This changes the machine it
// runs on: run it only as root in the Debian 13 test VM with
// test/placement_detach_realtools.sh, which mounts two spare disks and wipes
// them again. It needs:
//
//	DISKYARD_DET_PRIMARY=/mnt/dydet1/imports DISKYARD_DET_SECONDARY=/mnt/dydet2/imports

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

const (
	detClient = "/srv/dydet-view"
	detRuleID = "dydet1"
)

// runPlan plans req on h and executes it, returning the run's log and error.
func runPlan(t *testing.T, h *LinuxHost, req domain.StorageOpRequest) (domain.StoragePlan, string, error) {
	t.Helper()
	ctx := context.Background()
	p, err := h.PlanStorageOp(ctx, req)
	if err != nil {
		return p, "", err
	}
	var log strings.Builder
	err = h.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}, &log)
	return p, log.String(), err
}

func readBack(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func TestRealPlacementDrainAndDetach(t *testing.T) {
	primary := os.Getenv("DISKYARD_DET_PRIMARY")
	secondary := os.Getenv("DISKYARD_DET_SECONDARY")
	if primary == "" || secondary == "" {
		t.Skip("DISKYARD_DET_PRIMARY and DISKYARD_DET_SECONDARY must name folders on two mounted disks")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("this machine does not run systemd")
	}
	h := NewLinux()
	h.UseStateDir(t.TempDir())
	unit := systemdUnitPath(detClient) + ".mount"
	t.Cleanup(func() {
		actSh(t, `chattr -i /etc/fstab 2>/dev/null; systemctl stop '`+unit+`' 2>/dev/null; sed -i '\#`+detClient+` #d' /etc/fstab; systemctl daemon-reload; rmdir `+detClient+` 2>/dev/null; true`)
	})

	rule := domain.PlacementRule{
		ClientPath: detClient,
		Primary:    domain.PlacementTier{Directories: []string{primary}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{secondary}, ReserveBytes: 16 << 20},
		Direction:  "off",
	}

	// --- activate, as the folder screen will ---
	act, log, err := runPlan(t, h, domain.StorageOpRequest{Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{Proposed: &rule, RuleID: detRuleID, Revision: 1}})
	if err != nil {
		t.Fatalf("activate: %v\n%s", err, log)
	}
	saved := &domain.SavedPlacement{State: "active", Rule: rule, ApprovedAssignments: act.ApprovedAssignments}
	req := func(action string) domain.StorageOpRequest {
		q := &domain.PlacementRequest{RuleID: detRuleID, Revision: 2, Saved: saved}
		if action == "drain" {
			q.KeepTier = "secondary"
		}
		return domain.StorageOpRequest{Kind: "placement", Action: action, Placement: q}
	}

	// Files on both tiers: one written through the view (it lands on the
	// primary), one already archived on the secondary.
	if err := os.WriteFile(detClient+"/a.txt", []byte("first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	actSh(t, "mkdir -p "+secondary+"/old && printf archived > "+secondary+"/old/one.bin")
	if _, err := os.Stat(primary + "/a.txt"); err != nil {
		t.Fatalf("a.txt did not land on the primary: %v", err)
	}
	if readBack(t, detClient+"/old/one.bin") != "archived" {
		t.Fatal("the archived file is not visible through the view")
	}

	// --- detach is refused and names what it would hide ---
	_, err = h.PlanStorageOp(context.Background(), req("detach"))
	if err == nil {
		t.Fatal("detach of a split folder was planned")
	}
	t.Logf("detach of a split folder: %v", err)
	if !strings.Contains(err.Error(), "would no longer be visible") || !strings.Contains(err.Error(), "old/one.bin") {
		t.Errorf("the refusal does not name the hidden file: %v", err)
	}

	// --- drain to the secondary: new files go there only ---
	dp, log, err := runPlan(t, h, req("drain"))
	if err != nil {
		t.Fatalf("drain: %v\n%s", err, log)
	}
	t.Logf("drain plan warnings: %v", dp.Warnings)
	if !strings.Contains(strings.Join(dp.Warnings, "\n"), "still holds 1 files") || !strings.Contains(strings.Join(dp.Warnings, "\n"), "a.txt") {
		t.Errorf("the drain does not report what remains on the primary: %v", dp.Warnings)
	}
	entries, err := mergerfsBranchEntries(detClient)
	t.Logf("control file after drain: %v (%v)", entries, err)
	if err != nil || len(entries) != 2 || !strings.HasPrefix(entries[0], primary+"=NC") || !strings.HasPrefix(entries[1], secondary+"=RW") {
		t.Errorf("the running view is not draining: %v %v", entries, err)
	}
	if !strings.Contains(actSh(t, "cat /etc/fstab"), primary+"=NC:"+secondary+" "+detClient+" ") {
		t.Errorf("the fstab line was not rewritten:\n%s", actSh(t, "grep "+detClient+" /etc/fstab"))
	}
	if err := os.WriteFile(detClient+"/new.txt", []byte("new\n"), 0o644); err != nil {
		t.Fatalf("write through the drained view: %v", err)
	}
	if _, err := os.Stat(secondary + "/new.txt"); err != nil {
		t.Errorf("a new file did not land on the kept tier: %v", err)
	}
	if _, err := os.Stat(primary + "/new.txt"); err == nil {
		t.Error("a new file landed on the departing tier")
	}
	f, err := os.OpenFile(detClient+"/a.txt", os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open an old file for edit: %v", err)
	}
	_, _ = f.WriteString("edited\n")
	f.Close()
	if readBack(t, primary+"/a.txt") != "first\nedited\n" {
		t.Error("an edit of an old file did not stay on its branch")
	}

	saved.State, saved.KeepTier = "draining", "secondary"
	recs := []PlacementActivationRecord{{ID: detRuleID, State: "draining", KeepTier: "secondary", Rule: rule}}
	mounts := actSh(t, "cat /proc/mounts")
	if got := PlacementViewFindings(recs, mounts, mergerfsBranchEntries); len(got) != 0 {
		t.Errorf("a correctly draining view was reported: %v", got)
	}
	recs[0].State, recs[0].KeepTier = "active", ""
	if got := PlacementViewFindings(recs, mounts, mergerfsBranchEntries); len(got) != 1 {
		t.Errorf("a view serving other modes than recorded was not reported: %v", got)
	} else {
		t.Logf("finding for a mismatched record: %s", got[0])
	}

	// --- still refused while the departing tier holds a file ---
	if _, err := h.PlanStorageOp(context.Background(), req("detach")); err == nil || !strings.Contains(err.Error(), "a.txt") {
		t.Fatalf("detach with a.txt still on the primary: %v", err)
	}

	// Empty the departing tier by hand (the mover's job, not this test's
	// subject).
	actSh(t, "cp -a "+primary+"/a.txt "+secondary+"/a.txt && rm "+primary+"/a.txt")

	// --- a detach whose step fails puts the view back ---
	// /etc/fstab cannot be rewritten while it is immutable, so the run stops
	// after it has taken the view off, and the undo must bring it back.
	actSh(t, "chattr +i /etc/fstab")
	_, log, err = runPlan(t, h, req("detach"))
	actSh(t, "chattr -i /etc/fstab")
	if err == nil {
		t.Fatal("the detach succeeded although /etc/fstab could not be changed")
	}
	t.Logf("failed detach: %v\n%s", err, log)
	if !strings.Contains(log, "Take the view off") || !strings.Contains(log, "Taking back") || strings.Contains(log, "could not take back") {
		t.Errorf("the undo did not run cleanly:\n%s", log)
	}
	if fs := strings.TrimSpace(actSh(t, "findmnt -n -o FSTYPE "+detClient)); fs != "fuse.mergerfs" {
		t.Errorf("after the failed detach %s is %q, not the view", detClient, fs)
	}
	if entries, err := mergerfsBranchEntries(detClient); err != nil || !strings.HasPrefix(entries[0], primary+"=NC") {
		t.Errorf("the restored view is not draining as before: %v %v", entries, err)
	}
	for _, name := range []string{"a.txt", "old/one.bin", "new.txt"} {
		if _, err := os.Stat(filepath.Join(detClient, name)); err != nil {
			t.Errorf("%s is not visible through the restored view: %v", name, err)
		}
	}

	// --- the detach that works ---
	_, log, err = runPlan(t, h, req("detach"))
	if err != nil {
		t.Fatalf("detach: %v\n%s", err, log)
	}
	t.Logf("detach log:\n%s", log)
	fstab := actSh(t, "cat /etc/fstab")
	if strings.Contains(fstab, "placement-"+detRuleID) {
		t.Error("the view's fstab line is still there")
	}
	if !strings.Contains(fstab, secondary+" "+detClient+" none bind,") {
		t.Errorf("no bind line for the kept branch:\n%s", fstab)
	}
	if fs := strings.TrimSpace(actSh(t, "findmnt -n -o FSTYPE "+detClient)); fs == "fuse.mergerfs" || fs == "" {
		t.Errorf("%s is mounted as %q", detClient, fs)
	}
	if strings.Contains(actSh(t, "findmnt -rn -t fuse.mergerfs -o SOURCE || true"), "placement-"+detRuleID) {
		t.Error("the view is still mounted somewhere")
	}
	want := map[string]string{"a.txt": "first\nedited\n", "old/one.bin": "archived", "new.txt": "new\n"}
	for name, content := range want {
		if got := readBack(t, filepath.Join(detClient, name)); got != content {
			t.Errorf("%s reads %q at the client path, want %q", name, got, content)
		}
	}
	if err := verifyPlacementBind(detClient, secondary); err != nil {
		t.Errorf("the client path is not the kept branch: %v", err)
	}
	// It comes back from fstab as systemd mounts it.
	actSh(t, "systemctl stop '"+unit+"' && systemctl start '"+unit+"'")
	if got := readBack(t, detClient+"/old/one.bin"); got != "archived" {
		t.Errorf("after a remount from fstab: %q", got)
	}
}
