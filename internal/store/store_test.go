package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"diskyard/internal/domain"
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
	saved, err := st.UpsertShare(ctx, sh, nil)
	if err != nil || saved.Revision != 1 {
		t.Fatalf("create share: %+v err=%v", saved, err)
	}
	badRev := int64(99)
	if _, err := st.UpsertShare(ctx, sh, &badRev); !errors.Is(err, store.ErrStale) {
		t.Fatalf("expected ErrStale, got %v", err)
	}
	rev1 := int64(1)
	saved.Comment = "Updated"
	saved2, err := st.UpsertShare(ctx, saved, &rev1)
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
