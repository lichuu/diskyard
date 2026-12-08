package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"diskyard/internal/model"
)

// Volumes: whether a share's folder is a ZFS dataset or Btrfs subvolume of
// its own, its size and limit, and its snapshots. Reading needs no
// privilege beyond the web service's (statfs, the mount table, zfs list,
// the unprivileged Btrfs ioctls and sysfs); every change runs as root
// outside the web service's sandbox (diskyard-volume@.service, or the
// command line), because zfs mounts a new dataset on the host and
// snapshots, destroys and limits need CAP_SYS_ADMIN. See DESIGN.md,
// "Datasets, limits and snapshots".

// The kinds of folder.
const (
	KindDirectory = "directory"
	KindDataset   = "dataset"
	KindSubvolume = "subvolume"
)

// Volume describes one folder.
type Volume struct {
	// Path is the folder, as on the host.
	Path string
	// Kind is directory, dataset or subvolume.
	Kind string
	// Filesystem is the filesystem type: zfs, btrfs, ext4 and so on; ""
	// when it could not be told.
	Filesystem string
	// Dataset is the ZFS dataset: the folder's own when Kind is dataset,
	// else the one the folder lies on.
	Dataset string
	// DatasetTop is set when the folder is the top of Dataset (its mount
	// point), whether or not diskyard handles that dataset.
	DatasetTop bool
	// SubvolumeID is a Btrfs subvolume's id.
	SubvolumeID uint64
	// UsedBytes is what the folder's own data takes: a dataset's
	// referenced, a subvolume's referenced from its quota group. Nil
	// when the filesystem does not say (Btrfs without quotas).
	UsedBytes *int64
	// LimitBytes is the limit (ZFS refquota, Btrfs quota group
	// max_referenced); nil for none.
	LimitBytes *int64
	// SnapshotsBytes is what the snapshots alone hold (ZFS
	// usedbysnapshots); nil when the filesystem does not say.
	SnapshotsBytes *int64
	// CanLimit says whether a limit can be set; LimitReason says why not.
	CanLimit    bool
	LimitReason string
	// Quotas is set when Btrfs quotas are on for the filesystem.
	Quotas bool
	// UUID is a Btrfs subvolume's uuid, which its snapshots name as their
	// parent.
	UUID string
	// SnapDir is a dataset's snapdir property: hidden (.zfs is reachable
	// by name but not listed), visible, or disabled (not reachable at
	// all); "" off ZFS.
	SnapDir string
}

// Snapshottable reports whether the folder can have snapshots.
func (v Volume) Snapshottable() bool { return v.Kind == KindDataset || v.Kind == KindSubvolume }

// VolumeSnapshot is one snapshot of a dataset or subvolume.
type VolumeSnapshot struct {
	Name string
	// Created is when it was made; nil when the filesystem does not say.
	Created *time.Time
	// UsedBytes is what deleting it would free (ZFS used, Btrfs
	// exclusive); ReferencedBytes all it refers to. Nil when the
	// filesystem does not say.
	UsedBytes       *int64
	ReferencedBytes *int64
}

// FolderOption is one kind a new folder could be made as.
type FolderOption struct {
	Kind      string `json:"kind"`
	Available bool   `json:"available"`
	// Reason says why it is not available; "" when it is.
	Reason string `json:"reason"`
	// Dataset is the dataset a new dataset would be; "" otherwise.
	Dataset string `json:"dataset"`
	// CanLimit says whether a limit can be given; LimitReason why not.
	CanLimit    bool   `json:"canLimit"`
	LimitReason string `json:"limitReason"`
}

// Volumes is the seam between diskyard and the filesystems: HostVolumes on
// a host, FakeVolumes on the fake host. Paths are as on the host, already
// checked to be real directories inside the share roots (or, for Options
// and Create, a new folder whose parent is one).
type Volumes interface {
	// Inspect describes an existing folder.
	Inspect(ctx context.Context, path string) (Volume, error)
	// Options says what a new folder at path, which does not exist yet,
	// could be made as.
	Options(ctx context.Context, path string) ([]FolderOption, error)
	// Create makes path as a new dataset (with refquota limit when not
	// nil) or subvolume; Remove takes a just-made one away again when a
	// later step failed. Nothing else ever removes one.
	Create(ctx context.Context, kind, path string, limit *int64) error
	Remove(ctx context.Context, kind, path string) error
	// SetLimit sets or (nil) clears the limit.
	SetLimit(ctx context.Context, v Volume, limit *int64) error
	// Snapshots lists every snapshot of the folder, diskyard's and
	// others', oldest first.
	Snapshots(ctx context.Context, v Volume) ([]VolumeSnapshot, error)
	// Snapshot takes a snapshot called name; DeleteSnapshot deletes one,
	// and only one whose name diskyard made.
	Snapshot(ctx context.Context, v Volume, name string) error
	DeleteSnapshot(ctx context.Context, v Volume, name string) error
}

func (s *System) volumes() Volumes {
	if s.Volumes != nil {
		return s.Volumes
	}
	return HostVolumes{}
}

// InspectFolder describes the folder of a share, which must exist.
func (s *System) InspectFolder(ctx context.Context, path string) (Volume, error) {
	if err := model.ValidatePath(path); err != nil {
		return Volume{}, &InputError{err.Error()}
	}
	v, err := s.volumes().Inspect(ctx, path)
	return v, s.scrub(err)
}

// FolderOptions says what a new folder at path could be made as. The
// parent must exist and be a share root or inside one; path must not
// exist yet.
func (s *System) FolderOptions(ctx context.Context, path string) ([]FolderOption, error) {
	if err := s.checkNewFolder(path); err != nil {
		return nil, err
	}
	dir := FolderOption{Kind: KindDirectory, Available: true, LimitReason: "A plain folder has no limit of its own; make it a ZFS dataset or Btrfs subvolume for one."}
	opts, err := s.volumes().Options(ctx, path)
	if err != nil {
		return nil, s.scrub(err)
	}
	return append([]FolderOption{dir}, opts...), nil
}

// checkNewFolder checks path as the place of a new folder.
func (s *System) checkNewFolder(path string) error {
	if err := model.ValidatePath(path); err != nil {
		return &InputError{err.Error()}
	}
	parent := filepath.Dir(path)
	if _, ok := s.folderRoot(parent); !ok {
		return s.outsideRoots(path)
	}
	fd, err := s.openDir(parent)
	if err != nil {
		return err
	}
	_ = syscall.Close(fd) // opened read-only to check the way there
	switch _, err := os.Lstat(s.HostPath(path)); {
	case err == nil:
		return &InputError{fmt.Sprintf("%s already exists; pick another name", path)}
	case !errors.Is(err, os.ErrNotExist):
		return s.scrub(fmt.Errorf("could not look at %s: %w", path, err))
	}
	return nil
}

// CreateVolumeFolder makes a new folder as a ZFS dataset or Btrfs
// subvolume (kind), owned by root with group and mode as CreateFolder does,
// and with limit as its refquota when it is a dataset. A step that fails
// after it was made takes it away again.
func (s *System) CreateVolumeFolder(ctx context.Context, kind, path, group, mode string, limit *int64) error {
	gid, perm, err := s.checkFolderArgs(ctx, path, group, mode)
	if err != nil {
		return err
	}
	if kind != KindDataset && kind != KindSubvolume {
		return &InputError{fmt.Sprintf("kind must be directory, dataset or subvolume, got %q", kind)}
	}
	if err := checkLimit(limit); err != nil {
		return err
	}
	opts, err := s.FolderOptions(ctx, path)
	if err != nil {
		return err
	}
	for _, o := range opts {
		if o.Kind != kind {
			continue
		}
		if !o.Available {
			return &InputError{o.Reason}
		}
		if limit != nil && !o.CanLimit {
			return &InputError{o.LimitReason}
		}
	}
	vols := s.volumes()
	if err := vols.Create(ctx, kind, path, limit); err != nil {
		return s.scrub(err)
	}
	undo := func(failure error) error {
		if rmErr := vols.Remove(context.WithoutCancel(ctx), kind, path); rmErr != nil {
			return s.scrub(fmt.Errorf("%w; taking the new %s away again also failed (%v), so %s is left behind", failure, kind, rmErr, path))
		}
		_ = s.owners().Forget(path)
		return s.scrub(fmt.Errorf("%w; the new %s was taken away again", failure, kind))
	}
	// What was made must be what was asked for, at path, reached without
	// a link: a link swapped into the path would show here.
	v, err := vols.Inspect(ctx, path)
	switch {
	case err != nil:
		return undo(fmt.Errorf("could not look at %s after making it: %w", path, err))
	case v.Kind != kind:
		return undo(fmt.Errorf("%s was made, but %s is not that %s", kind, path, kind))
	}
	fd, err := s.openDir(path)
	if err != nil {
		return undo(fmt.Errorf("could not open %s after making it: %w", path, err))
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := s.owners().SetGroup(fd, path, 0, gid, group, true); err != nil {
		return undo(fmt.Errorf("could not give %s the group %s: %w", path, group, err))
	}
	if err := syscall.Fchmod(fd, perm); err != nil {
		return undo(fmt.Errorf("could not set the mode of %s: %w", path, err))
	}
	return nil
}

// MaxLimitBytes caps a limit at 1 EiB.
const MaxLimitBytes = int64(1) << 60

// MinLimitBytes is the smallest limit: below a mebibyte a share cannot
// hold its own metadata.
const MinLimitBytes = int64(1) << 20

func checkLimit(limit *int64) error {
	if limit != nil && (*limit < MinLimitBytes || *limit > MaxLimitBytes) {
		return &InputError{fmt.Sprintf("a limit must be from 1 MiB (%d bytes) to 1 EiB, got %d bytes", MinLimitBytes, *limit)}
	}
	return nil
}

// SetVolumeLimit sets or clears the limit of a share's folder.
func (s *System) SetVolumeLimit(ctx context.Context, path string, limit *int64) error {
	if err := checkLimit(limit); err != nil {
		return err
	}
	v, err := s.InspectFolder(ctx, path)
	if err != nil {
		return err
	}
	if !v.CanLimit {
		return &InputError{v.LimitReason}
	}
	return s.scrub(s.volumes().SetLimit(ctx, v, limit))
}

// ListSnapshots lists the snapshots of a share's folder.
func (s *System) ListSnapshots(ctx context.Context, v Volume) ([]VolumeSnapshot, error) {
	if !v.Snapshottable() {
		return nil, &InputError{NotSnapshottable(v)}
	}
	list, err := s.volumes().Snapshots(ctx, v)
	return list, s.scrub(err)
}

// TakeSnapshot takes a snapshot of a share's folder; name must be one
// diskyard makes.
func (s *System) TakeSnapshot(ctx context.Context, v Volume, name string) error {
	if _, _, ok := model.ParseSnapshotName(name); !ok {
		return &InputError{fmt.Sprintf("%q is not a snapshot name diskyard makes", name)}
	}
	if !v.Snapshottable() {
		return &InputError{NotSnapshottable(v)}
	}
	return s.scrub(s.volumes().Snapshot(ctx, v, name))
}

// RemoveSnapshot deletes one of diskyard's snapshots of a share's folder.
func (s *System) RemoveSnapshot(ctx context.Context, v Volume, name string) error {
	if _, _, ok := model.ParseSnapshotName(name); !ok {
		return &InputError{fmt.Sprintf("%s was not made by diskyard, so diskyard does not delete it", name)}
	}
	if !v.Snapshottable() {
		return &InputError{NotSnapshottable(v)}
	}
	return s.scrub(s.volumes().DeleteSnapshot(ctx, v, name))
}

// NotSnapshottable says why a folder cannot have snapshots.
func NotSnapshottable(v Volume) string {
	switch v.Filesystem {
	case "zfs":
		return fmt.Sprintf("%s is a folder inside ZFS dataset %s, not a dataset of its own, so it cannot be snapshotted on its own; diskyard never turns an existing folder into a dataset. Make a new folder as a dataset and move the files into it.", v.Path, v.Dataset)
	case "btrfs":
		return fmt.Sprintf("%s is a folder on Btrfs, not a subvolume of its own, so it cannot be snapshotted on its own; diskyard never turns an existing folder into a subvolume. Make a new folder as a subvolume and move the files into it.", v.Path)
	case "":
		return fmt.Sprintf("%s is a plain folder, so it cannot be snapshotted; snapshots need a ZFS dataset or Btrfs subvolume of its own.", v.Path)
	}
	return fmt.Sprintf("%s is a plain folder on %s, so it cannot be snapshotted; snapshots need a ZFS dataset or Btrfs subvolume of its own.", v.Path, v.Filesystem)
}

// SnapshotDir is where a dataset's or subvolume's snapshots appear inside
// its folder, relative to it: .zfs/snapshot or .snapshots; "" for a plain
// folder.
func SnapshotDir(v Volume) string {
	switch v.Kind {
	case KindDataset:
		return model.ZFSSnapDir
	case KindSubvolume:
		return model.BtrfsSnapDir
	}
	return ""
}

// SnapshotsHidden says why clients cannot reach the snapshots inside a
// share's folder although it has them; "" when they can.
func SnapshotsHidden(v Volume) string {
	if v.Kind == KindDataset && v.SnapDir == "disabled" {
		return fmt.Sprintf("ZFS dataset %s has snapdir=disabled, so its .zfs directory cannot be reached and no client can see its snapshots; set it back with zfs set snapdir=hidden %s.", v.Dataset, v.Dataset)
	}
	return ""
}

// --- the commands volume changes may run ---

// datasetNameRe matches the dataset names diskyard handles: pool/child/...,
// each component letters, digits and _ . : - starting with a letter or
// digit. ZFS allows a little more (spaces); diskyard does not.
var datasetNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*(/[A-Za-z0-9][A-Za-z0-9_.:-]*)*$`)

// ValidDatasetName reports whether name is a dataset diskyard handles.
func ValidDatasetName(name string) bool {
	return len(name) < 200 && datasetNameRe.MatchString(name)
}

// ValidDatasetComponent reports whether a folder name can be one component
// of a dataset's name.
func ValidDatasetComponent(name string) bool {
	return !strings.Contains(name, "/") && ValidDatasetName(name)
}

// volumeTools are the programs volume changes and reads run, apart from
// allowedTools; CheckVolumeCommand allows each only in fixed shapes.
var volumeTools = map[string]bool{"zfs": true, "btrfs": true}

// VolumeToolPath returns the absolute path of zfs or btrfs, or "".
func VolumeToolPath(tool string) string { return findTool(volumeTools, tool) }

const volumeTimeout = 2 * time.Minute

// runVolume checks a command against the allowed shapes, then runs it.
func runVolume(ctx context.Context, tool string, args ...string) (Result, error) {
	program := VolumeToolPath(tool)
	if program == "" {
		return Result{}, fmt.Errorf("%s is not installed", tool)
	}
	if err := CheckVolumeCommand(program, args); err != nil {
		return Result{}, err
	}
	var out, errs strings.Builder
	code, err := JobExec{}.Run(ctx, JobCommand{Program: program, Args: args, Timeout: volumeTimeout,
		Stdout: func(s string) {
			if out.Len() < 8<<20 {
				out.WriteString(s + "\n")
			}
		},
		Stderr: func(s string) {
			if errs.Len() < 4096 {
				errs.WriteString(s + "\n")
			}
		}})
	res := Result{Stdout: out.String(), Stderr: strings.TrimSpace(errs.String()), Code: code}
	if err != nil {
		return res, err
	}
	return res, nil
}

// runVolumeOK is runVolume where anything but exit 0 is an error, worded
// from the tool's own message.
func runVolumeOK(ctx context.Context, tool string, args ...string) (string, error) {
	res, err := runVolume(ctx, tool, args...)
	if err != nil {
		return "", err
	}
	if res.Code != 0 {
		msg := res.Stderr
		if msg == "" {
			msg = "exit status " + strconv.Itoa(res.Code)
		}
		return "", fmt.Errorf("%s %s failed: %s", tool, args[0], msg)
	}
	return res.Stdout, nil
}

// zfsListProps are the properties diskyard reads of a dataset.
const zfsListProps = "name,used,referenced,refquota,usedbysnapshots,mountpoint,snapdir"

// zfsSnapProps are the properties diskyard reads of a snapshot.
const zfsSnapProps = "name,creation,used,referenced"

// CheckVolumeCommand allows exactly these:
//
//	zfs list -Hp -o name,used,referenced,refquota,usedbysnapshots,mountpoint,snapdir DATASET
//	zfs list -Hp -t snapshot -d 1 -o name,creation,used,referenced DATASET
//	zfs create DATASET
//	zfs create -o refquota=BYTES DATASET
//	zfs set refquota=BYTES|none DATASET
//	zfs snapshot DATASET@SNAPSHOT
//	zfs destroy DATASET@SNAPSHOT
//	zfs destroy DATASET                     (only an empty dataset just made, by Remove)
//	btrfs subvolume create PATH
//	btrfs subvolume snapshot -r PATH PATH/.snapshots/SNAPSHOT
//	btrfs subvolume delete PATH/.snapshots/SNAPSHOT
//	btrfs subvolume delete PATH             (only an empty subvolume just made, by Remove)
//	btrfs qgroup limit BYTES|none PATH
//
// DATASET is a name ValidDatasetName accepts and has a parent (never a
// pool's root dataset), SNAPSHOT a name diskyard makes (never anything a
// person or another tool made), PATH an absolute clean path. No -r, -R,
// -f or -p anywhere: nothing recursive, nothing forced.
func CheckVolumeCommand(program string, args []string) error {
	base := filepath.Base(program)
	inDir := false
	for _, d := range toolDirs {
		if filepath.Dir(program) == d {
			inDir = true
		}
	}
	if !inDir || !volumeTools[base] || program != filepath.Clean(program) {
		return fmt.Errorf("refusing to run %q for a dataset or subvolume", program)
	}
	refuse := fmt.Errorf("refusing to run %s with arguments %q", base, args)
	child := func(ds string) bool { return ValidDatasetName(ds) && strings.Contains(ds, "/") }
	snap := func(s string) bool {
		ds, name, ok := strings.Cut(s, "@")
		_, _, mine := model.ParseSnapshotName(name)
		return ok && child(ds) && mine
	}
	path := func(p string) bool {
		return filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/" && model.ValidatePath(p) == nil
	}
	snapPath := func(base, p string) bool {
		dir, name := filepath.Split(p)
		_, _, mine := model.ParseSnapshotName(name)
		return mine && path(base) && dir == base+"/"+model.BtrfsSnapDir+"/"
	}
	bytes := func(s string) bool {
		n, err := strconv.ParseInt(s, 10, 64)
		return err == nil && strconv.FormatInt(n, 10) == s && n >= MinLimitBytes && n <= MaxLimitBytes
	}
	ok := false
	switch base {
	case "zfs":
		switch {
		case len(args) == 5 && args[0] == "list" && args[1] == "-Hp" && args[2] == "-o" && args[3] == zfsListProps && ValidDatasetName(args[4]):
			ok = true
		case len(args) == 9 && args[0] == "list" && args[1] == "-Hp" && args[2] == "-t" && args[3] == "snapshot" &&
			args[4] == "-d" && args[5] == "1" && args[6] == "-o" && args[7] == zfsSnapProps && ValidDatasetName(args[8]):
			ok = true
		case len(args) == 2 && args[0] == "create" && child(args[1]):
			ok = true
		case len(args) == 4 && args[0] == "create" && args[1] == "-o" && child(args[3]):
			v, found := strings.CutPrefix(args[2], "refquota=")
			ok = found && bytes(v)
		case len(args) == 3 && args[0] == "set" && child(args[2]):
			v, found := strings.CutPrefix(args[1], "refquota=")
			ok = found && (v == "none" || bytes(v))
		case len(args) == 2 && args[0] == "snapshot" && snap(args[1]):
			ok = true
		case len(args) == 2 && args[0] == "destroy" && (snap(args[1]) || child(args[1])):
			ok = true
		}
	case "btrfs":
		switch {
		case len(args) == 3 && args[0] == "subvolume" && args[1] == "create" && path(args[2]):
			ok = true
		case len(args) == 5 && args[0] == "subvolume" && args[1] == "snapshot" && args[2] == "-r" && snapPath(args[3], args[4]):
			ok = true
		case len(args) == 3 && args[0] == "subvolume" && args[1] == "delete":
			p := args[2]
			ok = snapPath(filepath.Dir(filepath.Dir(p)), p) || path(p) && !strings.Contains(p, "/"+model.BtrfsSnapDir+"/")
		case len(args) == 4 && args[0] == "qgroup" && args[1] == "limit" && (args[2] == "none" || bytes(args[2])) && path(args[3]):
			ok = true
		}
	}
	if !ok {
		return refuse
	}
	return nil
}

// statDir stats path, which must be a directory reached without a link at
// its end.
func statDir(path string) (syscall.Stat_t, error) {
	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		return st, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return st, fmt.Errorf("%s is not a directory", path)
	}
	return st, nil
}

func i64p(n int64) *int64 { return &n }

func fileExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}
