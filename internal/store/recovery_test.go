package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

type failingApplyHost struct {
	*driver.MockHost
	failApply bool
}

func (h *failingApplyHost) ApplyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	if h.failApply {
		return domain.ApplyResult{}, errors.New("simulated host apply failure")
	}
	return h.MockHost.ApplyShares(ctx, cfg, shares)
}

func TestShareHistoryAndRollback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	host := &failingApplyHost{MockHost: driver.NewMock()}

	// 1. Create share -> automatically records "create" history entry.
	sh := domain.Share{
		Name:    "media",
		Path:    "/srv/media",
		Comment: "v1 comment",
		SMB:     domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}
	created, _, err := st.SaveShare(store.WithActor(ctx, "alice"), host, sh, true)
	if err != nil {
		t.Fatalf("create share: %v", err)
	}

	// 2. Update share -> automatically records "update" history entry.
	updatedReq := created
	updatedReq.Comment = "v2 comment"
	updatedReq.SMB.Access = domain.AccessPrivate
	updatedReq.SMB.Users = map[string]string{"alice": domain.PermRW}
	updated, _, err := st.SaveShare(store.WithActor(ctx, "bob"), host, updatedReq, false)
	if err != nil {
		t.Fatalf("update share: %v", err)
	}

	// 3. Failed host apply must NOT add a history entry.
	host.failApply = true
	badReq := updated
	badReq.Comment = "should rollback"
	if _, _, err := st.SaveShare(store.WithActor(ctx, "eve"), host, badReq, false); err == nil {
		t.Fatal("expected ApplyShares error")
	}
	host.failApply = false

	hist, err := st.ListShareHistory(ctx, "media", 10)
	if err != nil {
		t.Fatalf("ListShareHistory: %v", err)
	}
	if len(hist) != 2 {
		t.Fatalf("expected 2 history entries, got %d: %+v", len(hist), hist)
	}
	// Newest first
	if hist[0].Action != "update" || hist[0].Actor != "bob" || hist[0].Snapshot.Comment != "v2 comment" {
		t.Fatalf("unexpected newest entry: %+v", hist[0])
	}
	if hist[1].Action != "create" || hist[1].Actor != "alice" || hist[1].Snapshot.Comment != "v1 comment" {
		t.Fatalf("unexpected oldest entry: %+v", hist[1])
	}

	// 4. GetShareHistoryEntry by ID.
	v1Entry, err := st.GetShareHistoryEntry(ctx, hist[1].ID)
	if err != nil {
		t.Fatalf("GetShareHistoryEntry: %v", err)
	}
	if v1Entry.Snapshot.SMB.Access != domain.AccessPublic {
		t.Fatalf("expected v1 public access, got %+v", v1Entry.Snapshot)
	}

	// 5. Cross-share rollback must be rejected.
	if _, _, err := st.RollbackShare(ctx, host, "documents", v1Entry.ID, "admin"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-share rollback, got %v", err)
	}

	// 6. Rollback media to v1 -> restores comment + access, advances revision, keeps ID, logs rollback.
	rolled, _, err := st.RollbackShare(ctx, host, "media", v1Entry.ID, "admin")
	if err != nil {
		t.Fatalf("RollbackShare: %v", err)
	}
	if rolled.Comment != "v1 comment" || rolled.SMB.Access != domain.AccessPublic {
		t.Fatalf("rolled share mismatch: %+v", rolled)
	}
	if rolled.ID != created.ID || rolled.Revision <= updated.Revision {
		t.Fatalf("expected same ID %q and revision > %d, got id=%q rev=%d", created.ID, updated.Revision, rolled.ID, rolled.Revision)
	}

	// 7. Delete share -> records "delete" entry; rollback recreates share from pre-delete state!
	if _, err := st.DeleteShare(store.WithActor(ctx, "admin"), host, rolled); err != nil {
		t.Fatalf("DeleteShare: %v", err)
	}
	if _, err := st.GetShare(ctx, "media"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
	histAfterDel, err := st.ListShareHistory(ctx, "media", 10)
	if err != nil || len(histAfterDel) != 4 || histAfterDel[0].Action != "delete" {
		t.Fatalf("unexpected history after delete: len=%d err=%v entries=%+v", len(histAfterDel), err, histAfterDel)
	}

	recreated, _, err := st.RollbackShare(ctx, host, "media", histAfterDel[0].ID, "admin")
	if err != nil {
		t.Fatalf("RollbackShare deleted share: %v", err)
	}
	if recreated.Name != "media" || recreated.Comment != "v1 comment" || recreated.Revision <= rolled.Revision {
		t.Fatalf("unexpected recreated share: %+v", recreated)
	}

	// 8. Explicit RecordShareHistory call works directly.
	if err := st.RecordShareHistory(ctx, recreated, "manual-snapshot", "auditor"); err != nil {
		t.Fatalf("RecordShareHistory: %v", err)
	}
	histFinal, err := st.ListShareHistory(ctx, "media", 2)
	if err != nil || len(histFinal) != 2 || histFinal[0].Action != "manual-snapshot" || histFinal[0].Actor != "auditor" {
		t.Fatalf("unexpected final history: %+v err=%v", histFinal, err)
	}
}

func TestConfigBundleExportAndImportRoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st1, err := store.Open(filepath.Join(dir, "src.db"), filepath.Join(dir, "src.key"))
	if err != nil {
		t.Fatalf("open src store: %v", err)
	}
	defer st1.Close()

	host := driver.NewMock()

	// Seed rich state in st1 including secrets that MUST NEVER be exported.
	cfg := domain.DefaultConfig()
	cfg.ShareHost = "nas01.home.arpa"
	cfg.PublicURL = "https://nas01.home.arpa"
	cfg.OIDC = &domain.OIDCConfig{
		Enabled:     true,
		Name:        "Pocket ID",
		Issuer:      "https://id.home.arpa",
		ClientID:    "diskyard-client",
		RedirectURL: "https://nas01.home.arpa/api/v1/auth/oidc/callback",
		AdminGroups: []string{"nas-admins"},
	}
	if err := st1.SaveConfig(ctx, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	const oidcSecret = "SUPER-SECRET-OIDC-VALUE-12345"
	const jobSecret = "SUPER-SECRET-RESTIC-PASSWORD-67890"
	if err := st1.PutSecret(ctx, "oidc_client_secret", []byte(oidcSecret)); err != nil {
		t.Fatalf("put oidc secret: %v", err)
	}
	if err := st1.PutSecret(ctx, "job:j-backup:secret", []byte(jobSecret)); err != nil {
		t.Fatalf("put job secret: %v", err)
	}

	sh, _, err := st1.SaveShare(ctx, host, domain.Share{
		Name:    "media",
		Path:    "/srv/media",
		Comment: "Family media",
		SMB:     domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}},
	}, true)
	if err != nil {
		t.Fatalf("SaveShare: %v", err)
	}

	if err := st1.UpsertJob(ctx, domain.Job{
		ID:       "j-backup",
		Name:     "Nightly Backup",
		Kind:     "backup.restic",
		Schedule: "0 2 * * *",
		Enabled:  true,
		Spec:     json.RawMessage(`{"repo":"s3:bkt/nas","shareId":"` + sh.ID + `","secretName":"job:j-backup:secret"}`),
	}); err != nil {
		t.Fatalf("UpsertJob: %v", err)
	}

	if err := st1.UpsertAlertRoute(ctx, domain.AlertRoute{
		ID:       "route1",
		Name:     "Ops ntfy",
		Kind:     "ntfy",
		Enabled:  true,
		Endpoint: "https://ntfy.example.com/nas",
		MinLevel: "warning",
	}, "NTFY-TOKEN-SECRET"); err != nil {
		t.Fatalf("UpsertAlertRoute: %v", err)
	}

	if err := st1.UpsertRemoteMount(ctx, domain.RemoteMount{
		ID:         "rm1",
		Name:       "offsite-nfs",
		Protocol:   "nfs",
		Source:     "192.0.2.10:/srv/archive",
		Mountpoint: "/mnt/offsite",
	}); err != nil {
		t.Fatalf("UpsertRemoteMount: %v", err)
	}

	if err := st1.SetUserLink(ctx, "alice", "alice@example.com"); err != nil {
		t.Fatalf("SetUserLink: %v", err)
	}

	// Export bundle and inspect JSON for zero secret leakage.
	bundle, err := st1.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatalf("ExportConfigBundle: %v", err)
	}
	rawJSON, err := json.Marshal(bundle)
	if err != nil {
		t.Fatalf("marshal bundle: %v", err)
	}
	for _, secret := range []string{oidcSecret, jobSecret, "NTFY-TOKEN-SECRET"} {
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("exported config bundle leaked secret %q!", secret)
		}
	}
	for _, key := range []string{"alert_route:route1", "job:j-backup:secret", "oidc_client_secret"} {
		if !slices.Contains(bundle.RedactedSecrets, key) {
			t.Fatalf("expected %q in redactedSecrets, got %v", key, bundle.RedactedSecrets)
		}
	}

	// Import bundle into a fresh SQLite DB (simulating disaster recovery on a new host).
	st2, err := store.Open(filepath.Join(dir, "dst.db"), filepath.Join(dir, "dst.key"))
	if err != nil {
		t.Fatalf("open dst store: %v", err)
	}
	defer st2.Close()
	dstHost := driver.NewMock()

	// Seed an existing secret on dst that must survive config import untouched.
	if err := st2.PutSecret(ctx, "existing_dst_secret", []byte("keep-me")); err != nil {
		t.Fatalf("seed dst secret: %v", err)
	}

	var decoded store.ConfigBundle
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("unmarshal bundle: %v", err)
	}
	// Restoring onto a populated host must not bypass the first-write guard.
	if _, err := st2.ImportConfigBundle(ctx, host, decoded, "recovery-admin"); !errors.Is(err, store.ErrHostHasShares) {
		t.Fatalf("import over existing host shares: got %v, want migration required", err)
	}
	if initialized, err := st2.IsSharesInitialized(ctx); err != nil || initialized {
		t.Fatalf("blocked import changed destination state: initialized=%t, err=%v", initialized, err)
	}
	summary, err := st2.ImportConfigBundle(ctx, dstHost, decoded, "recovery-admin")
	if err != nil {
		t.Fatalf("ImportConfigBundle: %v", err)
	}
	if summary.Shares != 1 || summary.Jobs != 1 || summary.AlertRoutes != 1 || summary.RemoteMounts != 1 || summary.UserLinks != 1 {
		t.Fatalf("unexpected import summary: %+v", summary)
	}

	// Verify every restored table.
	gotCfg, err := st2.GetConfig(ctx)
	if err != nil || gotCfg.ShareHost != "nas01.home.arpa" || gotCfg.OIDC == nil || gotCfg.OIDC.ClientID != "diskyard-client" {
		t.Fatalf("restored config mismatch: %+v err=%v", gotCfg, err)
	}
	gotShares, err := st2.ListShares(ctx)
	if err != nil || len(gotShares) != 1 || gotShares[0].Name != "media" || gotShares[0].ID != sh.ID {
		t.Fatalf("restored shares mismatch: %+v err=%v", gotShares, err)
	}
	gotJobs, err := st2.ListJobs(ctx)
	if err != nil || len(gotJobs) != 1 || gotJobs[0].ID != "j-backup" {
		t.Fatalf("restored jobs mismatch: %+v err=%v", gotJobs, err)
	}
	gotRoutes, err := st2.ListAlertRoutes(ctx)
	if err != nil || len(gotRoutes) != 1 || gotRoutes[0].Name != "Ops ntfy" {
		t.Fatalf("restored routes mismatch: %+v err=%v", gotRoutes, err)
	}
	gotMounts, err := st2.ListRemoteMounts(ctx)
	if err != nil || len(gotMounts) != 1 || gotMounts[0].Mountpoint != "/mnt/offsite" {
		t.Fatalf("restored mounts mismatch: %+v err=%v", gotMounts, err)
	}
	gotLinks, err := st2.ListUserLinks(ctx)
	if err != nil || gotLinks["alice"] != "alice@example.com" {
		t.Fatalf("restored user links mismatch: %+v err=%v", gotLinks, err)
	}
	// Share history must record the import.
	hist, err := st2.ListShareHistory(ctx, "media", 10)
	if err != nil || len(hist) != 1 || hist[0].Action != "import" || hist[0].Actor != "recovery-admin" {
		t.Fatalf("expected import share history, got %+v err=%v", hist, err)
	}
	// Existing secrets must remain intact.
	kept, err := st2.GetSecret(ctx, "existing_dst_secret")
	if err != nil || string(kept) != "keep-me" {
		t.Fatalf("existing secret lost during import: %q err=%v", kept, err)
	}

	// Invalid bundle must be rejected without mutating existing state.
	badBundle := decoded
	badBundle.Version = 99
	if _, err := st2.ImportConfigBundle(ctx, host, badBundle, "admin"); err == nil {
		t.Fatal("expected error for unsupported bundle version")
	}
	badShareBundle := decoded
	badShareBundle.Shares = []domain.Share{{Name: "global", Path: "/srv/bad"}}
	if _, err := st2.ImportConfigBundle(ctx, host, badShareBundle, "admin"); err == nil {
		t.Fatal("expected error for invalid reserved share name in bundle")
	}
	outsideRoots := decoded
	outsideRoots.Shares = []domain.Share{{Name: "etc", Path: "/etc", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}}
	if _, err := st2.ImportConfigBundle(ctx, host, outsideRoots, "admin"); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("expected share outside shareRoots to be rejected, got %v", err)
	}
	stillShares, _ := st2.ListShares(ctx)
	if len(stillShares) != 1 || stillShares[0].Name != "media" {
		t.Fatalf("invalid import mutated shares: %+v", stillShares)
	}

	// HasConfigBackup reflects config.export audit entry.
	if st2.HasConfigBackup(ctx) {
		t.Fatal("expected HasConfigBackup=false before any export")
	}
	_ = st2.AppendAudit(ctx, domain.AuditEntry{Actor: "admin", Role: "admin", Action: "config.export", Outcome: "ok"})
	if !st2.HasConfigBackup(ctx) {
		t.Fatal("expected HasConfigBackup=true after config.export audit")
	}
}

func TestConfigBundleImportKeepsHostLocalPathsAndRollsBackOnApplyFailure(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	host := &failingApplyHost{MockHost: driver.NewMock()}

	if _, _, err := st.SaveShare(ctx, host, domain.Share{
		Name: "keep", Path: "/srv/backups",
		SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic},
	}, true); err != nil {
		t.Fatalf("SaveShare: %v", err)
	}
	for _, j := range []domain.Job{
		{ID: "ja", Name: "Alpha", Kind: "snap", Spec: json.RawMessage(`{}`)},
		{ID: "jb", Name: "Beta", Kind: "snap", Spec: json.RawMessage(`{}`)},
	} {
		if err := st.UpsertJob(ctx, j); err != nil {
			t.Fatalf("UpsertJob: %v", err)
		}
	}

	bundle, err := st.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatalf("ExportConfigBundle: %v", err)
	}
	// A hostile bundle tries to redirect root-written files and disable the UI.
	bundle.Config.SambaInclude = "/etc/shadow"
	bundle.Config.NFSExports = "/root/.ssh/authorized_keys"
	bundle.Config.SambaMain = "/etc/passwd"
	bundle.Config.Declarative = true
	bundle.Shares[0].Comment = "imported"
	// Swap job names between existing IDs.
	for i := range bundle.Jobs {
		switch bundle.Jobs[i].ID {
		case "ja":
			bundle.Jobs[i].Name = "Beta"
		case "jb":
			bundle.Jobs[i].Name = "Alpha"
		}
	}

	// Host rejection must leave the DB untouched.
	host.failApply = true
	if _, err := st.ImportConfigBundle(ctx, host, bundle, "admin"); err == nil {
		t.Fatal("expected import to fail when host apply fails")
	}
	host.failApply = false
	got, _ := st.GetShare(ctx, "keep")
	if got.Comment == "imported" {
		t.Fatal("failed import committed share changes")
	}

	if _, err := st.ImportConfigBundle(ctx, host, bundle, "admin"); err != nil {
		t.Fatalf("ImportConfigBundle: %v", err)
	}
	cfg, _ := st.GetConfig(ctx)
	def := domain.DefaultConfig()
	if cfg.SambaInclude != def.SambaInclude || cfg.NFSExports != def.NFSExports || cfg.SambaMain != def.SambaMain || cfg.Declarative {
		t.Fatalf("import overrode host-local config: %+v", cfg)
	}
	got, _ = st.GetShare(ctx, "keep")
	if got.Comment != "imported" {
		t.Fatalf("import did not restore share: %+v", got)
	}
	ja, err := st.GetJob(ctx, "ja")
	if err != nil || ja.Name != "Beta" {
		t.Fatalf("job name swap failed: %+v err=%v", ja, err)
	}
	if _, err := st.ImportConfigBundle(ctx, nil, bundle, "admin"); err == nil {
		t.Fatal("expected nil host to be rejected")
	}
}

func TestShareHistoryIsPruned(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	sh := domain.Share{Name: "busy", Path: "/srv/busy", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}
	for i := 0; i < 210; i++ {
		if err := st.RecordShareHistory(ctx, sh, "update", "admin"); err != nil {
			t.Fatalf("RecordShareHistory: %v", err)
		}
	}
	hist, err := st.ListShareHistory(ctx, "busy", 500)
	if err != nil {
		t.Fatalf("ListShareHistory: %v", err)
	}
	if len(hist) != 200 {
		t.Fatalf("expected limit clamped to 200 entries, got %d", len(hist))
	}
	var n int
	db, err := store.OpenRawForTest(filepath.Join(dir, "diskyard.db"))
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT COUNT(*) FROM share_history WHERE share_name = 'busy'`).Scan(&n); err != nil {
		t.Fatalf("count history: %v", err)
	}
	if n != 200 {
		t.Fatalf("expected history pruned to 200 entries, got %d", n)
	}
}

func TestBundleRejectsConflictingSharesAndJobs(t *testing.T) {
	nfs := func(name, folder string, fsid int) domain.Share {
		return domain.Share{Name: name, Path: folder, NFS: domain.NFSConfig{
			Enabled: true, FSID: fsid, Clients: []domain.NFSClient{{Host: "10.0.0.0/24", Squash: domain.SquashRoot}},
		}}
	}
	for name, bundle := range map[string]store.ConfigBundle{
		"duplicate NFS directory": {Shares: []domain.Share{nfs("a", "/srv/a", 1), nfs("b", "/srv/a", 2)}},
		"duplicate NFS fsid":      {Shares: []domain.Share{nfs("a", "/srv/a", 1), nfs("b", "/srv/b", 1)}},
		"duplicate job id":        {Jobs: []domain.Job{{ID: "j", Name: "First", Kind: "snap.create"}, {ID: "j", Name: "Second", Kind: "snap.create"}}},
		"missing backup share":    {Jobs: []domain.Job{{ID: "j", Name: "Nightly", Kind: "backup.restic", Enabled: true, Spec: json.RawMessage(`{"repo":"/srv/repo","shareId":"absent"}`)}}},
	} {
		t.Run(name, func(t *testing.T) {
			bundle.Version, bundle.Config = store.ConfigBundleVersion, domain.DefaultConfig()
			if err := store.ValidateConfigBundle(bundle); err == nil {
				t.Fatal("accepted an inconsistent settings backup")
			}
		})
	}
}

func TestBundleRedactsAndRestoresAlertDestinations(t *testing.T) {
	ctx := t.Context()
	open := func() *store.Store {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "db"), filepath.Join(dir, "key"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return st
	}
	src := open()
	route := domain.AlertRoute{ID: "a", Name: "Health", Kind: "heartbeat", Enabled: true,
		Endpoint: "https://example.invalid/private-ping", Config: map[string]string{
			"failEndpoint": "https://example.invalid/private-failure", "intervalMinutes": "7",
		}}
	if err := src.UpsertAlertRoute(ctx, route, "private-bearer"); err != nil {
		t.Fatal(err)
	}
	b, err := src.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "private-") {
		t.Error("portable backup includes alert credentials")
	}
	if !slices.Contains(b.RedactedSecrets, "alert_route:a:endpoint") || !slices.Contains(b.RedactedSecrets, "alert_route:a:failEndpoint") {
		t.Error("missing instructions for re-entering route credentials")
	}
	restore := func(st *store.Store, b store.ConfigBundle) domain.AlertRoute {
		t.Helper()
		if _, err := st.ImportConfigBundle(ctx, driver.NewMock(), b, "admin"); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetAlertRoute(ctx, route.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := restore(src, b)
	if !got.Enabled || got.Endpoint != route.Endpoint || got.Config["failEndpoint"] != route.Config["failEndpoint"] || !got.HasSecret {
		t.Error("same-host restore did not keep the destination's credentials")
	}
	dst := open()
	got = restore(dst, b)
	if got.Enabled || got.Endpoint != "" || got.Config["failEndpoint"] != "" || got.Config["intervalMinutes"] != "7" {
		t.Error("fresh restore must leave an incomplete destination off and keep its settings")
	}
	again, err := dst.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if restore(dst, again).Enabled {
		t.Error("re-export re-enabled an incomplete destination")
	}
}

func TestRestoreRejectsChangedAlertTokenDestinations(t *testing.T) {
	for _, tc := range []struct{ kind, field, endpoint string }{
		{"heartbeat", "failEndpoint", "https://example.invalid/check"},
		{"pushover", "apiUrl", "fixture-user"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			st, err := store.Open(filepath.Join(dir, "db"), filepath.Join(dir, "key"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			const original = "https://example.invalid/original"
			route := domain.AlertRoute{ID: "a", Name: "original", Kind: tc.kind, Endpoint: tc.endpoint, Enabled: true, Config: map[string]string{tc.field: original}}
			if err := st.UpsertAlertRoute(ctx, route, "fixture-token"); err != nil {
				t.Fatal(err)
			}
			b, err := st.ExportConfigBundle(ctx)
			if err != nil {
				t.Fatal(err)
			}
			b.AlertRoutes[0].Name = "changed"
			b.AlertRoutes[0].Config = map[string]string{tc.field: "https://other.invalid/delivery"}
			if _, err := st.ImportConfigBundle(ctx, driver.NewMock(), b, "admin"); err == nil || !strings.Contains(err.Error(), "different destination") {
				t.Errorf("changed delivery target accepted or wrong error: %v", err)
			}
			got, err := st.GetAlertRoute(ctx, route.ID)
			if err != nil || got.Name != route.Name || got.Config[tc.field] != original || !got.HasSecret {
				t.Error("original route and token must survive rejected restore")
			}
		})
	}
}

func TestBundlePreservesPausedBackupAfterShareDeletion(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	host := driver.NewMock()
	sh, _, err := st.SaveShare(ctx, host, domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}, true)
	if err != nil {
		t.Fatal(err)
	}
	job := domain.Job{ID: "nightly", Name: "Nightly", Kind: "backup.restic", Enabled: true,
		Spec: json.RawMessage(`{"repo":"/srv/repo","shareId":"` + sh.ID + `"}`)}
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteShare(ctx, host, sh); err != nil {
		t.Fatal(err)
	}
	b, err := st.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportConfigBundle(ctx, host, b, "admin"); err != nil {
		t.Fatal(err)
	}
	jobs, err := st.ListJobs(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].Enabled || jobs[0].ID != job.ID {
		t.Fatalf("paused job lost or restarted: %+v, %v", jobs, err)
	}
}
