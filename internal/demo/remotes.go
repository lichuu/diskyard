package demo

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/render"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

// demoRemotes are the demo's folders from other servers: an old NAS's
// photos over SMB, connected, and an archive over NFS on a server that is
// switched off, so the page shows both states. No share uses either, so
// the demo opens with nothing failed.
func demoRemotes(root string) []model.Remote {
	return []model.Remote{
		{Protocol: model.RemoteSMB, Server: "oldnas.example.com", Share: "Photos", MountPoint: filepath.Join(root, "old-nas-photos"),
			ReadOnly: true, User: "alice", Owner: "alice", Group: "users"},
		{Protocol: model.RemoteNFS, Server: "offline-archive.example.com", Export: "/export/archive",
			MountPoint: filepath.Join(root, "archive-server"), ReadOnly: true, OnDemand: false},
	}
}

// demoRemoteSaid is what the down one's last attempt said, as the journal
// would have it.
const demoRemoteSaid = "mount.nfs: Connection timed out"

// writeRemotes records the sample folders, writes their units under the
// fake root as diskyard would, makes their folders and sets which are
// mounted.
func writeRemotes(sys *system.System, st *store.Store, now time.Time) error {
	fake, ok := sys.Remotes.(*system.FakeRemotes)
	if !ok {
		return errors.New("the demo's folders from other servers need the fake host")
	}
	list := demoRemotes(sys.Cfg.ShareRoots[0])
	unitDir := sys.HostPath(system.RemoteUnitDir)
	if err := os.RemoveAll(unitDir); err != nil {
		return err
	}
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		return err
	}
	mounted := map[string][2]string{}
	var enabled []string
	said := map[string]string{}
	for i := range list {
		r := &list[i]
		if err := os.MkdirAll(sys.HostPath(r.MountPoint), 0o755); err != nil {
			return err
		}
		// Ids as the fake getent has them; the demo never mounts, so the
		// credentials file is named but never read.
		spec := render.RemoteMountSpec{}
		if r.Protocol == model.RemoteSMB {
			spec = render.RemoteMountSpec{UID: 1001, GID: 100, Credentials: "/var/lib/diskyard/secrets/remote-demo"}
		}
		unit := r.UnitName() + ".mount"
		if err := os.WriteFile(filepath.Join(unitDir, unit), []byte(render.RemoteMountUnit(r, spec)), 0o644); err != nil {
			return err
		}
		enabled = append(enabled, unit)
		if i == 0 {
			mounted[r.MountPoint] = [2]string{r.Source(), "cifs"}
		} else {
			said[unit] = demoRemoteSaid
		}
	}
	if err := system.SetFakeMounts(fake.File, mounted, enabled, said); err != nil {
		return err
	}
	return app.SeedRemotes(sys, st, list, now.Add(-30*24*time.Hour))
}
