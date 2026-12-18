package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// job rename and job schedule change only what they name.
func TestJobRenameAndScheduleKeepTheRest(t *testing.T) {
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
	st, err := open()
	if err != nil {
		t.Fatal(err)
	}
	spec := `{"keepDaily":7,"paths":["/srv/media"],"repo":"local"}`
	if err := st.UpsertJob(context.Background(), domain.Job{ID: "night", Name: "Nightly", Kind: "backup.restic", Schedule: "0 2 * * *", Spec: json.RawMessage(spec)}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	root := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
	registerOperationalCommands(root, op)

	run := func(args ...string) domain.Job {
		t.Helper()
		if out, err := runRootCmd(t, root, args...); err != nil {
			t.Fatalf("%v: %v (%s)", args, err, out)
		}
		st, err := open()
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		j, err := st.GetJob(context.Background(), "night")
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	if j := run("job", "rename", "night", "Nightly B"); j.Name != "Nightly B" || j.Schedule != "0 2 * * *" || j.Enabled || string(j.Spec) != spec {
		t.Fatalf("rename: %+v %s", j, j.Spec)
	}
	if j := run("job", "schedule", "night", "@weekly"); j.Name != "Nightly B" || j.Schedule != "@weekly" || j.Enabled || string(j.Spec) != spec {
		t.Fatalf("schedule: %+v %s", j, j.Spec)
	}
	if out, err := runRootCmd(t, root, "job", "schedule", "night", "61 * * * *"); err == nil {
		t.Fatalf("bad schedule accepted: %s", out)
	}
	if j := run("job", "schedule", "night", ""); j.Name != "Nightly B" || j.Schedule != "" || string(j.Spec) != spec {
		t.Fatalf("cleared schedule: %+v %s", j, j.Spec)
	}
}
