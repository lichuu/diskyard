package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

type statusErrorHost struct{ *driver.MockHost }

func (statusErrorHost) Status(context.Context, domain.SystemConfig, []domain.Share) (domain.HostStatus, error) {
	return domain.HostStatus{}, errors.New("agent unreachable")
}

// openGuardStore opens an empty database whose generated share files live in
// a temp dir, so the guard never reads the machine running the test.
func openGuardStore(t *testing.T) (*store.Store, domain.SystemConfig) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	cfg, err := st.GetConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SambaInclude = filepath.Join(dir, "diskyard.conf")
	cfg.NFSExports = filepath.Join(dir, "diskyard.exports")
	if err := st.SaveConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	return st, cfg
}

var guardShare = domain.Share{
	Name: "media",
	Path: "/srv/media",
	SMB:  domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
}

func TestShareWritesRefuseUnmigratedHostShares(t *testing.T) {
	ctx := context.Background()
	st, cfg := openGuardStore(t)
	host := driver.NewMock()
	v1 := domain.Share{Name: "photos", Path: "/srv/documents", NFS: domain.NFSConfig{Enabled: true, Clients: []domain.NFSClient{{Host: "192.0.2.0/24", Squash: "root"}}}}
	want, err := host.ApplyShares(ctx, cfg, []domain.Share{v1})
	if err != nil {
		t.Fatalf("seed host shares: %v", err)
	}

	writes := map[string]func() error{
		"save":   func() error { _, _, err := st.SaveShare(ctx, host, guardShare, true); return err },
		"apply":  func() error { _, err := st.ApplyShares(ctx, host); return err },
		"import": func() error {
			_, err := st.ImportShares(ctx, host, domain.ImportSharesRequest{All: true})
			return err
		},
		"ensure": func() error { return st.EnsureSharesMigrationSafe(ctx, host) },
	}
	for name, write := range writes {
		if err := write(); !errors.Is(err, store.ErrMigrationRequired) {
			t.Fatalf("%s: got %v, want ErrMigrationRequired", name, err)
		}
	}
	shares, err := st.ListShares(ctx)
	if err != nil || len(shares) != 0 {
		t.Fatalf("blocked writes stored shares: %v err=%v", shares, err)
	}
	if ok, err := st.IsSharesInitialized(ctx); err != nil || ok {
		t.Fatalf("blocked writes marked the database initialized: %t err=%v", ok, err)
	}
	if hs, _ := host.Status(ctx, cfg, []domain.Share{v1}); !hs.InSync {
		t.Fatalf("blocked writes changed the host's shares (had %q)", want.NFSText)
	}

	// An explicit overwrite (declarative prune) replaces them and marks the database.
	if _, _, err := st.SaveShare(store.WithAllowUnmigratedOverwrite(ctx), host, guardShare, true); err != nil {
		t.Fatalf("allowed overwrite: %v", err)
	}
	if ok, err := st.IsSharesInitialized(ctx); err != nil || !ok {
		t.Fatalf("allowed overwrite did not mark the database: %t err=%v", ok, err)
	}
}

func TestShareWritesAllowedOnFreshAndInitializedInstalls(t *testing.T) {
	ctx := context.Background()

	// Fresh install: the first apply writes and marks the database, so later
	// writes skip the host inspection.
	st, _ := openGuardStore(t)
	host := driver.NewMock()
	if _, err := st.ApplyShares(ctx, host); err != nil {
		t.Fatalf("fresh apply: %v", err)
	}
	if ok, err := st.IsSharesInitialized(ctx); err != nil || !ok {
		t.Fatalf("fresh apply did not mark the database: %t err=%v", ok, err)
	}
	if _, _, err := st.SaveShare(ctx, host, guardShare, true); err != nil {
		t.Fatalf("save after fresh apply: %v", err)
	}

	// Migrated install: the flag set by migration lets writes replace host shares.
	st2, cfg2 := openGuardStore(t)
	host2 := driver.NewMock()
	if _, err := host2.ApplyShares(ctx, cfg2, []domain.Share{{Name: "old", Path: "/srv/backups", SMB: guardShare.SMB}}); err != nil {
		t.Fatal(err)
	}
	if err := st2.MarkSharesInitialized(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st2.SaveShare(ctx, host2, guardShare, true); err != nil {
		t.Fatalf("save on migrated install: %v", err)
	}
}

func TestShareGuardInspectionFailureIsNotSafe(t *testing.T) {
	ctx := context.Background()
	st, _ := openGuardStore(t)
	host := statusErrorHost{driver.NewMock()}
	_, err := st.ApplyShares(ctx, host)
	if err == nil || errors.Is(err, store.ErrMigrationRequired) {
		t.Fatalf("got %v, want an inspection error", err)
	}
	if ok, _ := st.IsSharesInitialized(ctx); ok {
		t.Fatal("failed inspection marked the database initialized")
	}
}

func TestHasExistingHostShares(t *testing.T) {
	dir := t.TempDir()
	smb := filepath.Join(dir, "diskyard.conf")
	nfs := filepath.Join(dir, "diskyard.exports")
	v1State := filepath.Join(dir, "state.json")
	v1Settings := filepath.Join(dir, "settings.json")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool, n int) {
		t.Helper()
		has, found := store.HasExistingHostShares(smb, nfs, v1State, v1Settings)
		if has != want || len(found) != n {
			t.Fatalf("got has=%t found=%v, want has=%t with %d finding(s)", has, found, want, n)
		}
	}

	check(false, 0)
	write(smb, "# Generated by diskyard\n\n")
	write(nfs, "# Generated by diskyard\n")
	write(v1State, `{"revision":0,"shares":[]}`)
	check(false, 0)
	write(smb, "[photos]\n    path = /srv/photos\n")
	check(true, 1)
	os.Remove(smb)
	write(nfs, "/srv/photos 192.0.2.0/24(rw,no_subtree_check)\n")
	check(true, 1)
	os.Remove(nfs)
	write(v1State, `{"revision":1,"shares":[{"name":"photos","path":"/srv/photos"}]}`)
	check(true, 1)
	os.Remove(v1State)
	write(v1Settings, `{}`)
	check(true, 1)
}
