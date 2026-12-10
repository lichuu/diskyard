package demo

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/repl"
	"diskyard/internal/system"
)

// The demo's replication: media's scheduled snapshots go to
// backup.example.com, after each scheduled snapshot, and the copy keeps
// what the share keeps. The far server, its host key (trusted), diskyard's
// key, the copy's snapshots and bookmark, and the last runs are written
// relative to now, so it opens healthy: up to date, with sample runs.

const (
	demoFarHost    = "backup.example.com"
	demoFarDataset = "tank/copies/media"
)

// replicationsConfig is the demo's replications.json.
var replicationsConfig = []system.ReplicationConfig{{
	Share:  "media",
	Target: system.ReplicationTarget{Host: demoFarHost, User: "diskyard", Dataset: demoFarDataset},
	Keep:   &system.SnapshotKeep{Hourly: 24, Daily: 7, Weekly: 4, Monthly: 6},
}}

// writeReplicationsConfig writes replications.json, read when the host is
// made.
func writeReplicationsConfig(dir string) error {
	data, err := json.MarshalIndent(replicationsConfig, "", "  ")
	if err != nil {
		return err
	}
	return system.WriteAtomic(filepath.Join(dir, "replications.json"), append(data, '\n'), 0o644)
}

// writeReplication writes the far server, the keys and the replication's
// state, from the media snapshots writeVolumes wrote.
func writeReplication(sys *system.System, secrets string, now time.Time) error {
	fv, ok := sys.Volumes.(*system.FakeVolumes)
	if !ok {
		return fmt.Errorf("the demo's volumes are not the fake ones")
	}
	vd, err := fv.Data()
	if err != nil {
		return err
	}
	var media []system.FakeSnapshot
	for _, d := range vd.Datasets {
		if d.Name == "tank/media" {
			for _, s := range d.Snapshots {
				if k, _, ok := model.ParseSnapshotName(s.Name); ok && k != model.SnapManual {
					media = append(media, s)
				}
			}
		}
	}
	sort.Slice(media, func(i, j int) bool { return media[i].Created.Before(media[j].Created) })
	if len(media) < 2 {
		return fmt.Errorf("the demo's media share has too few snapshots to replicate")
	}
	newest := media[len(media)-1]
	far := repl.FakeFarDataset{Name: demoFarDataset, Snapshots: []repl.FakeFarSnap{}}
	for _, s := range media {
		far.Snapshots = append(far.Snapshots, repl.FakeFarSnap{Name: s.Name, GUID: repl.FakeGUID("tank/media@" + s.Name), TXG: uint64(s.Created.Unix()), Created: s.Created})
	}
	hostKey := repl.FakeHostKey("demo " + demoFarHost)
	data := repl.FakeData{
		Servers: []repl.FakeServer{{Host: demoFarHost, HostKey: hostKey, Rate: 4 << 20,
			Datasets: []repl.FakeFarDataset{{Name: "tank/copies", Snapshots: []repl.FakeFarSnap{}}, far}}},
		Bookmarks: []repl.FakeBookmark{{Dataset: "tank/media", Name: newest.Name, GUID: repl.FakeGUID("tank/media@" + newest.Name), TXG: uint64(newest.Created.Unix()), Created: newest.Created}},
	}
	file := filepath.Join(sys.Root, "replication.json")
	if err := repl.WriteFakeData(file, data); err != nil {
		return err
	}
	// diskyard's key and the far server's key, trusted.
	keys := repl.Keys{Dir: secrets}
	for _, p := range []string{keys.Private(), keys.Public(), keys.KnownHosts()} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	x := &repl.FakeExec{File: file, Volumes: fv, Keys: keys}
	if _, _, err := repl.EnsureKey(context.Background(), x, keys); err != nil {
		return err
	}
	typ, b64, _ := strings.Cut(hostKey, " ")
	hk, err := repl.ParseKey(typ, b64)
	if err != nil {
		return err
	}
	if err := repl.Trust(keys, demoFarHost, 22, hk); err != nil {
		return err
	}

	// The state: the copy has every scheduled snapshot the share has, and
	// the last runs each sent the snapshot taken just before them.
	stateDir := filepath.Dir(sys.HostPath(sys.Cfg.StateFile))
	e := replicationsConfig[0]
	dir := repl.Dir(stateDir, e.Share)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	cp := repl.Copy{Target: e.Target.String(), Sent: []repl.Sent{}, Taken: []string{}, Newest: newest.Name}
	nt := newest.Created.UTC()
	cp.NewestTime = &nt
	for _, s := range media {
		cp.Sent = append(cp.Sent, repl.Sent{Name: s.Name, ID: repl.FakeGUID("tank/media@" + s.Name), Created: s.Created.UTC()})
	}
	if err := repl.WriteCopy(dir, cp); err != nil {
		return err
	}
	if err := repl.WriteScheduler(dir, repl.SchedulerState{Since: now.AddDate(0, -7, 0).UTC(), LastStart: newest.Created.Add(time.Second).UTC(), AfterSnapshot: newest.Name}); err != nil {
		return err
	}
	var runs []repl.Record
	for i := len(media) - 1; i >= 0 && len(runs) < 12; i-- {
		s := media[i]
		start := s.Created.Add(time.Second).UTC()
		size := int64(5<<20) + int64(i%7)<<20
		secs := size / (4 << 20)
		fin := start.Add(time.Duration(secs+2) * time.Second)
		st := s.Created.UTC()
		runs = append(runs, repl.Record{Trigger: repl.TriggerAfterSnapshot, Started: start, Finished: &fin, Outcome: repl.OutcomeOK,
			Result: "Sent " + s.Name + "; the copy is up to date.", Kind: "zfs", Target: cp.Target, Sent: []string{s.Name},
			BytesSent: size, BytesTotal: size, Snapshot: s.Name, SnapshotTime: &st, Removed: []string{}, DurationSeconds: secs + 2})
	}
	if err := repl.WriteHistory(dir, runs); err != nil {
		return err
	}
	if err := repl.WriteRecord(dir, runs[0]); err != nil {
		return err
	}
	r := runs[0]
	at := func(d time.Duration) string { return r.Started.Add(d).Local().Format("2006-01-02 15:04:05") }
	log := fmt.Sprintf("%s replication of media to %s started (after-snapshot)\n"+
		"%s the copy has %s; sending %s (%s)\n"+
		"%s zfs send -L -e -c -i 'tank/media@%s' 'tank/media@%s' | ssh ... zfs receive -u -s %s\n"+
		"%s finished: ok. %s\n",
		at(0), cp.Target, at(time.Second), media[len(media)-2].Name, newest.Name, formatMiB(r.BytesSent),
		at(time.Second), media[len(media)-2].Name, newest.Name, demoFarDataset,
		at(time.Duration(r.DurationSeconds)*time.Second), r.Result)
	return os.WriteFile(filepath.Join(dir, repl.LogFile), []byte(log), 0o600)
}

func formatMiB(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }
