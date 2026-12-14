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

// A rule's scheduled move from the CLI: made with schedule, listed, run as
// its schedule would run it, shown in history, and removed with unschedule.
func TestStorageFolderScheduleThroughCLI(t *testing.T) {
	dir := t.TempDir()
	open := func() (*store.Store, error) {
		return store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	}
	op := cliOpener{
		openStore: open,
		openAll: func() (*store.Store, driver.Host, error) {
			st, err := open()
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
	raw := `{"clientPath":"/srv/imports","primary":{"directories":["/mnt/tank/imports"],"reserveBytes":16777216},"secondary":{"directories":["/mnt/disk1/imports"],"reserveBytes":16777216},"direction":"to_secondary"}`
	if err := os.WriteFile(rulePath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runRootCmd(t, root, "storage", "folder", "save", rulePath)
	if err != nil {
		t.Fatalf("save: %v (%s)", err, out)
	}
	var saved store.PlacementRuleRecord
	if err := json.Unmarshal([]byte(out), &saved); err != nil {
		t.Fatalf("save output: %v (%s)", err, out)
	}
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
	if _, err := st.PausePlacementRule(context.Background(), active.ID, active.Revision); err != nil {
		t.Fatalf("pause: %v", err)
	}
	_ = st.Close()

	if out, err := runRootCmd(t, root, "storage", "folder", "schedule", "pl-nope", "0 3 * * *"); err == nil || !strings.Contains(err.Error(), "no folder rule") {
		t.Errorf("schedule of a missing rule: err=%v (%s)", err, out)
	}
	out, err = runRootCmd(t, root, "storage", "folder", "schedule", active.ID, "0 3 * * *", "--min-age-hours", "24")
	if err != nil {
		t.Fatalf("schedule: %v (%s)", err, out)
	}
	var job domain.Job
	if err := json.Unmarshal([]byte(out), &job); err != nil {
		t.Fatalf("schedule output: %v (%s)", err, out)
	}
	var spec struct {
		RuleID      string `json:"ruleId"`
		MinAgeHours int    `json:"minAgeHours"`
	}
	_ = json.Unmarshal(job.Spec, &spec)
	if job.Kind != "placement.move" || job.Name != "Move finished files in /srv/imports" || job.Schedule != "0 3 * * *" ||
		spec.RuleID != active.ID || spec.MinAgeHours != 24 {
		t.Fatalf("scheduled job: %+v %s", job, job.Spec)
	}
	out, err = runRootCmd(t, root, "storage", "folder", "schedules", active.ID)
	if err != nil || !strings.Contains(out, job.ID) {
		t.Fatalf("schedules: %v (%s)", err, out)
	}

	// Consent to close the folder is given with --close-folder and recorded in
	// the name of whoever ran the command; --stop-nfs-v3 alone is refused.
	if out, err := runRootCmd(t, root, "storage", "folder", "schedule", active.ID, "0 4 * * *", "--stop-nfs-v3"); err == nil || !strings.Contains(err.Error(), "--close-folder") {
		t.Errorf("--stop-nfs-v3 alone: err=%v (%s)", err, out)
	}
	out, err = runRootCmd(t, root, "storage", "folder", "schedule", active.ID, "0 4 * * *", "--name", "Close and move", "--close-folder", "--stop-nfs-v3")
	if err != nil {
		t.Fatalf("schedule --close-folder: %v (%s)", err, out)
	}
	var closing domain.Job
	_ = json.Unmarshal([]byte(out), &closing)
	var consent struct {
		CloseFolder bool   `json:"closeFolder"`
		StopNFSv3   bool   `json:"stopNfsV3"`
		ConsentBy   string `json:"consentBy"`
		ConsentAt   string `json:"consentAt"`
	}
	_ = json.Unmarshal(closing.Spec, &consent)
	if !consent.CloseFolder || !consent.StopNFSv3 || consent.ConsentBy != cliActor() || consent.ConsentAt == "" {
		t.Fatalf("closing job: %s", closing.Spec)
	}

	// The rule is paused: the run is skipped, which is not a failure.
	out, err = runRootCmd(t, root, "storage", "folder", "run-schedule", job.ID)
	if err != nil {
		t.Fatalf("run-schedule: %v (%s)", err, out)
	}
	var run domain.JobRun
	if err := json.Unmarshal([]byte(out), &run); err != nil {
		t.Fatalf("run output: %v (%s)", err, out)
	}
	if run.Status != "ok" || !strings.Contains(run.Summary, "is paused") {
		t.Fatalf("run of a paused rule: %+v", run)
	}
	out, err = runRootCmd(t, root, "storage", "folder", "history", active.ID)
	if err != nil || !strings.Contains(out, run.ID) {
		t.Fatalf("history: %v (%s)", err, out)
	}

	out, err = runRootCmd(t, root, "storage", "folder", "unschedule", active.ID)
	if err != nil || !strings.Contains(out, job.ID) {
		t.Fatalf("unschedule: %v (%s)", err, out)
	}
	out, err = runRootCmd(t, root, "storage", "folder", "schedules")
	if err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("schedules after unschedule: %v (%s)", err, out)
	}
}
