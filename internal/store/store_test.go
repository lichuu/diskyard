package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func TestStoreCoreAndSecrets(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Envelope-encrypted secrets round-trip
	if err := st.PutSecret(ctx, "oidc_client_secret", []byte("super-secret-value")); err != nil {
		t.Fatalf("put secret: %v", err)
	}
	got, err := st.GetSecret(ctx, "oidc_client_secret")
	if err != nil || string(got) != "super-secret-value" {
		t.Fatalf("get secret: got %q err=%v", got, err)
	}

	// Unified config round-trip
	cfg, err := st.GetConfig(ctx)
	if err != nil {
		t.Fatalf("get default config: %v", err)
	}
	cfg.ShareHost = "nas.example.com"
	if err := st.SaveConfig(ctx, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cfg2, err := st.GetConfig(ctx)
	if err != nil || cfg2.ShareHost != "nas.example.com" {
		t.Fatalf("reload config: got %+v err=%v", cfg2, err)
	}

	// Share CRUD + optimistic revision check
	sh := domain.Share{
		Name: "media",
		Path: "/srv/media",
		SMB:  domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}
	host := driver.NewMock()
	saved, _, err := st.SaveShare(ctx, host, sh, true)
	if err != nil || saved.Revision != 1 {
		t.Fatalf("create share: %+v err=%v", saved, err)
	}
	sh = saved
	sh.Revision = 99
	if _, _, err := st.SaveShare(ctx, host, sh, false); !errors.Is(err, store.ErrStale) {
		t.Fatalf("expected ErrStale, got %v", err)
	}

	saved.Comment = "Updated"
	saved2, _, err := st.SaveShare(ctx, host, saved, false)
	if err != nil || saved2.Revision != 2 {
		t.Fatalf("update share: %+v err=%v", saved2, err)
	}

	// Unified jobs + runs
	if err := st.UpsertJob(ctx, domain.Job{
		ID: "j1", Name: "Scrub", Kind: "maint.scrub", Schedule: "0 3 * * 0", Enabled: true,
		Spec: json.RawMessage(`{"kind":"zfs","pool":"tank"}`),
	}); err != nil {
		t.Fatalf("upsert job: %v", err)
	}
	if err := st.InsertJobRun(ctx, domain.JobRun{ID: "r1", JobID: "j1", Kind: "maint.scrub", Trigger: "manual", Status: "running", StartedAt: "2026-01-01T00:00:00Z"}); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if err := st.FinishJobRun(ctx, "r1", "ok", "done", "line1\n", 42); err != nil {
		t.Fatalf("finish run: %v", err)
	}
	logText, err := st.GetJobRunLog(ctx, "r1")
	if err != nil || logText != "line1\n" {
		t.Fatalf("get log: %q err=%v", logText, err)
	}
}

func TestUpgradePreV3DatabaseBackfillsShareIDsAndSequence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "upgrade.db")
	keyPath := filepath.Join(dir, "master.key")

	// Simulate an existing pre-v3 SQLite database with a share at revision=5 and NO id column.
	st1, err := store.Open(dbPath, keyPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	sh := domain.Share{Name: "legacy", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}
	host := driver.NewMock()
	saved, _, err := st1.SaveShare(ctx, host, sh, true)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	_ = st1.Close()

	// Manually blank out id and reset share_seq to 0 (simulating the pre-fix v3 migration bug).
	rawDB, err := store.OpenRawForTest(dbPath)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	_, _ = rawDB.Exec(`UPDATE shares SET id = '', revision = 7 WHERE name = ?`, saved.Name)
	_, _ = rawDB.Exec(`UPDATE config SET revision = 0 WHERE key = 'share_seq'`)
	_ = rawDB.Close()

	// Re-open through store.Open -> MUST backfill sh_... ID and bump share_seq >= 7!
	st2, err := store.Open(dbPath, keyPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()

	upgraded, err := st2.GetShare(ctx, "legacy")
	if err != nil {
		t.Fatalf("get upgraded: %v", err)
	}
	if upgraded.ID == "" {
		t.Fatal("upgraded share still has empty ID")
	}
	// Updating legacy share must advance strictly past revision 7.

	updated, _, err := st2.SaveShare(ctx, host, upgraded, false)
	if err != nil || updated.Revision <= 7 {
		t.Fatalf("expected revision > 7 after upgrade, got %+v err=%v", updated, err)
	}
}

func TestJobContentSinceSurvivesOnlySameContentSaves(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	j := domain.Job{ID: "j1", Name: "One", Kind: "backup.restic", Enabled: true, Spec: json.RawMessage(`{"repo":"/r","paths":["/a"]}`)}
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	created, _ := st.GetJob(ctx, "j1")
	since := created.UpdatedAt
	save := func(j domain.Job) error {
		return st.WithJobWrite(ctx, func(w *store.JobWrite) error { return w.SaveJob(ctx, j, true, false) })
	}

	time.Sleep(time.Millisecond)
	created.Enabled = false
	if err := save(created); err != nil {
		t.Fatal(err)
	}
	paused, _ := st.GetJob(ctx, "j1")
	if paused.UpdatedAt == since || st.JobContentSince(ctx, paused) != since {
		t.Fatalf("pause: updated %s, content since %s, want %s", paused.UpdatedAt, st.JobContentSince(ctx, paused), since)
	}

	// A stale edit must not undo the pause or invalidate the backup evidence.
	created.Enabled = true
	if err := save(created); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale save: %v", err)
	}
	cur, _ := st.GetJob(ctx, "j1")
	if cur.Enabled || cur.UpdatedAt != paused.UpdatedAt || st.JobContentSince(ctx, cur) != since {
		t.Fatalf("stale save changed the job: %+v", cur)
	}

	// Any ordinary save is a change of content.
	time.Sleep(time.Millisecond)
	if err := save(cur); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if err := st.UpsertJob(ctx, cur); err != nil {
		t.Fatal(err)
	}
	cur, _ = st.GetJob(ctx, "j1")
	if st.JobContentSince(ctx, cur) != cur.UpdatedAt {
		t.Fatalf("ordinary save: content since %s, want %s", st.JobContentSince(ctx, cur), cur.UpdatedAt)
	}
}
