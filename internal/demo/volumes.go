package demo

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/snap"
	"diskyard/internal/system"
)

// The demo's datasets, subvolumes and snapshots (system.FakeVolumes):
//   - tank is the ZFS pool mounted on /mnt, so every folder made directly
//     in /mnt may be a dataset; media is dataset tank/media, limited to
//     4 TiB, snapshotted hourly, daily, weekly and monthly, with a manual
//     snapshot and two that another tool (sanoid) made;
//   - /srv is Btrfs without quotas, so a subvolume there has no limit;
//     archive is subvolume /srv/archive, snapshotted daily and weekly;
//   - documents, scans and backups are plain folders inside tank, so they
//     show why they cannot have snapshots.
//
// Every time is relative to when the files are written, and the last run
// of each schedule is the latest scheduled time, so nothing is overdue.

const tib = int64(1) << 40

// snapshotsConfig is the demo's snapshots.json.
var snapshotsConfig = []system.SnapshotConfig{
	{Share: "media", Keep: system.SnapshotKeep{Hourly: 24, Daily: 7, Weekly: 4, Monthly: 6}},
	{Share: "archive", Keep: system.SnapshotKeep{Daily: 14, Weekly: 8}, At: "01:00"},
}

// archivePath is the Btrfs subvolume share's folder.
const archivePath = "/srv/archive"

// writeSnapshotsConfig writes snapshots.json, read when the host is made.
func writeSnapshotsConfig(dir string) error {
	data, err := json.MarshalIndent(snapshotsConfig, "", "  ")
	if err != nil {
		return err
	}
	return system.WriteAtomic(filepath.Join(dir, "snapshots.json"), append(data, '\n'), 0o644)
}

// history makes the scheduled snapshots a schedule kept since long ago
// would hold at now: every due time of every period, labelled with the
// largest period due then, pruned by retention. Each is taken a few
// seconds after its time.
func history(c system.SnapshotConfig, now time.Time) []snap.Snap {
	label, _ := dueTimes(c, now.AddDate(0, -7, 0), now)
	var all []snap.Snap
	for t, p := range label {
		at := t.Add(4 * time.Second)
		all = append(all, snap.Snap{Name: model.SnapshotName(p, at), Period: p, Time: at.UTC()})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Time.Before(all[j].Time) })
	keep := snap.Plan(c, all, now).Keep
	var out []snap.Snap
	for _, s := range all {
		if _, ok := keep[s.Name]; ok {
			out = append(out, s)
		}
	}
	return out
}

// maxHistorySteps bounds the due times dueTimes walks for one period:
// seven months of quarter hours is about 20,600.
const maxHistorySteps = 25000

// dueTimes is every due time of every period after start and up to now,
// labelled with the largest period due then; steps is how many times it
// asked snap.Next. Each period's walk stops at maxHistorySteps, and when
// snap.Next does not move forward, so whatever the clock says (a time
// near the ends of what time.Time holds wraps around), the demo's start
// cannot spin.
func dueTimes(c system.SnapshotConfig, start, now time.Time) (label map[time.Time]string, steps int) {
	label = map[time.Time]string{}
	for _, p := range c.Periods() {
		t := snap.Next(c, p, start)
		steps++
		for n := 0; n < maxHistorySteps && !t.IsZero() && t.After(start) && !t.After(now); n++ {
			if model.SnapRank(p) > model.SnapRank(label[t]) {
				label[t] = p
			}
			next := snap.Next(c, p, t)
			steps++
			if !next.After(t) {
				break
			}
			t = next
		}
	}
	return label, steps
}

func fakeSnaps(list []snap.Snap, referenced int64) []system.FakeSnapshot {
	out := []system.FakeSnapshot{}
	for i, s := range list {
		out = append(out, system.FakeSnapshot{Name: s.Name, Created: s.Time, Used: int64(40+(i*37)%400) << 20, Referenced: referenced - int64(len(list)-i)<<30})
	}
	return out
}

// writeVolumes writes volumes.json, the snapshot runs' records and the
// archive folder, relative to now.
func writeVolumes(sys *system.System, now time.Time) error {
	dir := sys.Root
	if err := os.MkdirAll(sys.HostPath(archivePath), 0o755); err != nil {
		return err
	}
	if err := os.Chmod(sys.HostPath(archivePath), 0o755); err != nil {
		return err
	}
	mediaRef := 2*tib + 412<<30
	media := fakeSnaps(history(snapshotsConfig[0], now), mediaRef)
	// A snapshot taken by hand three days ago, and two sanoid made before
	// diskyard's schedule took over.
	manual := now.Add(-74*time.Hour - 13*time.Minute).UTC().Truncate(time.Second)
	media = append(media, system.FakeSnapshot{Name: model.SnapshotName(model.SnapManual, manual), Created: manual, Used: 3 << 30, Referenced: mediaRef - 9<<30})
	for i, days := range []int{240, 210} {
		t := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 1, 0, time.UTC).AddDate(0, 0, -days)
		media = append(media, system.FakeSnapshot{Name: "autosnap_" + t.Format("2006-01-02_15:04:05") + "_monthly", Created: t,
			Used: int64(18+i*5) << 30, Referenced: mediaRef - int64(300+i*40)<<30})
	}
	archive := fakeSnaps(history(snapshotsConfig[1], now), 0)
	d := system.FakeVolumeData{
		Datasets: []system.FakeDataset{
			{Name: "tank", Mountpoint: "/mnt", Referenced: 3 * tib, Snapshots: []system.FakeSnapshot{}},
			{Name: "tank/media", Mountpoint: "/mnt/media", Referenced: mediaRef, Refquota: 4 * tib, Snapshots: media},
		},
		Btrfs:      []system.FakeBtrfs{{Mountpoint: "/srv", Quotas: false}},
		Subvolumes: []system.FakeSubvolume{{Path: archivePath, ID: 258, Referenced: 0, Snapshots: archive}},
	}
	if err := system.WriteFakeVolumes(filepath.Join(dir, "volumes.json"), d); err != nil {
		return err
	}
	// The files in media and archive, and in each of their snapshots.
	if err := writeSampleFiles(sys, "/mnt/media", system.KindDataset, mediaFiles, media, now); err != nil {
		return err
	}
	if err := writeSampleFiles(sys, archivePath, system.KindSubvolume, archiveFiles, archive, now); err != nil {
		return err
	}
	// Each schedule: seen long ago, last started at its latest time, and
	// a history of runs ending at that one.
	stateDir := filepath.Dir(sys.HostPath(sys.Cfg.StateFile))
	for _, c := range snapshotsConfig {
		sd := snap.Dir(stateDir, c.Share)
		if err := os.RemoveAll(sd); err != nil {
			return err
		}
		last := snap.LastTick(c, now)
		if err := snap.WriteScheduler(sd, snap.SchedulerState{Since: now.AddDate(0, -7, 0).UTC(), LastStart: last.UTC()}); err != nil {
			return err
		}
		var runs []snap.Record
		for i, t := 0, last; i < 10; i++ {
			period := ""
			for _, p := range c.Periods() {
				if snap.Prev(c, p, t).Equal(t) {
					period = p
				}
			}
			at := t.Add(4 * time.Second)
			fin := at.Add(time.Second).UTC()
			name := model.SnapshotName(period, at)
			runs = append(runs, snap.Record{Trigger: "schedule", Unit: "diskyard-snapshot@" + c.Share + ".service", Started: t.UTC(), Finished: &fin,
				Outcome: snap.OutcomeOK, Result: fmt.Sprintf("Took %s. Removed 1 old snapshot; %d scheduled snapshots are kept.", name, len(history(c, at))),
				Snapshot: name, Period: period, Removed: []string{}, DurationSeconds: 1})
			// The run before: the latest time before this one.
			prev := time.Time{}
			for _, p := range c.Periods() {
				if q := snap.Prev(c, p, t.Add(-time.Second)); q.After(prev) {
					prev = q
				}
			}
			t = prev
		}
		if err := snap.WriteHistory(sd, runs); err != nil {
			return err
		}
		if err := snap.WriteRecord(sd, runs[0]); err != nil {
			return err
		}
		log := fmt.Sprintf("%s snapshot run for %s started (schedule): %s\n%s taking %s\n%s finished: ok. %s\n",
			last.Local().Format("2006-01-02 15:04:05"), c.Share, snap.Describe(c),
			last.Local().Add(4*time.Second).Format("2006-01-02 15:04:05"), runs[0].Snapshot,
			last.Local().Add(5*time.Second).Format("2006-01-02 15:04:05"), runs[0].Result)
		if err := os.WriteFile(filepath.Join(sd, snap.LogFile), []byte(log), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// sampleFile is one file of the demo's snapshotted shares: its contents
// when the snapshots were taken, and now ("" when it has been deleted
// since, so it comes back under its own name; different when it has been
// changed since, so it comes back beside the one there now).
type sampleFile struct {
	path, then, now string
}

var mediaFiles = []sampleFile{
	{"Films/Holiday 2025.mkv", "A pretend film.\n", "A pretend film.\n"},
	{"Films/Wedding.mkv", "A pretend film, deleted since.\n", ""},
	{"Music/Road trip.m3u", "Track 1\nTrack 2\n", "Track 1\nTrack 2\nTrack 3\n"},
	{"Music/Old albums/Live 1998.flac", "Pretend music.\n", "Pretend music.\n"},
	{"Notes.txt", "What to watch next, as it was.\n", "What to watch next, rewritten.\n"},
}

var archiveFiles = []sampleFile{
	{"Garden shed/Plans.pdf", "Pretend plans.\n", "Pretend plans, changed.\n"},
	{"Garden shed/Receipts/Timber.pdf", "A pretend receipt.\n", ""},
	{"Kitchen 2024/Quote.pdf", "A pretend quote.\n", "A pretend quote.\n"},
	{"report.docx", "The report as it was.\n", "The report, rewritten.\n"},
}

// writeSampleFiles empties the share folder path (on the fake host only:
// the visitors' restored copies and the snapshots' files go), writes the
// files as they were, copies them into every snapshot, then changes them
// to how they are now. Each file's time is eight months back.
func writeSampleFiles(sys *system.System, path, kind string, files []sampleFile, snaps []system.FakeSnapshot, now time.Time) error {
	host := sys.HostPath(path)
	entries, err := os.ReadDir(host)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(host, e.Name())); err != nil {
			return err
		}
	}
	then := now.AddDate(0, -8, 0)
	write := func(f sampleFile, text string) error {
		p := filepath.Join(host, filepath.FromSlash(f.path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			return err
		}
		return os.Chtimes(p, then, then)
	}
	for _, f := range files {
		if err := write(f, f.then); err != nil {
			return err
		}
	}
	// The folders are as old as their files.
	err = filepath.WalkDir(host, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() || p == host {
			return err
		}
		return os.Chtimes(p, then, then)
	})
	if err != nil {
		return err
	}
	v := system.Volume{Path: path, Kind: kind}
	for _, s := range snaps {
		if err := sys.WriteFakeSnapshotFiles(v, s.Name); err != nil {
			return err
		}
	}
	for _, f := range files {
		switch {
		case f.now == "":
			err = os.Remove(filepath.Join(host, filepath.FromSlash(f.path)))
		case f.now != f.then:
			err = write(f, f.now)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
