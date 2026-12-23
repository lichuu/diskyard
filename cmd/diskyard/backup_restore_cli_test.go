package main

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	host := &engineSpyHost{MockHost: driver.NewMock()}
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
	if got := host.engines(); !slices.Equal(got, []string{"snapshots ", "files ", "snapshots ", "restore "}) {
		t.Fatalf("restic is not the default: %q", got)
	}

	// A measurement asked for here is waited for, and a price gives a cost.
	if out, err := runRootCmd(t, newRoot(), "backup", "size"); err != nil || !strings.Contains(out, "never") {
		t.Fatalf("backup size: %q %v", out, err)
	}
	if out, err := runRootCmd(t, newRoot(), "backup", "measure", "Docs"); err != nil || !strings.Contains(out, "136.4 GB") {
		t.Fatalf("backup measure: %q %v", out, err)
	}
	if out, err := runRootCmd(t, newRoot(), "backup", "price", "Docs", "--per-tb", "10"); err != nil || !strings.Contains(out, "about $1.36 a month") {
		t.Fatalf("backup price: %q %v", out, err)
	}
	if out, err := runRootCmd(t, newRoot(), "backup", "size", "Docs", "--json"); err != nil || !strings.Contains(out, `"pricePerTB": 10`) {
		t.Fatalf("backup size --json: %q %v", out, err)
	}
	if out, err := runRootCmd(t, newRoot(), "backup", "price", "Docs", "--none"); err != nil || strings.Contains(out, "$") {
		t.Fatalf("backup price --none: %q %v", out, err)
	}
	if _, err := runRootCmd(t, newRoot(), "backup", "price", "Docs"); err == nil {
		t.Fatal("backup price without a price was accepted")
	}

	// --engine rustic reaches the host for each of them.
	host.reset()
	for _, args := range [][]string{
		{"backup", "snapshots", "Docs", "--engine", "rustic"},
		{"backup", "ls", "Docs", "a1b2c3d4", "/srv/documents", "--engine", "rustic"},
		{"backup", "restore", "Docs", "a1b2c3d4", "/srv/documents/notes.txt", "--engine", "rustic"},
	} {
		if out, err := runRootCmd(t, newRoot(), args...); err != nil {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
	if got := host.engines(); !slices.Equal(got, []string{"snapshots rustic", "files rustic", "snapshots rustic", "restore rustic"}) {
		t.Fatalf("host got %q", got)
	}
	for _, args := range [][]string{
		{"backup", "snapshots", "Docs", "--engine", "borg"},
		{"backup", "ls", "Docs", "a1b2c3d4", "--engine", "borg"},
		{"backup", "restore", "Docs", "a1b2c3d4", "/srv/documents/notes.txt", "--engine", "borg"},
	} {
		if _, err := runRootCmd(t, newRoot(), args...); err == nil {
			t.Fatalf("%v was accepted", args)
		}
	}
}

// engineSpyHost records which engine each read of a backup asked for.
type engineSpyHost struct {
	*driver.MockHost
	mu  sync.Mutex
	got []string
}

func (h *engineSpyHost) note(what, engine string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = append(h.got, what+" "+engine)
}

func (h *engineSpyHost) engines() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.got)
}

func (h *engineSpyHost) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = nil
}

func (h *engineSpyHost) ListBackupSnapshots(ctx context.Context, repo string, creds domain.RepoCredentials, engine string) ([]domain.BackupSnapshot, error) {
	h.note("snapshots", engine)
	return h.MockHost.ListBackupSnapshots(ctx, repo, creds, engine)
}

func (h *engineSpyHost) ListBackupFiles(ctx context.Context, repo string, creds domain.RepoCredentials, engine, snapshotID, dir string) (domain.BackupFilesResponse, error) {
	h.note("files", engine)
	return h.MockHost.ListBackupFiles(ctx, repo, creds, engine, snapshotID, dir)
}

func (h *engineSpyHost) RestoreBackup(ctx context.Context, req domain.BackupRestoreRequest, creds domain.RepoCredentials, logOut io.Writer) (string, error) {
	h.note("restore", req.Engine)
	return h.MockHost.RestoreBackup(ctx, req, creds, logOut)
}
