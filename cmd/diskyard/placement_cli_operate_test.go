package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

// The CLI's pause and resume change only the saved rule's state, at the
// revision rule. Move, drain and detach are plan-based, and the demo machine
// refuses all three honestly: it cannot read saved placement rules, and it
// mounts no view to move, drain or detach.
func TestStorageFolderOperateThroughCLI(t *testing.T) {
	dir := t.TempDir()
	op := cliOpener{
		openStore: func() (*store.Store, error) {
			return store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
		},
		openAll: func() (*store.Store, driver.Host, error) {
			st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
			if err != nil {
				return nil, nil, err
			}
			return st, driver.NewMock(), nil
		},
	}
	t.Cleanup(closeLocalTransports)
	root := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
	registerOperationalCommands(root, op)

	rulePath := filepath.Join(dir, "rule.json")
	raw := `{"clientPath":"/srv/imports","primary":{"directories":["/mnt/tank/imports"],"reserveBytes":16777216},"secondary":{"directories":["/mnt/disk1/imports"],"reserveBytes":16777216},"direction":"off"}`
	if err := os.WriteFile(rulePath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runRootCmd(t, root, "storage", "folder", "save", rulePath)
	if err != nil {
		t.Fatalf("save: %v (%s)", err, out)
	}
	var saved store.PlacementRuleRecord
	if err := json.Unmarshal([]byte(out), &saved); err != nil {
		t.Fatalf("save output: %v (%s)", out, err)
	}

	// Activate through the store so the rule has recorded storage: pause
	// needs it, and the plan-based actions resolve the saved rule from the
	// store's own records.
	st, err := op.openStore()
	if err != nil {
		t.Fatal(err)
	}
	active, err := st.ActivatePlacementRule(context.Background(), saved.ID, saved.Revision, []domain.ApprovedAssignment{
		{DirPath: "/mnt/tank/imports", FSType: "zfs", DatasetID: "ds-1"},
		{DirPath: "/mnt/disk1/imports", FSType: "ext4", FSUUID: "fs-1"},
	})
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if active.State != "active" {
		t.Fatalf("after activation the rule is %q", active.State)
	}
	_ = st.Close()

	// Pause and resume need the revision the rule was read at.
	if _, err := runRootCmd(t, root, "storage", "folder", "pause", active.ID); err == nil {
		t.Error("pause without --revision ran")
	}
	if out, err := runRootCmd(t, root, "storage", "folder", "pause", active.ID, "--revision", "1"); err == nil || !strings.Contains(err.Error(), "changed since you read it") {
		t.Errorf("pause at a stale revision: err=%v (%s)", err, out)
	}
	out, err = runRootCmd(t, root, "storage", "folder", "pause", active.ID, "--revision", "2")
	if err != nil {
		t.Fatalf("pause: %v (%s)", err, out)
	}
	var paused store.PlacementRuleRecord
	if err := json.Unmarshal([]byte(out), &paused); err != nil {
		t.Fatalf("pause output: %v (%s)", out, err)
	}
	if paused.State != "paused" || paused.Revision != 3 {
		t.Errorf("paused rule: %+v", paused)
	}
	out, err = runRootCmd(t, root, "storage", "folder", "resume", active.ID, "--revision", "3")
	if err != nil {
		t.Fatalf("resume: %v (%s)", err, out)
	}
	var resumed store.PlacementRuleRecord
	if err := json.Unmarshal([]byte(out), &resumed); err != nil {
		t.Fatalf("resume output: %v (%s)", out, err)
	}
	if resumed.State != "active" || resumed.Revision != 4 {
		t.Errorf("resumed rule: %+v", resumed)
	}
	if out, err := runRootCmd(t, root, "storage", "folder", "resume", active.ID, "--revision", "3"); err == nil || !strings.Contains(err.Error(), "changed since you read it") {
		t.Errorf("resume at a stale revision: err=%v (%s)", err, out)
	}

	// A move closes the folder and disconnects its shares' clients: the CLI
	// refuses it without that consent, whatever the revision.
	if out, err := runRootCmd(t, root, "storage", "folder", "move", active.ID, "--revision", "4"); err == nil || !strings.Contains(err.Error(), "--close-folder") {
		t.Errorf("move without the consent flag: err=%v (%s)", err, out)
	}
	// With consent, the demo machine refuses the plan itself: it cannot read
	// saved placement rules and the storage under them.
	if out, err := runRootCmd(t, root, "storage", "folder", "move", active.ID, "--revision", "4", "--close-folder", "--confirm", "move /srv/imports"); err == nil || !strings.Contains(err.Error(), "cannot move files") {
		t.Errorf("demo move: err=%v (%s)", err, out)
	}

	// Drain needs the tier that keeps new files.
	if out, err := runRootCmd(t, root, "storage", "folder", "drain", active.ID, "--revision", "4"); err == nil || !strings.Contains(err.Error(), "--keep") {
		t.Errorf("drain without --keep: err=%v (%s)", err, out)
	}
	if out, err := runRootCmd(t, root, "storage", "folder", "drain", active.ID, "--revision", "4", "--keep", "both"); err == nil || !strings.Contains(err.Error(), "--keep") {
		t.Errorf("drain with a tier that is not one: err=%v (%s)", err, out)
	}
	// With a real tier, the demo machine refuses: it mounts no view.
	if out, err := runRootCmd(t, root, "storage", "folder", "drain", active.ID, "--revision", "4", "--keep", "secondary", "--confirm", "drain /srv/imports"); err == nil || !strings.Contains(err.Error(), "no view is mounted") {
		t.Errorf("demo drain: err=%v (%s)", err, out)
	}

	// Detach likewise needs a view the demo machine does not have.
	if out, err := runRootCmd(t, root, "storage", "folder", "detach", active.ID, "--revision", "4", "--confirm", "detach /srv/imports"); err == nil || !strings.Contains(err.Error(), "no view is mounted") {
		t.Errorf("demo detach: err=%v (%s)", err, out)
	}

	// Pause and resume went through the route's own audited calls.
	st2, err := op.openStore()
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	entries, err := st2.ListAudit(context.Background(), 50)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	var sawPause, sawResume bool
	for _, e := range entries {
		sawPause = sawPause || e.Action == "placement.pause"
		sawResume = sawResume || e.Action == "placement.resume"
	}
	if !sawPause || !sawResume {
		t.Errorf("audit lacks a pause or resume entry: %+v", entries)
	}
}
