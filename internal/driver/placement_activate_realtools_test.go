//go:build realtools

package driver

// Activates a saved placement rule on a real machine, end to end: two real
// disks mounted as tiers, the real plan builder reading their real ids,
// systemd bringing the view up from the fstab line the plan wrote, the view
// serving files to the primary branch, and the undo steps cleaning up after a
// plan that could not finish. This changes the machine it runs on: run it
// only as root in the Debian 13 test VM, over two of its spare disks, with
// test/placement_activate_realtools.sh, which mounts the disks and wipes them
// again. It needs:
//
//	DISKYARD_ACT_PRIMARY=/mnt/dyact1/imports DISKYARD_ACT_SECONDARY=/mnt/dyact2/imports
//
// pointing at folders already made on the two mounted spare disks.

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

const (
	actClient = "/srv/dyact-view"
	actRuleID = "dyact1"
)

func actSh(t *testing.T, cmd string) string {
	t.Helper()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
	return string(out)
}

func actRule(primary, secondary string) domain.PlacementRule {
	return domain.PlacementRule{
		ClientPath: actClient,
		Primary:    domain.PlacementTier{Directories: []string{primary}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{secondary}, ReserveBytes: 16 << 20},
		Direction:  "off",
	}
}

func TestRealPlacementActivate(t *testing.T) {
	primary := os.Getenv("DISKYARD_ACT_PRIMARY")
	secondary := os.Getenv("DISKYARD_ACT_SECONDARY")
	if primary == "" || secondary == "" {
		t.Skip("DISKYARD_ACT_PRIMARY and DISKYARD_ACT_SECONDARY must name folders on two mounted disks")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("this machine does not run systemd, which is what activates a placement")
	}
	ctx := context.Background()
	h := NewLinux()
	unit := systemdUnitPath(actClient) + ".mount"
	t.Cleanup(func() {
		actSh(t, `systemctl stop '`+unit+`' 2>/dev/null; sed -i '/placement-`+actRuleID+`/d' /etc/fstab; systemctl daemon-reload; rmdir `+actClient+` 2>/dev/null; true`)
	})

	rule := actRule(primary, secondary)
	req := domain.StorageOpRequest{Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{Proposed: &rule, RuleID: actRuleID, Revision: 1}}

	// --- the plan, read from the real machine ---
	p, err := h.PlanStorageOp(ctx, req)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if p.ConfirmPhrase != "activate "+actClient {
		t.Errorf("confirm phrase: %q", p.ConfirmPhrase)
	}
	var sawUnit, sawVerify bool
	for _, s := range p.Steps {
		if s.Program == "systemctl" && len(s.Args) == 2 && s.Args[0] == "start" && s.Args[1] == unit {
			sawUnit = true
		}
		if s.Op == "verifyview" {
			sawVerify = true
		}
	}
	if !sawUnit {
		t.Errorf("the plan does not start the mount unit through systemd:\n%s", script(p))
	}
	if !sawVerify {
		t.Error("the plan does not end by verifying the view")
	}
	// The approved assignments are the real ids: the UUIDs blkid finds on the
	// two disks are exactly what the plan recorded.
	if len(p.ApprovedAssignments) != 2 {
		t.Fatalf("approved assignments: %+v", p.ApprovedAssignments)
	}
	for i, dir := range []string{primary, secondary} {
		a := p.ApprovedAssignments[i]
		mp := strings.TrimSuffix(dir, "/imports")
		want := strings.TrimSpace(actSh(t, "blkid -s UUID -o value \"$(findmnt -n -o SOURCE "+mp+")\""))
		if a.DirPath != dir || a.FSUUID == "" || a.FSUUID != want {
			t.Errorf("assignment %d: %+v, want the filesystem blkid calls %s", i, a, want)
		}
		if len(a.Members) == 0 || a.Members[0].Serial == "" || a.Members[0].SizeBytes == 0 {
			t.Errorf("assignment %d records no hardware: %+v", i, a)
		}
	}

	// --- running it really brings the view up ---
	var log strings.Builder
	if err := h.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}, &log); err != nil {
		t.Fatalf("execute: %v\n%s", err, log.String())
	}
	t.Logf("activation log:\n%s", log.String())
	fstype := strings.TrimSpace(actSh(t, "findmnt -n -o FSTYPE "+actClient))
	source := strings.TrimSpace(actSh(t, "findmnt -n -o SOURCE "+actClient))
	if fstype != "fuse.mergerfs" || source != "placement-"+actRuleID {
		t.Errorf("the view mounted as %s from %s", fstype, source)
	}
	if !strings.Contains(actSh(t, "cat /etc/fstab"), "placement-"+actRuleID) {
		t.Error("the fstab line for the view is not there; it will not come back at boot")
	}
	branches, err := mergerfsBranches(actClient)
	if err != nil || strings.Join(branches, ":") != primary+":"+secondary {
		t.Errorf("the view serves branches %v (%v)", branches, err)
	}

	// --- and the view works ---
	os.WriteFile(actClient+"/probe.bin", []byte(strings.Repeat("x", 4096)), 0o644)
	if _, err := os.Stat(primary + "/probe.bin"); err != nil {
		t.Errorf("a new file did not land on the primary branch: %v", err)
	}
	os.Remove(actClient + "/probe.bin")

	// A rule recorded active whose view is mounted is not a finding; after
	// the mount goes away while the record stays active, it is.
	recs := []PlacementActivationRecord{{ID: actRuleID, State: "active", Rule: rule}}
	if got := PlacementActivationFindings(recs, actSh(t, "cat /proc/mounts")); len(got) != 0 {
		t.Errorf("a working placement was reported: %v", got)
	}
	actSh(t, "systemctl stop '"+unit+"'")
	if got := PlacementActivationFindings(recs, actSh(t, "cat /proc/mounts")); len(got) != 1 || !strings.Contains(got[0], "not serving") {
		t.Errorf("a lost mount was not reported: %v", got)
	}

	// --- a run that cannot finish undoes what it did ---
	// The fstab line is gone and the unit forgotten; the mount point cannot
	// be made because its parent is set immutable, so the plan fails at its
	// first step and the machine must be left as it was found.
	actSh(t, `systemctl stop '`+unit+`' 2>/dev/null; sed -i '/placement-`+actRuleID+`/d' /etc/fstab && systemctl daemon-reload && rmdir `+actClient+` && chattr +i /srv`)
	defer actSh(t, "chattr -i /srv")
	p2, err := h.PlanStorageOp(ctx, req)
	if err != nil {
		t.Fatalf("plan after the machine changed: %v", err)
	}
	var log2 strings.Builder
	err = h.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: p2.PlanID, ConfirmPhrase: p2.ConfirmPhrase}, &log2)
	if err == nil {
		t.Fatal("the run succeeded although the mount point could not be made")
	}
	t.Logf("interrupted run log:\n%s", log2.String())
	if !strings.Contains(log2.String(), "Taking back") {
		t.Error("the failed run did not try to take back what it had done")
	}
	if strings.Contains(actSh(t, "cat /etc/fstab"), "placement-"+actRuleID) {
		t.Error("the failed run left its fstab line behind")
	}
	if st, err := os.Stat(actClient); err == nil && st.IsDir() {
		t.Error("the failed run left the view folder behind")
	}

	// A second activation of the same rule on the same machine starts clean:
	// nothing of the first run is in the way.
	p3, err := h.PlanStorageOp(ctx, req)
	if err != nil {
		t.Fatalf("plan for a fresh activation: %v\n%s", err, actSh(t, "grep -c placement- /etc/fstab; findmnt "+actClient))
	}
	if len(p3.Steps) == 0 {
		t.Fatal("no steps for a fresh activation")
	}
}
