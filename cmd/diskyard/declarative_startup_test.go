package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/declarative"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

func writeDeclFile(t *testing.T, decl declarative.DeclarativeFile) string {
	t.Helper()
	raw, err := json.Marshal(decl)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "diskyard.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// `serve --config` on a database that has never held shares, over a host
// that already serves some (V1 not migrated yet), must not write the
// declared list over them unless the file says it is the whole truth.
func TestDeclarativeStartupRefusesToReplaceUnmigratedHostShares(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, t.TempDir())
	defer st.Close()
	host := &shareRecorder{MockHost: driver.NewMock()}
	v1 := []domain.Share{{Name: "family", Path: "/srv/documents", SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}}}
	if _, err := host.ApplyShares(ctx, domain.DefaultConfig(), v1); err != nil {
		t.Fatal(err)
	}
	before, _, _ := host.state()

	declared := declarative.DeclarativeFile{
		Version: 1,
		Shares:  []domain.Share{{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}}},
	}
	err := applyDeclarativeStartup(ctx, st, host, writeDeclFile(t, declared), false)
	if err == nil || !strings.Contains(err.Error(), "refusing to replace") {
		t.Fatalf("expected refusal, got %v", err)
	}
	if after, _, _ := host.state(); after != before {
		t.Fatalf("host shares were replaced:\nbefore %s\nafter  %s", before, after)
	}
	if got := databaseShares(t, st); got != "[]" {
		t.Fatalf("database changed on refusal: %s", got)
	}

	declared.Prune = true
	if err := applyDeclarativeStartup(ctx, st, host, writeDeclFile(t, declared), false); err != nil {
		t.Fatalf("prune:true apply: %v", err)
	}
	if ok, err := st.IsSharesInitialized(ctx); err != nil || !ok {
		t.Fatalf("expected shares marked initialized after a declarative apply (ok=%v err=%v)", ok, err)
	}
	if got := databaseShares(t, st); !strings.Contains(got, `"media"`) {
		t.Fatalf("declared share not stored: %s", got)
	}
}

// The UI lock follows --declarative: dropping the flag unlocks config edits.
func TestDeclarativeLockFollowsTheFlag(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, t.TempDir())
	defer st.Close()
	host := driver.NewMock()
	locked := func() bool {
		cfg, err := st.GetConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Declarative
	}
	if err := applyDeclarativeStartup(ctx, st, host, "", true); err != nil || !locked() {
		t.Fatalf("--declarative should lock (err=%v)", err)
	}
	if err := applyDeclarativeStartup(ctx, st, host, "", false); err != nil || locked() {
		t.Fatalf("serve without --declarative should unlock (err=%v)", err)
	}
	// --config also locks.
	if err := applyDeclarativeStartup(ctx, st, host, writeDeclFile(t, declarative.DeclarativeFile{Version: 1}), false); err != nil || !locked() {
		t.Fatalf("--config should lock (err=%v)", err)
	}
}
