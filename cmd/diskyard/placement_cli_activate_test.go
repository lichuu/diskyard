package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

// `diskyard storage folder activate` plans the saved rule the server loads
// itself, confirms with the plan's own phrase, runs it and follows the
// operation to its end. On the demo machine the verification step cannot
// check a view the machine cannot mount, so the activation honestly ends
// failed and the rule stays a draft.
func TestStorageFolderActivateThroughCLI(t *testing.T) {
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
	var rec store.PlacementRuleRecord
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatalf("save output: %v (%s)", out, err)
	}

	// A stale revision is refused before anything runs.
	if out, err := runRootCmd(t, root, "storage", "folder", "activate", rec.ID, "--revision", "9",
		"--confirm", "activate /srv/imports"); err == nil || !strings.Contains(err.Error(), "changed since you read it") {
		t.Fatalf("stale activate: err=%v (%s)", err, out)
	}
	// An unknown rule is refused too.
	if out, err := runRootCmd(t, root, "storage", "folder", "activate", "pl_nosuchrule", "--revision", "1",
		"--confirm", "activate /srv/imports"); err == nil || !strings.Contains(err.Error(), "folder rule not found") {
		t.Fatalf("unknown rule: err=%v (%s)", err, out)
	}

	// A wrong phrase starts nothing.
	if out, err := runRootCmd(t, root, "storage", "folder", "activate", rec.ID, "--revision", "1", "--confirm", "nope"); err == nil ||
		!strings.Contains(err.Error(), "nothing was started") {
		t.Fatalf("wrong phrase: err=%v (%s)", err, out)
	}

	// The real activation: the demo machine plans it, runs it, and its
	// verification step says it cannot check a view it cannot mount. The
	// operation carried the rule and the approved storage; the rule stays a
	// draft at the revision it was planned at.
	out, err = runRootCmd(t, root, "storage", "folder", "activate", rec.ID, "--revision", "1",
		"--confirm", "activate /srv/imports")
	if err == nil || !strings.Contains(err.Error(), "cannot be verified") {
		t.Fatalf("activate: err=%v (%s)", err, out)
	}
	var result struct {
		Operation struct {
			Status    string `json:"status"`
			Result    string `json:"result"`
			Placement *struct {
				RuleID   string `json:"ruleId"`
				Revision int64  `json:"revision"`
			} `json:"placement"`
		} `json:"operation"`
		Rule struct {
			ID       string `json:"id"`
			State    string `json:"state"`
			Revision int64  `json:"revision"`
		} `json:"rule"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("output %q: %v", out, err)
	}
	if result.Operation.Status != "failed" || !strings.Contains(result.Operation.Result, "cannot be verified") {
		t.Fatalf("operation: %+v", result.Operation)
	}
	if result.Operation.Placement == nil || result.Operation.Placement.RuleID != rec.ID || result.Operation.Placement.Revision != 1 {
		t.Fatalf("operation did not carry the rule: %+v", result.Operation.Placement)
	}
	if result.Rule.State != "draft" || result.Rule.Revision != 1 {
		t.Fatalf("rule after a failed activation: %+v", result.Rule)
	}
}
