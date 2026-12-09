package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/sched"
	"diskyard/internal/snap"
	"diskyard/internal/storage"
	"diskyard/internal/system"
)

// Datasets, limits and snapshots of share folders (DESIGN.md, "Datasets,
// limits and snapshots"). Reads run here, in any process. Changes run as
// root outside the web service's sandbox: the web service hands each one to
// diskyard-volume@.service and waits for it (volumeDo); the command line
// and the stdio MCP server, which run as root, make them in their own
// process. Scheduled snapshots run in diskyard-snapshot@SHARE.service,
// started by the daemon like pool maintenance.

// volumeState is App's share of the volumes.
type volumeState struct {
	mu sync.Mutex
	// cache is the last look at every share's folder, kept fresh by
	// RunMonitor and read by the page, the alerts and /metrics.
	cache shared[volumesReport]
	// running is set by RunSnapshots; tick is replaced by tests.
	running bool
	tick    time.Duration
	// settingsErr is the last settings.json error the scheduler logged.
	settingsErr string
	// fakeRuns are the runs going on in this process on the fake host.
	fakeRuns map[string]bool
}

// volumesReport is one look at every share's folder.
type volumesReport struct {
	views []VolumeView
	// err says why the stored shares could not be read.
	err string
}

const (
	// volumesMaxAge is how long a look at every share is reused by a page.
	volumesMaxAge = time.Minute
	// snapshotOverdue is how late a scheduled run may be before it is a
	// problem.
	snapshotOverdue = 30 * time.Minute
)

// VolumeView is a share's folder: GET /api/volumes and GET
// /api/shares/{name}/volume.
type VolumeView struct {
	Share string `json:"share"`
	Path  string `json:"path"`
	// Kind is directory, dataset or subvolume.
	Kind string `json:"kind"`
	// Filesystem is zfs, btrfs, ext4 and so on; "" when unknown.
	Filesystem string `json:"filesystem"`
	// Dataset is the ZFS dataset (the folder's own, or the one it is in);
	// "" off ZFS.
	Dataset string `json:"dataset"`
	// SubvolumeID is a Btrfs subvolume's id; 0 otherwise.
	SubvolumeID uint64 `json:"subvolumeId"`
	// Pool is the storage pool the folder is on: a ZFS pool, an mdadm
	// array, a Btrfs filesystem, an LVM volume group, a mergerfs or
	// SnapRAID array (storage.PoolOf). Null when it is on none, or before
	// the storage report has been read once.
	Pool *storage.PoolRef `json:"pool"`
	// UsedBytes is the share's own data (ZFS referenced, Btrfs quota
	// group referenced); null when the filesystem does not say.
	UsedBytes *int64 `json:"usedBytes"`
	// LimitBytes is the limit (ZFS refquota, Btrfs quota group
	// max_referenced); null for none.
	LimitBytes *int64 `json:"limitBytes"`
	// SnapshotsBytes is what the snapshots alone hold (ZFS
	// usedbysnapshots); null when the filesystem does not say.
	SnapshotsBytes *int64 `json:"snapshotsBytes"`
	CanSetLimit    bool   `json:"canSetLimit"`
	// LimitReason says why no limit can be set; "" when one can.
	LimitReason string          `json:"limitReason"`
	Snapshots   SnapshotSummary `json:"snapshots"`
	// SnapshotDir is where the snapshots are inside the folder, relative
	// to it: .zfs/snapshot or .snapshots; "" for a plain folder.
	SnapshotDir      string           `json:"snapshotDir"`
	PreviousVersions VersionsView     `json:"previousVersions"`
	NFSSnapshots     NFSSnapshotsView `json:"nfsSnapshots"`
	// Error says why the folder could not be read; the rest is then
	// empty.
	Error string `json:"error"`
}

// SnapshotSummary is a share's snapshots in brief.
type SnapshotSummary struct {
	CanSnapshot bool `json:"canSnapshot"`
	// Reason says why the folder cannot have snapshots.
	Reason string `json:"reason"`
	// Count is every snapshot; Diskyard those diskyard made.
	Count    int `json:"count"`
	Diskyard int `json:"diskyard"`
	// Newest is when the newest snapshot (anyone's) was taken.
	Newest *time.Time `json:"newest"`
	// Schedule is the share's "snapshots" entry; null without one.
	Schedule *SnapshotScheduleView `json:"schedule"`
	// ScheduleSource is "config" for a schedule in the config file (the
	// page cannot change it), "page" for one set on the page, "" for none.
	ScheduleSource string     `json:"scheduleSource"`
	NextRun        *time.Time `json:"nextRun"`
	// LastRun is the latest scheduled run; null when none.
	LastRun *snap.Record `json:"lastRun"`
	Running bool         `json:"running"`
	// StartError says why the daemon could not start the last run.
	StartError string `json:"startError"`
	// ListError says why the snapshots could not be listed.
	ListError string `json:"listError"`
}

// SnapshotScheduleView is a share's schedule as the config has it.
type SnapshotScheduleView struct {
	Keep       system.SnapshotKeep `json:"keep"`
	At         string              `json:"at"`
	Weekday    string              `json:"weekday"`
	DayOfMonth int                 `json:"dayOfMonth"`
	// Text says it in words.
	Text string `json:"text"`
}

// VersionsView is whether the share shows its snapshots as Previous
// Versions.
type VersionsView struct {
	Enabled   bool `json:"enabled"`
	CanEnable bool `json:"canEnable"`
	// Reason says why it cannot be turned on; "" when it can.
	Reason string `json:"reason"`
	// Where says where SMB clients find the snapshots; "" for a folder
	// that cannot have them.
	Where string `json:"where"`
}

// NFSSnapshotsView is whether NFS clients can browse the share's
// snapshots, and where they find them.
type NFSSnapshotsView struct {
	Enabled   bool `json:"enabled"`
	CanEnable bool `json:"canEnable"`
	// Reason says why it cannot be turned on; "" when it can.
	Reason string `json:"reason"`
	// Path is where a client finds the snapshots, relative to where it
	// mounted the share: .zfs/snapshot or .snapshots, each snapshot a
	// directory in it; "" for a folder that cannot have them.
	Path string `json:"path"`
	// Listed says whether the directory shows in a listing; a ZFS
	// dataset with snapdir=hidden (the default) hides .zfs, and a client
	// reaches it by typing the path.
	Listed bool `json:"listed"`
	// AlwaysVisible says clients see the snapshots whether or not
	// browsing is on: Btrfs snapshots are in the share's folder.
	AlwaysVisible bool `json:"alwaysVisible"`
	// Where says it in a sentence for a person.
	Where string `json:"where"`
}

// VolumesView is GET /api/volumes.
type VolumesView struct {
	Volumes   []VolumeView `json:"volumes"`
	CheckedAt time.Time    `json:"checkedAt"`
}

// SnapshotView is one snapshot.
type SnapshotView struct {
	Name    string     `json:"name"`
	Created *time.Time `json:"created"`
	// Origin is scheduled or manual (diskyard made it) or other.
	Origin string `json:"origin"`
	// Period is a scheduled snapshot's period; "" otherwise.
	Period string `json:"period"`
	// UsedBytes is what deleting it frees; ReferencedBytes all it refers
	// to. Null when the filesystem does not say.
	UsedBytes       *int64 `json:"usedBytes"`
	ReferencedBytes *int64 `json:"referencedBytes"`
	// CanDelete is set for diskyard's own snapshots only.
	CanDelete bool `json:"canDelete"`
	// KeptAs is the period retention keeps a scheduled snapshot for; ""
	// when the next run removes it, or for a snapshot retention never
	// touches.
	KeptAs string `json:"keptAs"`
}

// SnapshotsView is GET /api/shares/{name}/snapshots.
type SnapshotsView struct {
	Share  string     `json:"share"`
	Volume VolumeView `json:"volume"`
	// Snapshots are newest first.
	Snapshots []SnapshotView `json:"snapshots"`
	CheckedAt time.Time      `json:"checkedAt"`
}

// SnapshotCreated is POST /api/shares/{name}/snapshots.
type SnapshotCreated struct {
	Share    string `json:"share"`
	Snapshot string `json:"snapshot"`
}

// FolderOptionsView is GET /api/folders/options.
type FolderOptionsView struct {
	Path    string                `json:"path"`
	Options []system.FolderOption `json:"options"`
}

// Origins of a snapshot.
const (
	OriginScheduled = "scheduled"
	OriginManual    = "manual"
	OriginOther     = "other"
)

// snapKey is a share's key in the snapshot state: its name in lower case,
// so a rename that only changes case keeps its history.
func snapKey(share string) string { return strings.ToLower(share) }

func (a *App) snapDir(share string) string { return snap.Dir(a.stateDir(), share) }

// SnapshotUnit is the unit that runs a share's scheduled snapshots.
func SnapshotUnit(share string) string { return "diskyard-snapshot@" + snapKey(share) + ".service" }

// VolumeUnit is the unit that makes one change for the web service.
func VolumeUnit(id string) string { return "diskyard-volume@" + id + ".service" }

// snapshotAccess fills in where clients find the snapshots of a share whose
// folder can have them.
func snapshotAccess(v *VolumeView, vol system.Volume, sh model.Share) {
	dir := system.SnapshotDir(vol)
	v.SnapshotDir = dir
	v.PreviousVersions.Where = "In Windows, a file's or folder's Properties, Previous Versions; other SMB clients open @GMT-YYYY.MM.DD-HH.MM.SS (UTC) as a folder in the share."
	if sh.SMB.Enabled {
		v.PreviousVersions.CanEnable = true
	} else {
		v.PreviousVersions.Reason = "Previous Versions are a Windows feature of SMB; turn SMB on for this share first."
	}
	n := &v.NFSSnapshots
	n.Path = dir
	switch vol.Kind {
	case system.KindDataset:
		n.Listed = vol.SnapDir == "visible"
		n.Where = "Under the mount, in " + dir + "/<snapshot>, read-only."
		if !n.Listed {
			n.Where += " The dataset hides .zfs from listings (snapdir=hidden), so type the path; it is there."
		}
	case system.KindSubvolume:
		n.Listed, n.AlwaysVisible = true, true
		n.Where = "Under the mount, in " + dir + "/<snapshot>, read-only. On Btrfs the snapshots are inside the share's folder, so NFS and SMB clients see " + dir + " whether or not this is on."
	}
	if sh.NFS.Enabled {
		n.CanEnable = true
	} else {
		n.Reason = "This is for NFS clients; turn NFS on for this share first."
	}
}

// findShare finds a stored share by name, ignoring case.
func (a *App) findShare(name string) (model.Share, error) {
	st, err := a.load()
	if err != nil {
		return model.Share{}, err
	}
	i := st.Find(name)
	if i < 0 {
		return model.Share{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no share named %q.", name)}
	}
	return st.Shares[i], nil
}

// scheduleView is a share's "snapshots" entry for the API.
func snapScheduleView(e system.SnapshotConfig) *SnapshotScheduleView {
	return &SnapshotScheduleView{Keep: e.Keep, At: e.TimeOfDay(), Weekday: e.Day(), DayOfMonth: e.MonthDay(), Text: snap.Describe(e)}
}

// volumeView looks at one share's folder and its snapshots.
func (a *App) volumeView(ctx context.Context, sh model.Share) (VolumeView, []system.VolumeSnapshot) {
	v := VolumeView{Share: sh.Name, Path: sh.Path, Kind: system.KindDirectory}
	v.PreviousVersions.Enabled = sh.SMB.PreviousVersions
	v.NFSSnapshots.Enabled = sh.NFS.BrowseSnapshots
	a.fillSchedule(sh.Name, &v.Snapshots)
	vol, err := a.Sys.InspectFolder(ctx, sh.Path)
	if err != nil {
		v.Error = a.Sys.Scrub(err.Error())
		v.LimitReason = "The folder could not be read."
		v.Snapshots.Reason = v.LimitReason
		v.PreviousVersions.Reason = v.LimitReason
		v.NFSSnapshots.Reason = v.LimitReason
		return v, nil
	}
	v.Kind, v.Filesystem, v.Dataset, v.SubvolumeID = vol.Kind, vol.Filesystem, vol.Dataset, vol.SubvolumeID
	v.UsedBytes, v.LimitBytes, v.SnapshotsBytes = vol.UsedBytes, vol.LimitBytes, vol.SnapshotsBytes
	v.CanSetLimit, v.LimitReason = vol.CanLimit, a.Sys.Scrub(vol.LimitReason)
	if !vol.Snapshottable() {
		why := a.Sys.Scrub(system.NotSnapshottable(vol))
		v.Snapshots.Reason, v.PreviousVersions.Reason, v.NFSSnapshots.Reason = why, why, why
		return v, nil
	}
	v.Snapshots.CanSnapshot = true
	snapshotAccess(&v, vol, sh)
	if why := system.SnapshotsHidden(vol); why != "" {
		why = a.Sys.Scrub(why)
		v.PreviousVersions.CanEnable, v.PreviousVersions.Reason = false, why
		v.NFSSnapshots.CanEnable, v.NFSSnapshots.Reason = false, why
	}
	list, err := a.Sys.ListSnapshots(ctx, vol)
	if err != nil {
		v.Snapshots.ListError = a.Sys.Scrub(err.Error())
		return v, nil
	}
	v.Snapshots.Count = len(list)
	for _, s := range list {
		if _, _, ok := model.ParseSnapshotName(s.Name); ok {
			v.Snapshots.Diskyard++
		}
		if s.Created != nil && (v.Snapshots.Newest == nil || s.Created.After(*v.Snapshots.Newest)) {
			t := *s.Created
			v.Snapshots.Newest = &t
		}
	}
	return v, list
}

// fillSchedule adds the schedule, the next and last runs and whether a run
// is going on.
func (a *App) fillSchedule(share string, s *SnapshotSummary) {
	dir := a.snapDir(share)
	held := sched.Held(dir) || a.fakeRunning(share)
	s.Running = held
	if rec, err := snap.ReadRecord(dir); err == nil {
		s.LastRun = snap.Effective(rec, held)
	}
	e, src, ok := a.snapshotEntry(share)
	if !ok {
		return
	}
	s.Schedule = snapScheduleView(e)
	s.ScheduleSource = src
	if t := snap.NextRun(e, a.now().Local()); !t.IsZero() {
		s.NextRun = &t
	}
	if st, err := snap.ReadScheduler(dir); err == nil {
		s.StartError = a.Sys.Scrub(st.StartError)
	}
}

// readVolumes looks at every share's folder.
func (a *App) readVolumes(ctx context.Context) volumesReport {
	st, err := a.load()
	if err != nil {
		return volumesReport{err: err.Error()}
	}
	out := volumesReport{views: []VolumeView{}}
	for _, sh := range st.Sorted() {
		v, _ := a.volumeView(ctx, sh)
		out.views = append(out.views, v)
	}
	return out
}

// Volumes is every share's folder: what it is, its size and limit, and its
// snapshots in brief. One look is shared for a minute; refresh looks again.
func (a *App) Volumes(ctx context.Context, refresh bool) (VolumesView, error) {
	fresh := func(age time.Duration) bool { return !refresh && age < volumesMaxAge }
	r, at, err := a.vols.cache.get(ctx, a.now, fresh, healthDeadline, a.readVolumes)
	if err != nil {
		return VolumesView{}, err
	}
	if r.err != "" {
		return VolumesView{}, &Error{Code: CodeInternal, Msg: r.err}
	}
	views := append([]VolumeView{}, r.views...)
	for i := range views {
		views[i].Pool = a.poolOf(views[i])
	}
	return VolumesView{Volumes: views, CheckedAt: at}, nil
}

// poolOf finds the pool of a share's folder in the last storage report,
// without reading the disks for it: the folders are looked at more often
// than the disks, and a pool is a label here.
func (a *App) poolOf(v VolumeView) *storage.PoolRef {
	rep, ok := a.health.storage.last()
	if !ok || v.Error != "" {
		return nil
	}
	return storage.PoolOf(rep, v.Path, v.Dataset)
}

// forgetVolumes makes the next look read the folders again, after a
// change.
func (a *App) forgetVolumes() { a.vols.cache.forget() }

// ShareVolume looks at one share's folder now.
func (a *App) ShareVolume(ctx context.Context, name string) (VolumeView, error) {
	sh, err := a.findShare(name)
	if err != nil {
		return VolumeView{}, err
	}
	v, _ := a.volumeView(ctx, sh)
	v.Pool = a.poolOf(v)
	return v, nil
}

// ShareSnapshots lists a share's snapshots, newest first, with which
// retention keeps.
func (a *App) ShareSnapshots(ctx context.Context, name string) (SnapshotsView, error) {
	sh, err := a.findShare(name)
	if err != nil {
		return SnapshotsView{}, err
	}
	v, list := a.volumeView(ctx, sh)
	out := SnapshotsView{Share: sh.Name, Volume: v, Snapshots: []SnapshotView{}, CheckedAt: a.now().UTC()}
	if v.Error != "" {
		return out, &Error{Code: CodeInternal, Msg: v.Error}
	}
	if v.Snapshots.ListError != "" {
		return out, &Error{Code: CodeInternal, Msg: v.Snapshots.ListError}
	}
	if !v.Snapshots.CanSnapshot {
		return out, nil
	}
	names := make([]string, 0, len(list))
	for _, s := range list {
		names = append(names, s.Name)
	}
	keep := map[string]string{}
	if e, _, ok := a.snapshotEntry(sh.Name); ok {
		keep = snap.Plan(e, snap.Scheduled(names), a.now()).Keep
	}
	for i := len(list) - 1; i >= 0; i-- {
		s := list[i]
		sv := SnapshotView{Name: s.Name, Created: s.Created, Origin: OriginOther, UsedBytes: s.UsedBytes, ReferencedBytes: s.ReferencedBytes}
		if kind, _, ok := model.ParseSnapshotName(s.Name); ok {
			sv.CanDelete = true
			sv.Origin = OriginManual
			if kind != model.SnapManual {
				sv.Origin, sv.Period, sv.KeptAs = OriginScheduled, kind, keep[s.Name]
			}
		}
		out.Snapshots = append(out.Snapshots, sv)
	}
	return out, nil
}

// FolderOptions says what a new folder at path could be made as: a plain
// folder, a ZFS dataset or a Btrfs subvolume, each with whether it is
// available and whether it can have a limit, and why not.
func (a *App) FolderOptions(ctx context.Context, path string) (FolderOptionsView, error) {
	opts, err := a.Sys.FolderOptions(ctx, path)
	if err != nil {
		return FolderOptionsView{}, hostError(err)
	}
	for i := range opts {
		opts[i].Reason = a.Sys.Scrub(opts[i].Reason)
		opts[i].LimitReason = a.Sys.Scrub(opts[i].LimitReason)
	}
	return FolderOptionsView{Path: path, Options: opts}, nil
}

// fillVersions sets where a share's Previous Versions and NFS snapshot
// browsing come from, from its folder as it is now; what a client sent is
// never kept. A folder that is not a dataset or subvolume of its own, or
// whose snapshots clients cannot reach, is refused with the reason.
func (a *App) fillVersions(ctx context.Context, sh *model.Share) error {
	sh.SMB.PreviousVersionsFrom, sh.NFS.SnapshotsFrom = "", ""
	if !sh.SMB.PreviousVersions && !sh.NFS.BrowseSnapshots {
		return nil
	}
	if err := model.ValidatePath(sh.Path); err != nil {
		return nil // validation says what is wrong with it
	}
	if err := a.Sys.CheckPath(sh.Path); err != nil {
		return pathError(sh, err)
	}
	v, err := a.Sys.InspectFolder(ctx, sh.Path)
	if err != nil {
		return hostError(err)
	}
	what := "Previous Versions show"
	if !sh.SMB.PreviousVersions {
		what = "NFS clients browse"
	}
	var from string
	switch v.Kind {
	case system.KindDataset:
		from = model.VersionsZFS
	case system.KindSubvolume:
		from = model.VersionsBtrfs
	default:
		return invalid("Share %q: %s the share's snapshots, and %s", sh.Name, what, a.Sys.Scrub(system.NotSnapshottable(v)))
	}
	if why := system.SnapshotsHidden(v); why != "" {
		return invalid("Share %q: %s the share's snapshots, but %s", sh.Name, what, a.Sys.Scrub(why))
	}
	if sh.SMB.PreviousVersions {
		sh.SMB.PreviousVersionsFrom = from
	}
	if sh.NFS.BrowseSnapshots {
		sh.NFS.SnapshotsFrom = from
	}
	return nil
}

// --- changes ---

// NewFolder is a folder to make.
type NewFolder struct {
	Path  string
	Group string
	Mode  string
	// Kind is directory (""), dataset or subvolume.
	Kind string
	// LimitBytes is a new dataset's refquota; nil for none. A new
	// subvolume gets its limit afterwards (SetShareLimit), once its quota
	// group exists.
	LimitBytes *int64
}

// CreateFolderAs makes one new folder for a share as a plain folder, ZFS
// dataset or Btrfs subvolume, owned by root with group and mode. It is
// logged as folder.create.
func (a *App) CreateFolderAs(ctx context.Context, f NewFolder) error {
	f.Group, f.Mode = folderDefaults(f.Group, f.Mode)
	if f.Kind == "" {
		f.Kind = system.KindDirectory
	}
	switch f.Kind {
	case system.KindDirectory:
		if f.LimitBytes != nil {
			return invalid("A plain folder has no limit of its own; make it a dataset or subvolume to give it one.")
		}
	case system.KindDataset:
	case system.KindSubvolume:
		if f.LimitBytes != nil {
			return invalid("A new subvolume is made without a limit; set its limit once it is shared.")
		}
	default:
		return invalid("kind must be directory, dataset or subvolume, got %q.", f.Kind)
	}
	_, err := a.change(ctx, "folder.create", f.Path, false, func(ctx context.Context) (Result, error) {
		if a.Limits.Folders > 0 {
			n, err := a.Sys.CreatedFolders()
			if err != nil {
				return Result{}, hostError(err)
			}
			if n >= a.Limits.Folders {
				return Result{}, invalid("This demo allows at most %d new folders. They are removed at the next reset.", a.Limits.Folders)
			}
		}
		if f.Kind == system.KindDirectory {
			if err := a.Sys.CreateFolder(ctx, f.Path, f.Group, f.Mode); err != nil {
				return Result{}, hostError(err)
			}
			return Result{}, nil
		}
		_, err := a.volumeDo(ctx, volumeRequest{Op: opFolderCreate, Path: f.Path, Group: f.Group, Mode: f.Mode, Kind: f.Kind, LimitBytes: f.LimitBytes})
		return Result{}, err
	})
	if err == nil {
		a.forgetVolumes()
	}
	return err
}

// SetShareLimit sets (or with nil clears) the limit of a share's folder:
// a dataset's refquota, a subvolume's quota group limit. Audited as
// share.limit.
func (a *App) SetShareLimit(ctx context.Context, name string, limit *int64) (VolumeView, error) {
	_, err := a.volumeDo(ctx, volumeRequest{Op: opShareLimit, Share: name, LimitBytes: limit})
	a.audit(ctx, "share.limit", name, err)
	if err != nil {
		return VolumeView{}, err
	}
	a.forgetVolumes()
	a.Publish(EventSnapshots, map[string]string{"share": name})
	return a.ShareVolume(ctx, name)
}

// CreateSnapshot takes a snapshot of a share's folder now, named
// diskyard-manual_<UTC time>; retention never removes it. Audited as
// snapshot.create.
func (a *App) CreateSnapshot(ctx context.Context, name string) (SnapshotCreated, error) {
	res, err := a.volumeDo(ctx, volumeRequest{Op: opSnapshotCreate, Share: name})
	target := name
	if res.Snapshot != "" {
		target = name + "@" + res.Snapshot
	}
	a.audit(ctx, "snapshot.create", target, err)
	if err != nil {
		return SnapshotCreated{}, err
	}
	a.forgetVolumes()
	a.Publish(EventSnapshots, map[string]string{"share": res.Share})
	return SnapshotCreated{Share: res.Share, Snapshot: res.Snapshot}, nil
}

// DeleteSnapshot deletes one of diskyard's snapshots of a share's folder.
// A snapshot another tool or a person made is refused. Audited as
// snapshot.delete.
func (a *App) DeleteSnapshot(ctx context.Context, name, snapshot string) error {
	res, err := a.volumeDo(ctx, volumeRequest{Op: opSnapshotDelete, Share: name, Snapshot: snapshot})
	a.audit(ctx, "snapshot.delete", name+"@"+snapshot, err)
	if err != nil {
		return err
	}
	a.forgetVolumes()
	a.Publish(EventSnapshots, map[string]string{"share": res.Share})
	return nil
}

func (a *App) audit(ctx context.Context, action, target string, err error) {
	if lerr := a.record(ctx, action, target, outcome(err), nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
}

// The changes a volume request makes.
const (
	opFolderCreate   = "folder.create"
	opShareLimit     = "share.limit"
	opSnapshotCreate = "snapshot.create"
	opSnapshotDelete = "snapshot.delete"
)

// volumeRequest is one change, as handed to diskyard-volume@.service in
// <state dir>/volume/<id>.json.
type volumeRequest struct {
	Op string `json:"op"`
	// Share names the share for every change but folder.create; the
	// helper finds its folder in the stored state itself.
	Share      string `json:"share"`
	Path       string `json:"path"`
	Group      string `json:"group"`
	Mode       string `json:"mode"`
	Kind       string `json:"kind"`
	LimitBytes *int64 `json:"limitBytes"`
	Snapshot   string `json:"snapshot"`
}

// volumeResult is what the change did, saved as <id>.result.json.
type volumeResult struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code"`
	Message string `json:"message"`
	// Share is the share's stored name; Snapshot the snapshot taken.
	Share    string `json:"share"`
	Snapshot string `json:"snapshot"`
}

// volumeIDRe is the shape of a request id: 16 base32 letters, which systemd
// takes as an instance name unchanged.
var volumeIDRe = regexp.MustCompile(`^[a-z2-7]{16}$`)

func newVolumeID() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[b[i]&31]
	}
	return string(b), nil
}

func (a *App) volumeReqDir() string { return filepath.Join(a.stateDir(), "volume") }

// viaHelper reports whether changes go through diskyard-volume@.service.
func (a *App) viaHelper() bool { return a.VolumeHelper && a.Sys.Root == "" }

// volumeDo makes one change: through the helper unit in the web service,
// else here.
func (a *App) volumeDo(ctx context.Context, req volumeRequest) (volumeResult, error) {
	if !a.viaHelper() {
		res := a.volumeHere(context.WithoutCancel(ctx), req)
		return res, resultError(res)
	}
	id, err := newVolumeID()
	if err != nil {
		return volumeResult{}, &Error{Code: CodeInternal, Msg: "Could not make a request id: " + err.Error()}
	}
	dir := a.volumeReqDir()
	reqFile, resFile := filepath.Join(dir, id+".json"), filepath.Join(dir, id+".result.json")
	defer func() {
		_ = os.Remove(reqFile)
		_ = os.Remove(resFile)
	}()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return volumeResult{}, &Error{Code: CodeInternal, Msg: "Could not prepare the change: " + err.Error()}
	}
	if err := sched.WriteJSON(reqFile, req); err != nil {
		return volumeResult{}, &Error{Code: CodeInternal, Msg: "Could not prepare the change: " + err.Error()}
	}
	unit := VolumeUnit(id)
	// Blocking: the unit is Type=oneshot, so start returns when the change
	// is made (each command it runs is bounded to two minutes).
	out, err := a.Sys.Runner.Run(context.WithoutCancel(ctx), "systemctl", []string{"start", "--", unit}, "")
	if err != nil {
		return volumeResult{}, &Error{Code: CodeInternal, Msg: fmt.Sprintf("systemctl start %s failed: %s", unit, err)}
	}
	data, rerr := os.ReadFile(resFile)
	switch {
	case errors.Is(rerr, os.ErrNotExist) && out.Code != 0:
		return volumeResult{}, &Error{Code: CodeStartFailed, Msg: startFailure(unit, out)}
	case errors.Is(rerr, os.ErrNotExist):
		return volumeResult{}, &Error{Code: CodeInternal, Msg: fmt.Sprintf("%s finished without saving a result; \"journalctl -u %s\" shows why.", unit, unit)}
	case rerr != nil:
		return volumeResult{}, &Error{Code: CodeInternal, Msg: rerr.Error()}
	}
	var res volumeResult
	if err := sched.StrictJSON(data, &res); err != nil {
		return volumeResult{}, &Error{Code: CodeInternal, Msg: fmt.Sprintf("%s saved a result diskyard cannot read: %v", unit, err)}
	}
	return res, resultError(res)
}

func resultError(r volumeResult) error {
	if r.OK {
		return nil
	}
	code := r.Code
	switch code {
	case CodeInvalid, CodeNotFound, CodeRunning, CodeInternal:
	default:
		code = CodeInternal
	}
	return &Error{Code: code, Msg: r.Message}
}

// VolumeHelperRun is "diskyard volume do ID", what diskyard-volume@ID.service
// runs: it takes the request the web service left, makes the change here
// and leaves the result. The request is checked as a client's would be.
func (a *App) VolumeHelperRun(ctx context.Context, id string) error {
	if !volumeIDRe.MatchString(id) {
		return fmt.Errorf("%q is not a request id", id)
	}
	dir := a.volumeReqDir()
	reqFile := filepath.Join(dir, id+".json")
	data, err := os.ReadFile(reqFile)
	if err != nil {
		return fmt.Errorf("could not read the request: %w", err)
	}
	_ = os.Remove(reqFile) // taken; a request is never made twice
	var req volumeRequest
	var res volumeResult
	if err := sched.StrictJSON(data, &req); err != nil {
		res = volumeResult{Code: CodeInvalid, Message: "The request is damaged: " + err.Error()}
	} else {
		res = a.volumeHere(ctx, req)
	}
	return sched.WriteJSON(filepath.Join(dir, id+".result.json"), res)
}

// volumeHere makes one change in this process.
func (a *App) volumeHere(ctx context.Context, req volumeRequest) volumeResult {
	res, err := a.volumeChange(ctx, req)
	if err == nil {
		res.OK = true
		return res
	}
	var ae *Error
	if !errors.As(err, &ae) {
		_ = errors.As(hostError(err), &ae)
	}
	res.Code, res.Message = ae.Code, a.Sys.Scrub(ae.Msg)
	return res
}

func (a *App) volumeChange(ctx context.Context, req volumeRequest) (volumeResult, error) {
	if req.Op == opFolderCreate {
		return volumeResult{}, a.Sys.CreateVolumeFolder(ctx, req.Kind, req.Path, req.Group, req.Mode, req.LimitBytes)
	}
	sh, err := a.findShare(req.Share)
	if err != nil {
		return volumeResult{}, err
	}
	res := volumeResult{Share: sh.Name}
	unlock, err := sched.Lock(ctx, a.snapDir(sh.Name))
	if errors.Is(err, sched.ErrRunning) {
		return res, &Error{Code: CodeRunning, Msg: fmt.Sprintf("A snapshot run or change for %s is going on; try again when it has finished.", sh.Name)}
	}
	if err != nil {
		return res, &Error{Code: CodeInternal, Msg: "Could not take the share's snapshot lock: " + a.Sys.Scrub(err.Error())}
	}
	defer unlock()
	switch req.Op {
	case opShareLimit:
		return res, a.Sys.SetVolumeLimit(ctx, sh.Path, req.LimitBytes)
	case opSnapshotCreate, opSnapshotDelete:
	default:
		return res, invalid("%q is not a change diskyard makes.", req.Op)
	}
	v, err := a.Sys.InspectFolder(ctx, sh.Path)
	if err != nil {
		return res, err
	}
	if !v.Snapshottable() {
		return res, invalid("%s", a.Sys.Scrub(system.NotSnapshottable(v)))
	}
	list, err := a.Sys.ListSnapshots(ctx, v)
	if err != nil {
		return res, err
	}
	if req.Op == opSnapshotCreate {
		name := model.SnapshotName(model.SnapManual, a.now())
		for _, s := range list {
			if s.Name == name {
				return res, &Error{Code: CodeRunning, Msg: fmt.Sprintf("A snapshot called %s was taken this very second; try again in a moment.", name)}
			}
		}
		if err := a.Sys.TakeSnapshot(ctx, v, name); err != nil {
			return res, err
		}
		res.Snapshot = name
		return res, nil
	}
	found := false
	for _, s := range list {
		found = found || s.Name == req.Snapshot
	}
	if !found {
		return res, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("Share %s has no snapshot called %q.", sh.Name, req.Snapshot)}
	}
	if _, _, ok := model.ParseSnapshotName(req.Snapshot); !ok {
		return res, invalid("%s was not made by diskyard, so diskyard does not delete it; delete it with the tool that made it.", req.Snapshot)
	}
	if a.restoreRunning(sh.Name, req.Snapshot) {
		return res, &Error{Code: CodeRunning, Msg: fmt.Sprintf("A restore from %s is going on; delete the snapshot when it has finished.", req.Snapshot)}
	}
	return res, a.Sys.RemoveSnapshot(ctx, v, req.Snapshot)
}

// --- scheduled runs ---

// fakeRunning reports whether a run for the share is going on in this
// process (the fake host).
func (a *App) fakeRunning(share string) bool {
	a.vols.mu.Lock()
	defer a.vols.mu.Unlock()
	return a.vols.fakeRuns[snapKey(share)]
}

// SnapshotTask is the run of a share's schedule for "diskyard snapshot
// run" (the unit).
func (a *App) SnapshotTask(ctx context.Context, name string) (*snap.Task, error) {
	e, _, ok := a.snapshotEntry(name)
	if !ok {
		if _, _, err := a.snapshotsInForce(); err != nil {
			return nil, err
		}
		return nil, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("Share %s has no snapshot schedule, in the config's \"snapshots\" list or set on the page.", name)}
	}
	t := &snap.Task{Share: e.Share, Entry: e, StateDir: a.stateDir(), Host: a.Sys, Now: a.now}
	if sh, err := a.findShare(e.Share); err == nil {
		t.Share, t.Path = sh.Name, sh.Path
	} else {
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != CodeNotFound {
			return nil, err
		}
	}
	return t, nil
}

// AuditSnapshotRun records a scheduled run in the audit log as
// snapshot.run, by diskyard through the schedule, with the run's outcome
// (ok, warning or failed).
func (a *App) AuditSnapshotRun(ctx context.Context, share string, rec snap.Record, err error) {
	result := rec.Outcome
	if err != nil {
		result = outcome(err)
	}
	ctx = WithActor(ctx, Actor{Name: "diskyard", Via: "schedule"})
	if lerr := a.record(ctx, "snapshot.run", share, result, nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
}

// RunSnapshots starts each share's scheduled snapshot run when a period
// is due, until ctx is done. On a real host it starts
// diskyard-snapshot@SHARE.service; on the fake host it runs in this
// process. "diskyard serve" and the demo run it.
func (a *App) RunSnapshots(ctx context.Context) {
	a.vols.mu.Lock()
	if a.vols.running {
		a.vols.mu.Unlock()
		return
	}
	a.vols.running = true
	tick := a.vols.tick
	a.vols.mu.Unlock()
	if tick <= 0 {
		tick = jobTick
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		a.scheduleSnapshots(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// scheduleSnapshots is one look at every schedule.
func (a *App) scheduleSnapshots(ctx context.Context) {
	now := a.now()
	log := a.logger()
	list, _, ferr := a.snapshotsInForce()
	if ferr != nil {
		// The config's schedules still run; the page's wait for a
		// readable settings.json. Logged once per change of message.
		a.vols.mu.Lock()
		same := a.vols.settingsErr == ferr.Error()
		a.vols.settingsErr = ferr.Error()
		a.vols.mu.Unlock()
		if !same {
			log.Printf("snapshot schedules set on the page are not running: %s", a.Sys.Scrub(ferr.Error()))
		}
	} else {
		a.vols.mu.Lock()
		a.vols.settingsErr = ""
		a.vols.mu.Unlock()
	}
	for _, e := range list {
		if ctx.Err() != nil {
			return
		}
		dir := a.snapDir(e.Share)
		st, err := snap.ReadScheduler(dir)
		if err != nil {
			st = snap.SchedulerState{}
		}
		if st.Since.IsZero() {
			st.Since = now.UTC()
			if err := snap.WriteScheduler(dir, st); err != nil {
				log.Printf("snapshots of %s: could not save scheduler.json: %s", e.Share, a.Sys.Scrub(err.Error()))
			}
			continue
		}
		if sched.Held(dir) || a.fakeRunning(e.Share) {
			continue
		}
		tick := snap.LastTick(e, now.Local())
		if tick.IsZero() || !tick.After(st.LastStart) || tick.Before(st.Since) {
			continue
		}
		trigger := sched.TriggerSchedule
		if now.Sub(tick) > 10*time.Minute {
			trigger = sched.TriggerCatchUp
		}
		if err := a.startSnapshotRun(ctx, e, trigger); err != nil {
			log.Printf("snapshots of %s: %s", e.Share, a.Sys.Scrub(err.Error()))
		}
	}
}

func (a *App) startSnapshotRun(ctx context.Context, e system.SnapshotConfig, trigger string) error {
	dir := a.snapDir(e.Share)
	record := func(now time.Time, startErr error) error {
		s, rerr := snap.ReadScheduler(dir)
		if rerr != nil {
			s = snap.SchedulerState{Since: now.UTC()}
		}
		s.LastStart = now.UTC()
		s.StartError = ""
		if startErr != nil {
			s.StartError = startErr.Error()
		}
		return snap.WriteScheduler(dir, s)
	}
	if a.Sys.Root == "" {
		return a.startUnit(ctx, unitStart{what: "the snapshots of " + e.Share, dir: dir, kind: snap.RequestKind,
			unit: SnapshotUnit(e.Share), req: sched.Request{Trigger: trigger}, event: EventSnapshots,
			data: map[string]string{"share": e.Share}, record: record})
	}
	// The fake host: the run is quick and touches only the fake volumes,
	// so it runs here.
	now := a.now()
	if err := sched.WriteRequest(dir, snap.RequestKind, sched.Request{Trigger: trigger, At: now.UTC()}); err != nil {
		return err
	}
	if err := record(now, nil); err != nil {
		return err
	}
	t, err := a.SnapshotTask(ctx, e.Share)
	if err != nil {
		return err
	}
	key := snapKey(e.Share)
	a.vols.mu.Lock()
	if a.vols.fakeRuns == nil {
		a.vols.fakeRuns = map[string]bool{}
	}
	a.vols.fakeRuns[key] = true
	a.vols.mu.Unlock()
	go func() {
		defer func() {
			a.vols.mu.Lock()
			delete(a.vols.fakeRuns, key)
			a.vols.mu.Unlock()
			a.forgetVolumes()
			a.Publish(EventSnapshots, map[string]string{"share": e.Share})
		}()
		rec, err := t.Run(context.WithoutCancel(ctx))
		a.AuditSnapshotRun(ctx, e.Share, rec, err)
	}()
	return nil
}

// SnapshotHistory is a share's last 50 scheduled runs, newest first.
func (a *App) SnapshotHistory(ctx context.Context, name string) ([]snap.Record, error) {
	sh, err := a.findShare(name)
	if err != nil {
		return nil, err
	}
	list, err := snap.ReadHistory(a.snapDir(sh.Name))
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	return list, nil
}

// SnapshotLogView is GET /api/shares/{name}/snapshots/log.
type SnapshotLogView struct {
	Share     string `json:"share"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

// SnapshotLog is the end of a share's latest run log; empty when none ran.
func (a *App) SnapshotLog(ctx context.Context, name string) (SnapshotLogView, error) {
	sh, err := a.findShare(name)
	if err != nil {
		return SnapshotLogView{}, err
	}
	text, trunc, err := sched.ReadLogTail(filepath.Join(a.snapDir(sh.Name), snap.LogFile), jobLogTail)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return SnapshotLogView{}, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	return SnapshotLogView{Share: sh.Name, Text: a.Sys.Scrub(text), Truncated: trunc}, nil
}

// --- problems ---

// snapshotProblems are the problems of the snapshot schedules: a share
// that is gone or cannot be snapshotted, a failed run, pruning refused, a
// run that could not be started, and a schedule whose time passed without
// a run.
func (a *App) snapshotProblems() ([]keyedProblem, error) {
	list, page, ferr := a.snapshotsInForce()
	var out []keyedProblem
	add := func(key, msg string) { out = append(out, keyedProblem{Key: key, Message: a.Sys.Scrub(msg)}) }
	if ferr != nil {
		add("snapshot:settings", "Snapshot schedules set on the page are not running: "+ferr.Error())
	}
	if len(list) == 0 {
		return out, nil
	}
	st, err := a.load()
	if err != nil {
		return nil, err
	}
	cached, _, haveCache := a.vols.cache.peek()
	now := a.now()
	for _, e := range list {
		i := st.Find(e.Share)
		if i < 0 {
			if page[strings.ToLower(e.Share)] {
				add("snapshot:"+e.Share+":missing", fmt.Sprintf("Snapshots are scheduled for share %s on the page, but there is no such share; turn its schedule off with \"diskyard snapshot unschedule %s\".", e.Share, e.Share))
			} else {
				add("snapshot:"+e.Share+":missing", fmt.Sprintf("Snapshots are scheduled for share %s in the config, but there is no such share; remove its entry from \"snapshots\" or give it the share's new name.", e.Share))
			}
			continue
		}
		name := st.Shares[i].Name
		if haveCache && cached.err == "" {
			for _, v := range cached.views {
				if v.Share == name && v.Error == "" && !v.Snapshots.CanSnapshot {
					add("snapshot:"+name+":unsupported", "Snapshots are scheduled for share "+name+", but they cannot be taken: "+v.Snapshots.Reason)
				}
			}
		}
		dir := a.snapDir(name)
		held := sched.Held(dir) || a.fakeRunning(name)
		rec, rerr := snap.ReadRecord(dir)
		if rerr != nil {
			return out, rerr
		}
		rec = snap.Effective(rec, held)
		if rec != nil {
			switch rec.Outcome {
			case snap.OutcomeFailed:
				add("snapshot:"+name+":failed", fmt.Sprintf("The last snapshot run for %s failed: %s", name, rec.Result))
			case snap.OutcomeWarning:
				add("snapshot:"+name+":prune-refused", fmt.Sprintf("The last snapshot run for %s did not prune: %s", name, rec.Result))
			}
		}
		s, serr := snap.ReadScheduler(dir)
		if serr != nil {
			return out, serr
		}
		if s.StartError != "" {
			add("snapshot:"+name+":start-failed", fmt.Sprintf("The scheduled snapshot run for %s could not be started: %s", name, s.StartError))
		}
		small := snap.Smallest(e)
		if small == "" || s.Since.IsZero() || held {
			continue
		}
		expected := snap.Prev(e, small, now.Local().Add(-snapshotOverdue))
		if expected.IsZero() || expected.Before(s.Since) {
			continue
		}
		if rec == nil || rec.Started.Before(expected) {
			add("snapshot:"+name+":overdue", fmt.Sprintf("The %s snapshot of %s due at %s has not been taken: no run started since. Check that diskyard is running and that diskyard-snapshot@.service is installed (diskyard snapshot run %s runs it by hand).",
				small, name, expected.Local().Format("2006-01-02 15:04"), name))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// keyedProblem is one problem with its key.
type keyedProblem struct {
	Key     string
	Message string
}

// snapshotRecord is a scheduled run's record.
type snapshotRecord = snap.Record

// snapshotMetrics is one share's snapshot numbers for /metrics.
type snapshotMetrics struct {
	share      string
	used       *int64
	limit      *int64
	newest     *time.Time
	count      int
	lastRun    *snap.Record
	running    bool
	scheduled  bool
	snapshotOK bool
}

// snapshotMetricsOf reads the cached look at every share's folder and the
// run records; nothing when no look was taken yet.
func (a *App) snapshotMetricsOf() []snapshotMetrics {
	r, _, ok := a.vols.cache.peek()
	if !ok || r.err != "" {
		return nil
	}
	var out []snapshotMetrics
	for _, v := range r.views {
		if v.Error != "" || v.Kind == system.KindDirectory {
			continue
		}
		m := snapshotMetrics{share: v.Share, used: v.UsedBytes, limit: v.LimitBytes, newest: v.Snapshots.Newest,
			count: v.Snapshots.Count, running: v.Snapshots.Running, scheduled: v.Snapshots.Schedule != nil,
			snapshotOK: v.Snapshots.ListError == ""}
		last := v.Snapshots.LastRun
		if last == nil || last.Outcome == snap.OutcomeRunning {
			hist, _ := snap.ReadHistory(a.snapDir(v.Share)) // a damaged history only leaves the last run out
			last = nil
			if len(hist) > 0 {
				last = &hist[0]
			}
		}
		m.lastRun = last
		out = append(out, m)
	}
	return out
}
