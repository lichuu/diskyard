package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/model"
)

// FakeVolumes is Volumes on the fake host (dev, demo): the datasets,
// Btrfs filesystems and subvolumes, and their snapshots, are kept in a JSON
// file (FakeVolumeData), and making one makes a plain directory under the
// fake host's root. A folder the file does not name is a plain folder on
// ext4.
type FakeVolumes struct {
	File string
	// Root is the fake host's directory.
	Root string
	mu   sync.Mutex
}

// FakeVolumeData is the fake host's volumes.json.
type FakeVolumeData struct {
	Datasets []FakeDataset `json:"datasets"`
	// Btrfs lists the Btrfs filesystems by mount point; every folder
	// below one is on Btrfs.
	Btrfs      []FakeBtrfs     `json:"btrfs"`
	Subvolumes []FakeSubvolume `json:"subvolumes"`
}

// FakeDataset is one ZFS dataset.
type FakeDataset struct {
	Name       string `json:"name"`
	Mountpoint string `json:"mountpoint"`
	Referenced int64  `json:"referenced"`
	Refquota   int64  `json:"refquota"`
	// SnapDir is the snapdir property; "" is hidden, the default.
	SnapDir   string         `json:"snapdir,omitempty"`
	Snapshots []FakeSnapshot `json:"snapshots"`
}

// FakeBtrfs is one Btrfs filesystem.
type FakeBtrfs struct {
	Mountpoint string `json:"mountpoint"`
	Quotas     bool   `json:"quotas"`
}

// FakeSubvolume is one Btrfs subvolume.
type FakeSubvolume struct {
	Path       string         `json:"path"`
	ID         uint64         `json:"id"`
	Referenced int64          `json:"referenced"`
	Limit      int64          `json:"limit"`
	Snapshots  []FakeSnapshot `json:"snapshots"`
}

// FakeSnapshot is one snapshot.
type FakeSnapshot struct {
	Name       string    `json:"name"`
	Created    time.Time `json:"created"`
	Used       int64     `json:"used"`
	Referenced int64     `json:"referenced"`
}

// WriteFakeVolumes replaces volumes.json (the demo seeds it).
func WriteFakeVolumes(file string, d FakeVolumeData) error {
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	return fileutil.WriteAtomic(file, append(data, '\n'), 0o600)
}

func (f *FakeVolumes) load() (FakeVolumeData, error) {
	var d FakeVolumeData
	data, err := os.ReadFile(f.File)
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return d, fmt.Errorf("the fake host's volumes.json is damaged: %w", err)
	}
	return d, nil
}

func (f *FakeVolumes) host(path string) string {
	return filepath.Join(f.Root, filepath.Clean("/"+path))
}

func under(path, mp string) bool { return path == mp || mp == "/" || strings.HasPrefix(path, mp+"/") }

func (f *FakeVolumes) inspect(d FakeVolumeData, path string) (Volume, error) {
	v := Volume{Path: path, Kind: KindDirectory}
	if fi, err := os.Stat(f.host(path)); err != nil || !fi.IsDir() {
		if err == nil {
			err = errors.New("not a directory")
		}
		return v, fmt.Errorf("could not look at %s: %w", path, err)
	}
	zfsAt, btrfsAt := -1, -1
	var ds *FakeDataset
	for i := range d.Datasets {
		if mp := d.Datasets[i].Mountpoint; under(path, mp) && len(mp) > zfsAt {
			zfsAt, ds = len(mp), &d.Datasets[i]
		}
	}
	var fs *FakeBtrfs
	for i := range d.Btrfs {
		if mp := d.Btrfs[i].Mountpoint; under(path, mp) && len(mp) > btrfsAt {
			btrfsAt, fs = len(mp), &d.Btrfs[i]
		}
	}
	switch {
	case ds != nil && zfsAt >= btrfsAt:
		v.Filesystem, v.Dataset, v.DatasetTop = "zfs", ds.Name, ds.Mountpoint == path
		v.LimitReason = fmt.Sprintf("%s is a folder inside ZFS dataset %s, not a dataset of its own, so it has no limit of its own.", path, ds.Name)
		if !v.DatasetTop {
			return v, nil
		}
		if !strings.Contains(ds.Name, "/") {
			v.LimitReason = fmt.Sprintf("%s is the top of pool %s itself; diskyard limits and snapshots only datasets inside a pool.", path, ds.Name)
			return v, nil
		}
		v.Kind, v.CanLimit, v.LimitReason = KindDataset, true, ""
		v.UsedBytes = i64p(ds.Referenced)
		var snaps int64
		for _, s := range ds.Snapshots {
			snaps += s.Used
		}
		v.SnapshotsBytes = i64p(snaps)
		v.SnapDir = ds.SnapDir
		if v.SnapDir == "" {
			v.SnapDir = "hidden"
		}
		if ds.Refquota > 0 {
			v.LimitBytes = i64p(ds.Refquota)
		}
	case fs != nil:
		v.Filesystem, v.Quotas = "btrfs", fs.Quotas
		v.LimitReason = fmt.Sprintf("%s is a folder on Btrfs, not a subvolume of its own, so it has no limit of its own.", path)
		for _, sv := range d.Subvolumes {
			if sv.Path != path {
				continue
			}
			v.Kind, v.SubvolumeID, v.UUID = KindSubvolume, sv.ID, fmt.Sprintf("00000000-0000-0000-0000-%012d", sv.ID)
			if !fs.Quotas {
				v.LimitReason = btrfsNoQuotas(path)
				break
			}
			v.CanLimit, v.LimitReason = true, ""
			v.UsedBytes = i64p(sv.Referenced)
			if sv.Limit > 0 {
				v.LimitBytes = i64p(sv.Limit)
			}
		}
	default:
		v.Filesystem = "ext4"
		v.LimitReason = fmt.Sprintf("%s is a plain folder, so it has no limit of its own; a limit needs a ZFS dataset or a Btrfs subvolume with quotas.", path)
	}
	return v, nil
}

func (f *FakeVolumes) Inspect(_ context.Context, path string) (Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.load()
	if err != nil {
		return Volume{}, err
	}
	return f.inspect(d, path)
}

func (f *FakeVolumes) Options(_ context.Context, path string) ([]FolderOption, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.load()
	if err != nil {
		return nil, err
	}
	parent, name := filepath.Dir(path), filepath.Base(path)
	pv, err := f.inspect(d, parent)
	if err != nil {
		return nil, err
	}
	ds := FolderOption{Kind: KindDataset}
	sv := FolderOption{Kind: KindSubvolume}
	switch pv.Filesystem {
	case "zfs":
		sv.Reason = fmt.Sprintf("%s is on ZFS, not Btrfs.", parent)
		switch {
		case !pv.DatasetTop:
			ds.Reason = fmt.Sprintf("%s is a folder inside ZFS dataset %s, not the top of a dataset, so a dataset made here would not be mounted at %s; make the new folder directly in the folder of a dataset.", parent, pv.Dataset, path)
		case !ValidDatasetComponent(name):
			ds.Reason = fmt.Sprintf("%q cannot be part of a dataset's name; for a dataset, name the folder with letters, digits and _ . : - only, starting with a letter or digit.", name)
		default:
			ds.Available, ds.CanLimit, ds.Dataset = true, true, pv.Dataset+"/"+name
		}
	case "btrfs":
		ds.Reason = fmt.Sprintf("%s is on Btrfs, not ZFS.", parent)
		sv.Available, sv.CanLimit = true, pv.Quotas
		if !pv.Quotas {
			sv.LimitReason = btrfsNoQuotas(parent)
		}
	default:
		ds.Reason = fmt.Sprintf("%s is on %s, not ZFS.", parent, pv.Filesystem)
		sv.Reason = fmt.Sprintf("%s is on %s, not Btrfs.", parent, pv.Filesystem)
	}
	if !ds.Available {
		ds.LimitReason = ds.Reason
	}
	if !sv.Available && sv.LimitReason == "" {
		sv.LimitReason = sv.Reason
	}
	return []FolderOption{ds, sv}, nil
}

func (f *FakeVolumes) change(do func(d *FakeVolumeData) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.load()
	if err != nil {
		return err
	}
	if err := do(&d); err != nil {
		return err
	}
	return WriteFakeVolumes(f.File, d)
}

func (f *FakeVolumes) Create(_ context.Context, kind, path string, limit *int64) error {
	return f.change(func(d *FakeVolumeData) error {
		pv, err := f.inspect(*d, filepath.Dir(path))
		if err != nil {
			return err
		}
		if err := os.Mkdir(f.host(path), 0o755); err != nil {
			return fmt.Errorf("could not make %s: %w", path, err)
		}
		switch kind {
		case KindDataset:
			ds := FakeDataset{Name: pv.Dataset + "/" + filepath.Base(path), Mountpoint: path, Referenced: 98304, Snapshots: []FakeSnapshot{}}
			if limit != nil {
				ds.Refquota = *limit
			}
			d.Datasets = append(d.Datasets, ds)
		default:
			id := uint64(256)
			for _, sv := range d.Subvolumes {
				id = max(id, sv.ID+1)
			}
			d.Subvolumes = append(d.Subvolumes, FakeSubvolume{Path: path, ID: id, Referenced: 16384, Snapshots: []FakeSnapshot{}})
		}
		return nil
	})
}

func (f *FakeVolumes) Remove(_ context.Context, kind, path string) error {
	return f.change(func(d *FakeVolumeData) error {
		if kind == KindDataset {
			for i, ds := range d.Datasets {
				if ds.Mountpoint == path {
					d.Datasets = append(d.Datasets[:i], d.Datasets[i+1:]...)
					break
				}
			}
		} else {
			for i, sv := range d.Subvolumes {
				if sv.Path == path {
					d.Subvolumes = append(d.Subvolumes[:i], d.Subvolumes[i+1:]...)
					break
				}
			}
		}
		return os.Remove(f.host(path))
	})
}

// snaps returns the snapshot list of the volume v, for changing.
func (f *FakeVolumes) snaps(d *FakeVolumeData, v Volume) (*[]FakeSnapshot, int64, error) {
	for i := range d.Datasets {
		if v.Kind == KindDataset && d.Datasets[i].Name == v.Dataset {
			return &d.Datasets[i].Snapshots, d.Datasets[i].Referenced, nil
		}
	}
	for i := range d.Subvolumes {
		if v.Kind == KindSubvolume && d.Subvolumes[i].Path == v.Path {
			return &d.Subvolumes[i].Snapshots, d.Subvolumes[i].Referenced, nil
		}
	}
	return nil, 0, errors.New(NotSnapshottable(v))
}

func (f *FakeVolumes) SetLimit(_ context.Context, v Volume, limit *int64) error {
	return f.change(func(d *FakeVolumeData) error {
		var n int64
		if limit != nil {
			n = *limit
		}
		for i := range d.Datasets {
			if v.Kind == KindDataset && d.Datasets[i].Name == v.Dataset {
				d.Datasets[i].Refquota = n
				return nil
			}
		}
		for i := range d.Subvolumes {
			if v.Kind == KindSubvolume && d.Subvolumes[i].Path == v.Path {
				d.Subvolumes[i].Limit = n
				return nil
			}
		}
		return errors.New(v.LimitReason)
	})
}

func (f *FakeVolumes) Snapshots(_ context.Context, v Volume) ([]VolumeSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.load()
	if err != nil {
		return nil, err
	}
	list, _, err := f.snaps(&d, v)
	if err != nil {
		return nil, err
	}
	out := []VolumeSnapshot{}
	for _, s := range *list {
		t := s.Created.UTC()
		vs := VolumeSnapshot{Name: s.Name, Created: &t}
		if v.Kind == KindDataset || v.Quotas {
			vs.UsedBytes, vs.ReferencedBytes = i64p(s.Used), i64p(s.Referenced)
		}
		out = append(out, vs)
	}
	sortSnapshots(out)
	return out, nil
}

func (f *FakeVolumes) Snapshot(_ context.Context, v Volume, name string) error {
	return f.change(func(d *FakeVolumeData) error {
		list, ref, err := f.snaps(d, v)
		if err != nil {
			return err
		}
		for _, s := range *list {
			if s.Name == name {
				return fmt.Errorf("a snapshot called %s exists already", name)
			}
		}
		_, t, _ := model.ParseSnapshotName(name)
		*list = append(*list, FakeSnapshot{Name: name, Created: t, Used: 0, Referenced: ref})
		// The snapshot's files: a plain copy of the folder as it is now,
		// where a real host would show them (.zfs/snapshot or .snapshots).
		return fakeSnapshotCopy(f.host(v.Path), v, name)
	})
}

func (f *FakeVolumes) DeleteSnapshot(_ context.Context, v Volume, name string) error {
	return f.change(func(d *FakeVolumeData) error {
		list, _, err := f.snaps(d, v)
		if err != nil {
			return err
		}
		for i, s := range *list {
			if s.Name == name {
				*list = append((*list)[:i], (*list)[i+1:]...)
				top, err := snapshotTop(Volume{Path: f.host(v.Path), Kind: v.Kind}, name)
				if err != nil {
					return err
				}
				return os.RemoveAll(top)
			}
		}
		return fmt.Errorf("%s has no snapshot called %s", v.Path, name)
	})
}
