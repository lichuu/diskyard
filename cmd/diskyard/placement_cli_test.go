package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

// `diskyard storage folder ...` changes nothing on disk: it drives the API's
// own routes in this process, so a saved draft lands in the database with the
// console's validation, its revision rule and its audit entry.
func TestStorageFolderDraftLifecycleThroughCLI(t *testing.T) {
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
	writeRule := func(clientPath string) {
		raw := `{"clientPath":"` + clientPath + `","primary":{"directories":["/mnt/fast/imports"],"reserveBytes":16777216},"direction":"off"}`
		if err := os.WriteFile(rulePath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// save creates a draft.
	writeRule("/srv/imports")
	out, err := runRootCmd(t, root, "storage", "folder", "save", rulePath)
	if err != nil {
		t.Fatalf("save: %v (%s)", err, out)
	}
	var rec store.PlacementRuleRecord
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatalf("save output: %v (%s)", err, out)
	}
	if rec.ID == "" || rec.Revision != 1 || rec.State != "draft" {
		t.Fatalf("saved record: %+v", rec)
	}

	// list shows it.
	out, err = runRootCmd(t, root, "storage", "folder", "list")
	if err != nil || !strings.Contains(out, rec.ID) {
		t.Fatalf("list: %v (%s)", err, out)
	}

	// Editing at a stale revision is refused with the route's message.
	writeRule("/srv/imports2")
	empty := filepath.Join(t.TempDir(), "null.json")
	if err := os.WriteFile(empty, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runRootCmd(t, root, "storage", "folder", "save", empty, "--id", rec.ID, "--revision", "1"); err == nil || !strings.Contains(err.Error(), "holds no rule") {
		t.Errorf("a file without a rule: %v %s", err, out)
	}
	if out, err := runRootCmd(t, root, "storage", "folder", "save", rulePath, "--id", rec.ID, "--revision", "9"); err == nil ||
		!strings.Contains(err.Error(), "changed since you read it") {
		t.Fatalf("stale save: err=%v (%s)", err, out)
	}
	// At the live revision it lands.
	out, err = runRootCmd(t, root, "storage", "folder", "save", rulePath, "--id", rec.ID, "--revision", "1")
	if err != nil {
		t.Fatalf("save edit: %v (%s)", err, out)
	}
	if err := json.Unmarshal([]byte(out), &rec); err != nil || rec.Revision != 2 || rec.Rule.ClientPath != "/srv/imports2" {
		t.Fatalf("edited record: %+v err=%v", rec, err)
	}

	// A rule outside the share roots is refused the same way the API refuses it.
	writeRule("/opt/outside")
	if out, err := runRootCmd(t, root, "storage", "folder", "save", rulePath); err == nil || !strings.Contains(err.Error(), "share roots") {
		t.Fatalf("outside roots: err=%v (%s)", err, out)
	}

	// delete needs the live revision.
	if _, err := runRootCmd(t, root, "storage", "folder", "delete", rec.ID, "--revision", "1"); err == nil {
		t.Fatal("delete at a stale revision succeeded")
	}
	if _, err := runRootCmd(t, root, "storage", "folder", "delete", rec.ID); err == nil {
		t.Fatal("delete without --revision succeeded")
	}
	if out, err := runRootCmd(t, root, "storage", "folder", "delete", rec.ID, "--revision", "2"); err != nil {
		t.Fatalf("delete: %v (%s)", err, out)
	}
	st, err := op.openStore()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rules, err := st.ListPlacementRules(context.Background())
	if err != nil || len(rules) != 0 {
		t.Fatalf("rules after delete: %+v err=%v", rules, err)
	}
	entries, err := st.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	var audited int
	for _, e := range entries {
		if strings.HasPrefix(e.Action, "placement.") {
			audited++
		}
	}
	if audited < 4 {
		t.Fatalf("mutations were not audited: %+v", entries)
	}
}
