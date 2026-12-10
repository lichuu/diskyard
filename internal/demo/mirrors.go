package demo

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/mirror"
	"diskyard/internal/system"
)

// One cloud mirror: the documents share copied every night to a pretend
// Backblaze B2 bucket, with two weeks of good runs. The fake rclone copies
// into fake/rclone/b2/, which holds what the bucket would: the documents as
// they are now, and Letters/Bank.pdf, gone from the share since and kept at
// the destination because a copy never deletes. Every reset puts it back.

// mirrorsConfig is the demo's mirrors.json.
var mirrorsConfig = []system.MirrorConfig{
	{Name: "documents-offsite", Source: "/mnt/documents", Destination: "b2:demo-documents/nas", Mode: system.MirrorCopy,
		Schedule: system.JobSchedule{At: "01:30"}, LimitUploadKiB: 2000, Excludes: []string{"*.tmp"}},
}

// RclonePace is how long the demo's rclone takes per file, so a run can be
// watched and stopped.
const RclonePace = 700 * time.Millisecond

// mirrorFiles writes the config the fake host reads when it is made.
func mirrorFiles(put func(string, any) error, files map[string][]byte) error {
	if err := put("mirrors.json", mirrorsConfig); err != nil {
		return err
	}
	files["fake/rclone-remotes.txt"] = []byte("b2:\n")
	return nil
}

// resetMirrors puts the pretend bucket, the mirror's history and the list
// of rclone's remotes back. It runs after the documents share's files are.
func resetMirrors(sys *system.System, now time.Time) error {
	m := mirrorsConfig[0]
	far := filepath.Join(sys.Root, "fake", "rclone")
	if err := os.RemoveAll(far); err != nil {
		return err
	}
	bucket := filepath.Join(far, "b2", "demo-documents", "nas")
	src := sys.HostPath(m.Source)
	var files, bytes int64
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		to := filepath.Join(bucket, rel)
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(to, data, 0o644); err != nil {
			return err
		}
		files++
		bytes += int64(len(data))
		return os.Chtimes(to, fi.ModTime(), fi.ModTime())
	})
	if err != nil {
		return err
	}
	for _, f := range backupFiles {
		if f.now == "" && strings.HasPrefix(f.path, "mnt/documents/Letters/") {
			to := filepath.Join(bucket, strings.TrimPrefix(f.path, "mnt/documents/"))
			if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(to, []byte(f.then), 0o644); err != nil {
				return err
			}
		}
	}

	stateDir := filepath.Dir(sys.HostPath(sys.Cfg.StateFile))
	dir := mirror.Dir(stateDir, m.Name)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	// Fourteen nightly runs at 01:30, the newest last night's; the first
	// copied everything, later ones what had changed.
	last := time.Date(now.Year(), now.Month(), now.Day(), 1, 30, 0, 0, now.Location())
	if !last.Before(now) {
		last = last.AddDate(0, 0, -1)
	}
	var hist []mirror.Record
	for i := 0; i < 14; i++ {
		start := last.AddDate(0, 0, -i)
		took := time.Duration(9+i%4) * time.Second
		c := &mirror.Counts{}
		switch {
		case i == 13:
			c.New, c.Bytes = files+1, bytes+40
			took = 41 * time.Second
		case i%5 == 2:
			c.Updated, c.Bytes = 1, 23
		}
		fin := start.Add(took).UTC()
		r := mirror.Record{Kind: mirror.KindRun, Trigger: "schedule", Mode: m.EffectiveMode(), Source: m.Source, Destination: m.Destination,
			Started: start.UTC(), Finished: &fin, Outcome: mirror.OutcomeOK, Step: "copying", DurationSeconds: int64(took / time.Second), Counts: c}
		r.Result = demoRunSentence(*c)
		hist = append(hist, r)
	}
	if err := mirror.WriteHistory(dir, hist); err != nil {
		return err
	}
	newest := hist[0]
	newest.Items = []mirror.Item{}
	if err := mirror.WriteRecord(dir, newest); err != nil {
		return err
	}
	if err := mirror.WriteScheduler(dir, mirror.SchedulerState{Since: last.AddDate(0, 0, -14).UTC(), LastStart: last.UTC()}); err != nil {
		return err
	}
	log := fmt.Sprintf("%s run of mirror %s started (schedule): copy %s to %s\n%s rclone v1.68.2\n%s step: copying\n%s finished: ok. %s\n",
		stamp(last), m.Name, m.Source, m.Destination, stamp(last), stamp(last.Add(time.Second)), stamp(last.Add(9*time.Second)), newest.Result)
	if err := system.WriteAtomic(filepath.Join(dir, mirror.LogFile(mirror.KindRun)), []byte(log), 0o600); err != nil {
		return err
	}
	return mirror.WriteRemotes(stateDir, mirror.Remotes{CheckedAt: now.UTC(), Names: []string{"b2"}, Version: "rclone v1.68.2"})
}

func stamp(t time.Time) string { return t.Format("2006-01-02 15:04:05") }

func demoRunSentence(c mirror.Counts) string {
	if c.New+c.Updated == 0 {
		return "Up to date: nothing had changed."
	}
	return fmt.Sprintf("Done: %d new and %d changed files copied (%s).", c.New, c.Updated, mirror.Bytes(c.Bytes))
}
