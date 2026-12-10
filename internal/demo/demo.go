// Package demo fills a fake host with sample data for "diskyard demo", a
// pretend server anyone may open. It runs on the dev host (system.DevHost),
// so no system command ever runs, and it never sees a real account.
package demo

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

// The caps on what visitors can create, so one visitor cannot fill the
// demo for everyone else.
const (
	MaxShares = 12
	MaxUsers  = 12
	// MaxFolders caps the folders visitors create; every reset removes
	// them.
	MaxFolders = 24
	// MaxRestores caps the restores from snapshots into each share, and
	// from each backup; every reset clears the counts and the restored
	// copies.
	MaxRestores = 20
)

// Folders are the directories under the share root; photos is left unshared
// so a visitor has somewhere to add a share, and projects is shared by a
// section written by hand in smb.conf, for the import.
var Folders = []string{"media", "photos", "documents", "scans", "backups", "projects"}

// Users are the sample share users, in uid order.
var Users = []string{"alice", "bob", "scanner"}

// Shares returns the sample shares for a share root.
func Shares(root string) []model.Share {
	noUsers := func() map[string]string { return map[string]string{} }
	noClients := func() []model.NFSClient { return []model.NFSClient{} }
	return []model.Share{
		{
			Name: "media", Path: filepath.Join(root, "media"), Comment: "Films and music",
			SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic, Users: noUsers(),
				PreviousVersions: true, PreviousVersionsFrom: model.VersionsZFS,
				Extra: map[string]string{"veto files": "/.DS_Store/Thumbs.db/", "delete veto files": "yes"}},
			NFS: model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "192.0.2.0/24", ReadOnly: true, Squash: model.SquashRoot}},
				BrowseSnapshots: true, SnapshotsFrom: model.VersionsZFS},
		},
		{
			Name: "documents", Path: filepath.Join(root, "documents"), Comment: "Household paperwork",
			SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPrivate,
				Users: map[string]string{"alice": model.PermRW, "bob": model.PermRO}, WindowsACLs: true, Audit: true},
			NFS: model.NFS{Clients: noClients()},
		},
		{
			Name: "scans", Path: filepath.Join(root, "scans"), Comment: "From the scanner",
			SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPrivate,
				Users: map[string]string{"scanner": model.PermRW, "alice": model.PermRO}, ForceGroup: "users"},
			NFS: model.NFS{Clients: noClients()},
		},
		{
			Name: "archive", Path: archivePath, Comment: "Finished projects",
			SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPrivate,
				Users: map[string]string{"alice": model.PermRW, "bob": model.PermRO}, PreviousVersions: true, PreviousVersionsFrom: model.VersionsBtrfs},
			NFS: model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "192.0.2.20", Squash: model.SquashRoot}},
				BrowseSnapshots: true, SnapshotsFrom: model.VersionsBtrfs},
		},
		{
			Name: "backups", Path: filepath.Join(root, "backups"), Comment: "Nightly backups",
			SMB: model.SMB{Browseable: true, Access: model.AccessPrivate, Users: noUsers()},
			NFS: model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "192.0.2.10", Squash: model.SquashRoot}}},
		},
	}
}

// Seed puts the whole fake host back to the sample data, saved at revision:
// folders, share users, the stand-in smb.conf (which includes the generated
// file and holds two shares written by hand, for the import) and
// /etc/exports, services all running, the disks, pool and backups (writeHealth),
// the connected clients (writeClients),
// the shares and the generated files. Start and
// every reset use it, so the demo always opens the same way, with nothing to
// warn about.
func Seed(ctx context.Context, sys *system.System, st *store.Store, revision int) error {
	runner, ok := sys.Runner.(*system.DevRunner)
	if !ok {
		return errors.New("the demo runs only on the fake host")
	}
	root := sys.Cfg.ShareRoots[0]
	// The folders visitors made go, and the sample folders get back the
	// mode a visitor may have changed; the recorded groups are forgotten.
	if err := sys.RemoveCreatedFolders(); err != nil {
		return err
	}
	for _, d := range Folders {
		p := sys.HostPath(filepath.Join(root, d))
		if err := os.MkdirAll(p, 0o755); err != nil {
			return err
		}
		if err := os.Chmod(p, 0o755); err != nil {
			return err
		}
	}
	if err := runner.ResetAccounts(Users...); err != nil {
		return err
	}
	// smb.conf with two sections written by hand and the include line,
	// /etc/exports with one line, and the documents share's audit log.
	if err := writeHandWritten(sys, time.Now()); err != nil {
		return err
	}
	// The disks, pool and backups, with times relative to now.
	if err := writeHealth(sys.Root, time.Now()); err != nil {
		return err
	}
	// The datasets, subvolumes and snapshots, and the snapshot runs.
	if err := writeVolumes(sys, time.Now()); err != nil {
		return err
	}
	// media's copy on backup.example.com, up to date, with its runs.
	if err := writeReplication(sys, app.FakeReplKeysDir(sys.Root), time.Now()); err != nil {
		return err
	}
	// The files restored from the offsite backup go, and documents gets
	// back its files.
	if err := resetBackupRestores(sys, time.Now()); err != nil {
		return err
	}
	// The sample folders inside them, and who may open each: after the
	// folders were emptied and got their files back.
	if err := seedPerms(ctx, sys, root); err != nil {
		return err
	}
	// The cloud mirror's pretend bucket and history, from the documents
	// share as it is now.
	if err := resetMirrors(sys, time.Now()); err != nil {
		return err
	}
	// Who is connected, relative to the start or reset.
	if err := writeClients(sys.Root, time.Now()); err != nil {
		return err
	}
	// Two folders from other servers: one connected, one down.
	if err := writeRemotes(sys, st, time.Now()); err != nil {
		return err
	}
	if runner.ServicesFile != "" {
		if err := os.Remove(runner.ServicesFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	state := model.State{Revision: revision, Shares: Shares(root)}
	if err := state.Validate(); err != nil {
		return err
	}
	if _, err := sys.Apply(ctx, &state); err != nil {
		return err
	}
	return st.Save(state)
}

// samplePerms are who may open the sample folders: the household's
// paperwork belongs to alice and the family group, with bob reading and
// what is made inside inheriting that; the scanner's drop folder lets
// alice read; the unshared photos folder is alice's and the family's.
// Folders not listed are root's, as a fresh host has them.
var samplePerms = []struct {
	path string
	p    system.FakePerms
}{
	{"documents", system.FakePerms{Owner: "alice", Group: "family", Mode: 0o2770, Users: map[string]uint8{"bob": 5}, Inherit: true}},
	{"documents/Taxes", system.FakePerms{Owner: "alice", Group: "family", Mode: 0o2750, Users: map[string]uint8{"bob": 5}, Inherit: true}},
	{"documents/2026", system.FakePerms{Owner: "alice", Group: "family", Mode: 0o2770, Users: map[string]uint8{"bob": 5}, Inherit: true}},
	{"documents/Letters", system.FakePerms{Owner: "alice", Group: "family", Mode: 0o2770, Users: map[string]uint8{"bob": 7}, Inherit: true}},
	{"scans", system.FakePerms{Owner: "scanner", Group: "users", Mode: 0o2775, Users: map[string]uint8{"alice": 5}}},
	{"scans/Inbox", system.FakePerms{Owner: "scanner", Group: "users", Mode: 0o2770}},
	{"photos", system.FakePerms{Owner: "alice", Group: "family", Mode: 0o2775}},
}

// seedPerms makes the sample folders inside documents and scans and gives
// them samplePerms. resetBackupRestores has emptied both before, so what a
// visitor made or changed is gone.
func seedPerms(ctx context.Context, sys *system.System, root string) error {
	for _, s := range samplePerms {
		p := filepath.Join(root, s.path)
		if err := os.MkdirAll(sys.HostPath(p), 0o755); err != nil {
			return err
		}
		if err := sys.SeedFakePerms(ctx, p, s.p); err != nil {
			return err
		}
	}
	return nil
}

// Open makes a demo host in dir, which must be private to this process, and
// fills it with the sample data.
func Open(ctx context.Context, dir string) (*app.App, error) {
	// backups.json and snapshots.json are read when the host is made, so
	// they go first.
	if err := writeHealth(dir, time.Now()); err != nil {
		return nil, err
	}
	if err := writeSnapshotsConfig(dir); err != nil {
		return nil, err
	}
	if err := writeReplicationsConfig(dir); err != nil {
		return nil, err
	}
	sys, err := system.DevHost(dir)
	if err != nil {
		return nil, err
	}
	a := app.New(sys, &store.Store{Path: sys.HostPath(sys.Cfg.StateFile)})
	a.Limits = app.Limits{Shares: MaxShares, Users: MaxUsers, Folders: MaxFolders}
	// A demo makes no outbound request, so it sends no notifications.
	a.PushOff = true
	// Nor may a visitor set up a destination for alerts or a heartbeat.
	a.NoOutbound = true
	a.Serving = true
	a.Limits.Restores = MaxRestores
	// The pretend restic takes its time restoring, so progress shows.
	if r, ok := sys.Runner.(*system.DevRunner); ok {
		r.ResticPace = ResticPace
		r.RclonePace = RclonePace
	}
	if _, err := Reset(ctx, a); err != nil {
		return nil, err
	}
	return a, nil
}

// Reset puts the sample data back under the same locks as any change and
// returns the new revision, always higher than before, so a page open across
// a reset is refused as stale rather than writing over the sample data.
func Reset(ctx context.Context, a *app.App) (int, error) {
	return a.Restore(ctx, func(ctx context.Context, revision int) error {
		return Seed(ctx, a.Sys, a.Store, revision)
	})
}

// RunResets resets the demo every interval until ctx is done. A reset that
// fails is logged and tried again at the next interval.
func RunResets(ctx context.Context, a *app.App, every time.Duration, logger *log.Logger) {
	if every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if rev, err := Reset(ctx, a); err != nil {
			logger.Printf("demo reset failed: %v", err)
		} else {
			logger.Printf("demo reset to the sample data (revision %d)", rev)
		}
	}
}
