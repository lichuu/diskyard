package declarative

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "diskyard.db"), filepath.Join(tmp, "master.key"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func sampleDeclarativeJSON(prune bool) string {
	doc := DeclarativeFile{
		Version: 1,
		Prune:   prune,
		Config: &domain.SystemConfig{
			ShareRoots:   []string{"/srv", "/mnt/pool"},
			ShareHost:    "nas.example.local",
			PublicURL:    "https://nas.example.local",
			SambaMain:    "/etc/samba/smb.conf",
			SambaInclude: "/etc/samba/diskyard.conf",
			NFSExports:   "/etc/exports.d/diskyard.exports",
		},
		Shares: []domain.Share{
			{
				Name:    "media",
				Path:    "/srv/media",
				Comment: "Movies and music",
				SMB: domain.SMBConfig{
					Enabled:              true,
					Browseable:           true,
					Access:               domain.AccessSecure,
					Users:                map[string]string{"alice": domain.PermRW},
					RecycleBin:           true,
					RecycleRetentionDays: 30,
				},
				NFS: domain.NFSConfig{
					Enabled: true,
					Clients: []domain.NFSClient{{Host: "192.0.2.0/24", ReadOnly: true, Squash: domain.SquashRoot}},
				},
			},
			{
				Name:    "documents",
				Path:    "/srv/documents",
				Comment: "Household documents",
				SMB: domain.SMBConfig{
					Enabled:    true,
					Browseable: true,
					Access:     domain.AccessPrivate,
					Users:      map[string]string{"alice": domain.PermRW, "bob": domain.PermRO},
				},
			},
		},
		Jobs: []domain.Job{
			{
				ID:       "job-snap-media",
				Name:     "Daily Media Snapshot",
				Kind:     "snap.create",
				Schedule: "0 2 * * *",
				Enabled:  true,
				Spec:     json.RawMessage(`{"shareName":"media","prefix":"daily","keepCount":14}`),
			},
		},
		AlertRoutes: []domain.AlertRoute{
			{
				ID:       "route-ntfy",
				Name:     "Homelab Ntfy",
				Kind:     "ntfy",
				Enabled:  true,
				Endpoint: "https://ntfy.sh/diskyard-test",
				MinLevel: "warning",
			},
		},
		RemoteMounts: []domain.RemoteMount{
			{
				ID:         "rm-archive",
				Name:       "archive-nas",
				Protocol:   "nfs",
				Source:     "192.0.2.50:/srv/archive",
				Mountpoint: "/mnt/remote/archive",
			},
		},
	}
	raw, _ := json.MarshalIndent(doc, "", "  ")
	return string(raw)
}

func TestLoadFileValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name:    "unsupported_version",
			body:    `{"version": 2}`,
			wantErr: "unsupported declarative version",
		},
		{
			name:    "unknown_top_level_field",
			body:    `{"version": 1, "bogus": true}`,
			wantErr: "unknown field",
		},
		{
			name:    "misspelled_smb_restriction",
			body:    `{"version":1,"shares":[{"name":"media","path":"/srv/media","smb":{"enabled":true,"access":"public","hostAllow":["192.0.2.1"]}}]}`,
			wantErr: "unknown field",
		},
		{
			name:    "duplicate_access",
			body:    `{"version":1,"shares":[{"name":"media","path":"/srv/media","smb":{"enabled":true,"access":"readonly","Access":"public"}}]}`,
			wantErr: "duplicate field",
		},
		{
			name:    "duplicate_shares_with_prune",
			body:    `{"version":1,"prune":true,"shares":[{"name":"media","path":"/srv/media","smb":{"enabled":true,"access":"readonly"}}],"\u0073hares":[]}`,
			wantErr: "duplicate field",
		},
		{
			name:    "trailing_garbage",
			body:    `{"version": 1} {"extra": true}`,
			wantErr: "trailing",
		},
		{
			name:    "invalid_config_share_root",
			body:    `{"version": 1, "config": {"shareRoots": ["relative/path"]}}`,
			wantErr: "shareRoots[0]",
		},
		{
			name:    "empty_config_share_roots",
			body:    `{"version": 1, "config": {"shareRoots": []}}`,
			wantErr: "shareRoots cannot be empty",
		},
		{
			name:    "invalid_public_url",
			body:    `{"version": 1, "config": {"publicUrl": "ftp://nas.local"}}`,
			wantErr: "publicUrl",
		},
		{
			name:    "invalid_share_path",
			body:    `{"version": 1, "shares": [{"name":"media","path":"relative","smb":{"enabled":true,"access":"public"}}]}`,
			wantErr: "shares[0]",
		},
		{
			name:    "duplicate_share_name_case_insensitive",
			body:    `{"version": 1, "shares": [{"name":"Media","path":"/srv/a","smb":{"enabled":true,"access":"public"}},{"name":"media","path":"/srv/b","smb":{"enabled":true,"access":"public"}}]}`,
			wantErr: "duplicate share name",
		},
		{
			name:    "invalid_job_kind",
			body:    `{"version": 1, "jobs": [{"id":"j1","name":"Bad","kind":"nope.kind","spec":{}}]}`,
			wantErr: "unknown job kind",
		},
		{
			name:    "invalid_job_cron",
			body:    `{"version": 1, "jobs": [{"id":"j1","name":"BadCron","kind":"snap.create","schedule":"not-a-cron","spec":{"shareName":"media"}}]}`,
			wantErr: "invalid cron",
		},
		{
			name:    "job_missing_id",
			body:    `{"version": 1, "jobs": [{"name":"NoID","kind":"snap.create","spec":{"shareName":"media"}}]}`,
			wantErr: "id is required",
		},
		{
			name:    "invalid_alert_route",
			body:    `{"version": 1, "alertRoutes": [{"id":"r1","name":"Bad","kind":"pigeon","endpoint":"https://x"}]}`,
			wantErr: "unsupported alert route kind",
		},
		{
			name:    "invalid_remote_mount",
			body:    `{"version": 1, "remoteMounts": [{"id":"m1","name":"bad","protocol":"ftp","source":"x","mountpoint":"/mnt/x"}]}`,
			wantErr: "protocol must be smb or nfs",
		},
		{
			name:    "duplicate_remote_mountpoint",
			body:    `{"version": 1, "remoteMounts": [{"id":"m1","name":"a","protocol":"nfs","source":"h:/a","mountpoint":"/mnt/same"},{"id":"m2","name":"b","protocol":"nfs","source":"h:/b","mountpoint":"/mnt/same"}]}`,
			wantErr: "duplicate mountpoint",
		},
	}

	tmp := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(tmp, tc.name+".json")
			if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
				t.Fatalf("write file: %v", err)
			}
			_, err := LoadFile(p)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestApplyIdempotentAndDeclarativeLock(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	host := driver.NewMock()

	declPath := filepath.Join(t.TempDir(), "diskyard.json")
	if err := os.WriteFile(declPath, []byte(sampleDeclarativeJSON(false)), 0o600); err != nil {
		t.Fatalf("write declarative file: %v", err)
	}

	// First Apply via ApplyDeclarativeFlag
	sum1, err := ApplyDeclarativeFlag(ctx, declPath, st, host)
	if err != nil {
		t.Fatalf("ApplyDeclarativeFlag failed: %v", err)
	}
	if !sum1.ConfigUpdated || sum1.SharesCreated != 2 || sum1.SharesUpdated != 0 || sum1.SharesUnchanged != 0 {
		t.Fatalf("unexpected first apply summary: %+v", sum1)
	}
	if sum1.JobsUpserted != 1 || sum1.AlertRoutesUpserted != 1 || sum1.RemoteMountsUpserted != 1 {
		t.Fatalf("unexpected secondary upserts: %+v", sum1)
	}

	// Verify cfg.Declarative = true lock and merged config fields
	cfg, err := st.GetConfig(ctx)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if !cfg.Declarative {
		t.Fatalf("expected cfg.Declarative = true after Apply")
	}
	if cfg.ShareHost != "nas.example.local" || len(cfg.ShareRoots) != 2 {
		t.Fatalf("unexpected applied config: %+v", cfg)
	}

	sharesBefore, err := st.ListShares(ctx)
	if err != nil || len(sharesBefore) != 2 {
		t.Fatalf("expected 2 shares, got %d (err=%v)", len(sharesBefore), err)
	}

	// Second Apply with identical file MUST be completely idempotent (no revision bumps, 0 created/updated).
	sum2, err := ApplyDeclarativeFlag(ctx, declPath, st, host)
	if err != nil {
		t.Fatalf("second ApplyDeclarativeFlag failed: %v", err)
	}
	if sum2.ConfigUpdated {
		t.Fatalf("expected ConfigUpdated=false on idempotent re-apply")
	}
	if sum2.SharesCreated != 0 || sum2.SharesUpdated != 0 || sum2.SharesUnchanged != 2 {
		t.Fatalf("expected 2 unchanged shares on re-apply, got %+v", sum2)
	}

	sharesAfter, err := st.ListShares(ctx)
	if err != nil {
		t.Fatalf("ListShares: %v", err)
	}
	for i := range sharesBefore {
		if sharesBefore[i].ID != sharesAfter[i].ID || sharesBefore[i].Revision != sharesAfter[i].Revision {
			t.Fatalf("share %s changed on idempotent apply: before=%+v after=%+v", sharesBefore[i].Name, sharesBefore[i], sharesAfter[i])
		}
	}

	// Modify one share and re-apply: only that share updates, preserving ID and incrementing revision.
	decl, err := LoadFile(declPath)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	decl.Shares[0].Comment = "Updated media description"
	sum3, err := Apply(ctx, st, host, decl)
	if err != nil {
		t.Fatalf("third Apply failed: %v", err)
	}
	if sum3.SharesUpdated != 1 || sum3.SharesUnchanged != 1 || sum3.SharesCreated != 0 {
		t.Fatalf("expected 1 updated and 1 unchanged share, got %+v", sum3)
	}
	media, err := st.GetShare(ctx, "media")
	if err != nil {
		t.Fatalf("GetShare(media): %v", err)
	}
	if media.Comment != "Updated media description" {
		t.Fatalf("expected updated comment, got %q", media.Comment)
	}
}

func TestApplyPruningAndNonPruning(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	host := driver.NewMock()

	// Seed pre-existing undeclared share, job, alert route, and remote mount.
	extraShare := domain.Share{
		Name: "legacy",
		Path: "/srv/backups",
		SMB:  domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}
	if _, _, err := st.SaveShare(ctx, host, extraShare, true); err != nil {
		t.Fatalf("seed legacy share: %v", err)
	}
	if err := st.UpsertJob(ctx, domain.Job{
		ID:       "job-legacy",
		Name:     "Legacy Scrub",
		Kind:     "maint.scrub",
		Schedule: "0 5 * * 0",
		Enabled:  true,
		Spec:     json.RawMessage(`{"kind":"zfs","pool":"tank"}`),
	}); err != nil {
		t.Fatalf("seed legacy job: %v", err)
	}
	if err := st.UpsertAlertRoute(ctx, domain.AlertRoute{
		ID:       "route-legacy",
		Name:     "Legacy Webhook",
		Kind:     "webhook",
		Enabled:  true,
		Endpoint: "https://example.com/hook",
		MinLevel: "warning",
	}, ""); err != nil {
		t.Fatalf("seed legacy route: %v", err)
	}
	if err := st.UpsertRemoteMount(ctx, domain.RemoteMount{
		ID:         "rm-legacy",
		Name:       "legacy-mount",
		Protocol:   "nfs",
		Source:     "192.0.2.9:/srv/old",
		Mountpoint: "/mnt/remote/legacy",
	}); err != nil {
		t.Fatalf("seed legacy mount: %v", err)
	}

	// 1. Apply with prune: false keeps all pre-existing resources.
	declNoPrune, err := Parse([]byte(sampleDeclarativeJSON(false)))
	if err != nil {
		t.Fatalf("Parse(prune=false): %v", err)
	}
	sumNoPrune, err := Apply(ctx, st, host, declNoPrune)
	if err != nil {
		t.Fatalf("Apply(prune=false): %v", err)
	}
	if sumNoPrune.SharesPruned != 0 || sumNoPrune.JobsPruned != 0 || sumNoPrune.AlertRoutesPruned != 0 {
		t.Fatalf("expected 0 pruned when prune=false, got %+v", sumNoPrune)
	}
	shares, _ := st.ListShares(ctx)
	if len(shares) != 3 {
		t.Fatalf("expected 3 shares (2 declared + 1 legacy), got %d", len(shares))
	}

	// 2. Apply with prune: true removes undeclared share, job, alert route, and remote mount.
	declPrune, err := Parse([]byte(sampleDeclarativeJSON(true)))
	if err != nil {
		t.Fatalf("Parse(prune=true): %v", err)
	}
	sumPrune, err := Apply(ctx, st, host, declPrune)
	if err != nil {
		t.Fatalf("Apply(prune=true): %v", err)
	}
	if sumPrune.SharesPruned != 1 || sumPrune.JobsPruned != 1 || sumPrune.AlertRoutesPruned != 1 || sumPrune.RemoteMountsPruned != 1 {
		t.Fatalf("expected 1 pruned of each resource type, got %+v", sumPrune)
	}
	shares, _ = st.ListShares(ctx)
	if len(shares) != 2 {
		t.Fatalf("expected 2 shares after prune, got %d", len(shares))
	}
	if _, err := st.GetShare(ctx, "legacy"); err != store.ErrNotFound {
		t.Fatalf("expected legacy share to be pruned, got err=%v", err)
	}
	jobsList, _ := st.ListJobs(ctx)
	if len(jobsList) != 1 || jobsList[0].ID != "job-snap-media" {
		t.Fatalf("expected only declared job after prune, got %+v", jobsList)
	}
	routes, _ := st.ListAlertRoutes(ctx)
	if len(routes) != 1 || routes[0].ID != "route-ntfy" {
		t.Fatalf("expected only declared alert route after prune, got %+v", routes)
	}
	mounts, _ := st.ListRemoteMounts(ctx)
	if len(mounts) != 1 || mounts[0].ID != "rm-archive" {
		t.Fatalf("expected only declared remote mount after prune, got %+v", mounts)
	}
}

func TestApplyRefusesConflictingNFSExportsBeforeChangingAccess(t *testing.T) {
	for _, tc := range []struct {
		name     string
		retained bool
		path     string
		fsid     int
	}{
		{"duplicate folder in file", false, "/srv/media", 9},
		{"duplicate fsid in file", false, "/srv/documents", 8},
		{"duplicate folder with retained export", true, "/srv/media", 9},
		{"duplicate fsid with retained export", true, "/srv/documents", 8},
		{"fsid released too late", true, "/srv/documents", 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st := openTestStore(t)
			host := driver.NewMock()
			private := domain.Share{Name: "private", Path: "/srv/backups", SMB: domain.SMBConfig{
				Enabled: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRO},
			}}
			saved, _, err := st.SaveShare(ctx, host, private, true)
			if err != nil {
				t.Fatal(err)
			}
			public := private
			public.SMB = domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}
			clients := []domain.NFSClient{{Host: "192.0.2.1", ReadOnly: true, Squash: domain.SquashRoot}}
			first := domain.Share{Name: "first", Path: "/srv/media", NFS: domain.NFSConfig{Enabled: true, Clients: clients, FSID: 8}}
			second := domain.Share{Name: "second", Path: tc.path, NFS: domain.NFSConfig{Enabled: true, Clients: clients, FSID: tc.fsid}}
			decl := DeclarativeFile{Version: 1, Shares: []domain.Share{public, second}}
			if tc.name == "fsid released too late" {
				moved := first
				moved.NFS.FSID = 10
				decl.Shares = append(decl.Shares, moved)
			}
			if tc.retained {
				if _, _, err := st.SaveShare(ctx, host, first, true); err != nil {
					t.Fatal(err)
				}
			} else {
				decl.Shares = append(decl.Shares, first)
				if err := decl.Validate(); err == nil {
					t.Error("accepted conflicting NFS exports in one file")
				}
			}
			if _, err := Apply(ctx, st, host, decl); err == nil {
				t.Fatal("applied conflicting NFS exports")
			}
			if got, err := st.GetShare(ctx, private.Name); err != nil || got.Revision != saved.Revision || got.SMB.Access != domain.AccessPrivate {
				t.Errorf("invalid file changed private share: %+v, %v", got, err)
			}
			if _, locked, err := st.GetDeclarativeLock(ctx); err != nil || locked {
				t.Errorf("invalid file changed the declarative lock: locked=%t, err=%v", locked, err)
			}
		})
	}
}

func TestApplyDeclarativeFlagEmptyPathNoOpAndInvalidDoesNotTouchStore(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	host := driver.NewMock()

	// Empty path is a clean no-op and does NOT lock Declarative=true.
	sum, err := ApplyDeclarativeFlag(ctx, "", st, host)
	if err != nil {
		t.Fatalf("empty path should be no-op, got %v", err)
	}
	if sum.ConfigUpdated || sum.SharesCreated != 0 {
		t.Fatalf("expected zero summary for empty path, got %+v", sum)
	}
	cfg, _ := st.GetConfig(ctx)
	if cfg.Declarative {
		t.Fatalf("empty path must not set Declarative=true")
	}

	// Invalid file fails before touching SQLite.
	badPath := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badPath, []byte(`{"version":1,"shares":[{"name":"ok","path":"/srv/ok","smb":{"enabled":true,"access":"public"}},{"name":"bad","path":"not-abs","smb":{"enabled":true,"access":"public"}}]}`), 0o600); err != nil {
		t.Fatalf("write bad file: %v", err)
	}
	if _, err := ApplyDeclarativeFlag(ctx, badPath, st, host); err == nil {
		t.Fatalf("expected validation error for bad declarative file")
	}
	shares, _ := st.ListShares(ctx)
	if len(shares) != 0 {
		t.Fatalf("invalid declarative file must not touch SQLite; found %d shares", len(shares))
	}
	cfg, _ = st.GetConfig(ctx)
	if cfg.Declarative {
		t.Fatalf("invalid declarative file must not flip Declarative=true")
	}
}

// A pull job inside the share roots the database already holds must be
// accepted when the file declares no roots of its own, and one inside the
// roots the file declares must be accepted too: the check follows the config
// this apply produces, not the built-in defaults.
func TestApplyValidatesJobsAgainstEffectiveShareRoots(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	host := driver.NewMock()

	cfg := domain.DefaultConfig()
	cfg.ShareRoots = []string{"/data"}
	if err := st.SaveConfig(ctx, cfg); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	pull := domain.Job{
		ID:      "job-pull",
		Name:    "Pull laptop",
		Kind:    "backup.pull.ssh",
		Enabled: true,
		Spec:    json.RawMessage(`{"sshHost":"backup@192.0.2.9","remotePath":"/home/me","destPath":"/data/pulled"}`),
	}
	raw, _ := json.Marshal(DeclarativeFile{Version: 1, Jobs: []domain.Job{pull}})
	path := filepath.Join(t.TempDir(), "decl.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sum, err := ApplyDeclarativeFlag(ctx, path, st, host)
	if err != nil {
		t.Fatalf("apply with database roots /data: %v", err)
	}
	if sum.JobsUpserted != 1 {
		t.Fatalf("expected the pull job upserted, got %+v", sum)
	}

	// Outside every effective root: still refused, and nothing is written.
	bad := pull
	bad.ID = "job-pull-2"
	bad.Name = "Pull elsewhere"
	bad.Spec = json.RawMessage(`{"sshHost":"backup@192.0.2.9","remotePath":"/home/me","destPath":"/srv/pulled"}`)
	if _, err := Apply(ctx, st, host, DeclarativeFile{Version: 1, Jobs: []domain.Job{bad}}); err == nil || !strings.Contains(err.Error(), "outside allowed share roots") {
		t.Fatalf("expected destPath outside /data refused, got %v", err)
	}
	if _, err := st.GetJob(ctx, "job-pull-2"); err == nil {
		t.Fatalf("refused job was written")
	}

	// Roots declared in the file win over the database's.
	declared := DeclarativeFile{
		Version: 1,
		Config:  &domain.SystemConfig{ShareRoots: []string{"/tank"}},
		Jobs:    []domain.Job{{ID: "job-pull", Name: "Pull laptop", Kind: "backup.pull.ssh", Enabled: true, Spec: json.RawMessage(`{"sshHost":"backup@192.0.2.9","remotePath":"/home/me","destPath":"/tank/pulled"}`)}},
	}
	if err := declared.Validate(); err != nil {
		t.Fatalf("Validate with declared roots /tank: %v", err)
	}
	if _, err := Apply(ctx, st, host, declared); err != nil {
		t.Fatalf("apply with declared roots /tank: %v", err)
	}
}

// Changing a remote mount's mountpoint or source must take the old mount
// down; the startup reconciler only mounts what is not mounted at the new
// mountpoint, so the old one would otherwise stay mounted and untracked.
func TestApplyUnmountsChangedRemoteMount(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	host := driver.NewMock()

	old := domain.RemoteMount{ID: "rm-a", Name: "archive", Protocol: "nfs", Source: "192.0.2.50:/srv/a", Mountpoint: "/mnt/remote/a"}
	if _, err := Apply(ctx, st, host, DeclarativeFile{Version: 1, RemoteMounts: []domain.RemoteMount{old}}); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if err := host.MountRemote(ctx, old, ""); err != nil {
		t.Fatal(err)
	}

	// Unchanged: left mounted.
	if _, err := Apply(ctx, st, host, DeclarativeFile{Version: 1, RemoteMounts: []domain.RemoteMount{old}}); err != nil {
		t.Fatalf("unchanged apply: %v", err)
	}
	if !host.IsMounted(ctx, old.Mountpoint) {
		t.Fatalf("unchanged mount was unmounted")
	}

	moved := old
	moved.Mountpoint = "/mnt/remote/b"
	if _, err := Apply(ctx, st, host, DeclarativeFile{Version: 1, RemoteMounts: []domain.RemoteMount{moved}}); err != nil {
		t.Fatalf("moved apply: %v", err)
	}
	if host.IsMounted(ctx, old.Mountpoint) {
		t.Fatalf("old mountpoint %s still mounted after the mount moved", old.Mountpoint)
	}
	mounts, err := st.ListRemoteMounts(ctx)
	if err != nil || len(mounts) != 1 || mounts[0].Mountpoint != moved.Mountpoint {
		t.Fatalf("expected the stored mount moved to %s, got %+v (err=%v)", moved.Mountpoint, mounts, err)
	}
}

type stuckMountHost struct {
	*driver.MockHost
	mounted    bool
	unmountErr error
	unmounts   int
}

func (h *stuckMountHost) IsMounted(context.Context, string) bool { return h.mounted }
func (h *stuckMountHost) UnmountRemote(context.Context, string) error {
	h.unmounts++
	return h.unmountErr
}

// A mount whose server is off does not look mounted. It is unmounted all the
// same, and one that cannot be is named without keeping the server down.
func TestApplyUnmountsAChangedMountThatDoesNotAnswer(t *testing.T) {
	old := domain.RemoteMount{ID: "rm-a", Name: "archive", Protocol: "nfs", Source: "192.0.2.50:/srv/a", Mountpoint: "/mnt/remote/a"}
	moved := old
	moved.Mountpoint = "/mnt/remote/b"
	for _, tc := range []struct {
		mounted    bool
		unmountErr error
		warnings   int
		wantErr    bool
	}{{false, nil, 0, false}, {false, errors.New("no answer"), 1, false}, {true, errors.New("target is busy"), 0, true}} {
		st := openTestStore(t)
		host := &stuckMountHost{MockHost: driver.NewMock(), mounted: tc.mounted, unmountErr: tc.unmountErr}
		if _, err := Apply(t.Context(), st, host, DeclarativeFile{Version: 1, RemoteMounts: []domain.RemoteMount{old}}); err != nil {
			t.Fatal(err)
		}
		sum, err := Apply(t.Context(), st, host, DeclarativeFile{Version: 1, RemoteMounts: []domain.RemoteMount{moved}})
		if host.unmounts != 1 || (err != nil) != tc.wantErr || len(sum.Warnings) != tc.warnings {
			t.Errorf("mounted %t, unmount %v: %d unmounts, error %v, warnings %q", tc.mounted, tc.unmountErr, host.unmounts, err, sum.Warnings)
		}
	}
}

func TestEmptySignOnRulesReapply(t *testing.T) {
	st, host := openTestStore(t), driver.NewMock()
	decl := DeclarativeFile{Version: 1, Config: &domain.SystemConfig{OIDC: &domain.OIDCConfig{
		AdminGroups: []string{}, AdminEmails: []string{}, AdminSubjects: []string{},
		ViewerGroups: []string{}, ViewerEmails: []string{}, ViewerSubjects: []string{},
		MemberGroups: []string{}, MemberEmails: []string{}, MemberSubjects: []string{},
	}}}
	for _, wantChange := range []bool{true, false} {
		sum, err := Apply(t.Context(), st, host, decl)
		if err != nil || sum.ConfigUpdated != wantChange {
			t.Fatalf("want config change %t, got %+v, %v", wantChange, sum, err)
		}
	}
}

func TestDeclaredMoveUsesSavedRule(t *testing.T) {
	st, host := openTestStore(t), driver.NewMock()
	ctx := t.Context()
	rule, err := st.CreatePlacementDraft(ctx, domain.PlacementRule{
		ClientPath: "/srv/media", Direction: "off",
		Primary: domain.PlacementTier{Directories: []string{"/mnt/disk/media"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := domain.Job{ID: "move", Name: "Move media", Kind: "placement.move", Schedule: "0 2 * * *"}
	decl := DeclarativeFile{Version: 1, Jobs: []domain.Job{job}}
	decl.Jobs[0].Spec = json.RawMessage(`{"ruleId":"missing"}`)
	if _, err := Apply(ctx, st, host, decl); err == nil || !strings.Contains(err.Error(), "no folder rule") {
		t.Fatalf("missing rule: %v", err)
	}
	decl.Jobs[0].Spec = json.RawMessage(`{"ruleId":"` + rule.ID + `","closeFolder":true,"consentBy":"admin","consentAt":"2026-01-01T00:00:00Z"}`)
	if _, err := Apply(ctx, st, host, decl); err == nil || !strings.Contains(err.Error(), "consent") {
		t.Errorf("file supplied its own consent: %v", err)
	}
	decl.Jobs[0].Spec = json.RawMessage(`{"ruleId":"` + rule.ID + `"}`)
	if err := decl.Validate(); err != nil {
		t.Errorf("validate: %v", err)
	}
	if _, err := Apply(ctx, st, host, decl); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetJob(ctx, job.ID); err != nil || string(got.Spec) != string(decl.Jobs[0].Spec) {
		t.Fatalf("saved move: %+v, %v", got, err)
	}
}
