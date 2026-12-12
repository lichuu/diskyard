package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

// `backup snapshots|ls|restore` run locally through the API's own routes;
// a local restore waits for its run, since it ends with the command.
func TestBackupRestoreCommands(t *testing.T) {
	t.Setenv("DISKYARD_URL", "")
	t.Setenv("DISKYARD_TOKEN", "")
	dbPath := filepath.Join(t.TempDir(), "diskyard.db")
	host := driver.NewMock()
	st, err := store.Open(dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(map[string]any{"repo": "/srv/backups/repo", "paths": []string{"/srv/documents"}})
	if err := st.UpsertJob(t.Context(), domain.Job{ID: "bk", Name: "Docs", Kind: "backup.restic", Spec: spec}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	newRoot := func() *cobra.Command {
		r := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
		op := cliOpener{
			openStore: func() (*store.Store, error) { return store.Open(dbPath, "") },
			openAll: func() (*store.Store, driver.Host, error) {
				st, err := store.Open(dbPath, "")
				return st, host, err
			},
		}
		registerOperationalCommands(r, op)
		RegisterCompatCommands(r, op)
		return r
	}

	out, err := runRootCmd(t, newRoot(), "backup", "snapshots", "Docs", "--json")
	if err != nil || !strings.Contains(out, "a1b2c3d4") {
		t.Fatalf("backup snapshots: %q %v", out, err)
	}
	out, err = runRootCmd(t, newRoot(), "backup", "ls", "Docs", "a1b2c3d4", "/srv/documents")
	if err != nil || !strings.Contains(out, "Documents/") || !strings.Contains(out, "notes.txt") {
		t.Fatalf("backup ls: %q %v", out, err)
	}
	if _, err := runRootCmd(t, newRoot(), "backup", "restore", "Docs", "a1b2c3d4", "/srv/documents/notes.txt", "--in-place"); err == nil || !strings.Contains(err.Error(), "confirm") {
		t.Fatalf("in place without --yes-overwrite: %v", err)
	}
	out, err = runRootCmd(t, newRoot(), "backup", "restore", "Docs", "a1b2c3d4", "/srv/documents/notes.txt", "--json")
	var run domain.JobRun
	if err != nil || json.Unmarshal([]byte(out), &run) != nil || run.Status != "ok" || run.Kind != domain.RunKindBackupRestore {
		t.Fatalf("backup restore: %q %v", out, err)
	}
	if !strings.Contains(run.Summary, "/srv/documents/diskyard-restore-") {
		t.Fatalf("summary: %q", run.Summary)
	}
}
