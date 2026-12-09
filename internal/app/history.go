package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/history"
)

// The performance history (DESIGN.md "Performance history"): "diskyard
// serve" samples the host every 10 seconds and keeps the history in memory,
// saved to history.json.gz beside the state file every 10 minutes and when
// it stops. A process that does not serve (the command line, the stdio MCP
// server) reads that file.

const (
	// historyFile is the saved history, beside the state file.
	historyFile = "history.json.gz"
	// historySaveEvery is how often the history is saved while serving.
	historySaveEvery = 10 * time.Minute
	// historyFreshFor is how old a storage or clients report may be and
	// still give a reading: the monitor reads them every 5 minutes.
	historyFreshFor = 15 * time.Minute
)

type historyState struct {
	mu      sync.Mutex
	rec     *history.Recorder
	running bool
	// setAside is the sentence saying the saved file could not be read and
	// was moved aside, shown with every view while serving.
	setAside string
	// saveErr is the last failure to save, "" once a save works.
	saveErr string
	// tick and saveTick replace the timers in tests.
	tick func(time.Duration) <-chan time.Time
}

// HistoryFake, when set, is the pretend server whose /proc and /sys files
// RunHistory writes under the fake host's root before each sample (dev mode
// and the demo). HistorySeedDays fills that many days of made-up past at
// start when there is no saved history.
type HistoryFake struct {
	Model    history.FakeModel
	SeedDays int
}

// HistoryPath is where the history is saved, as opened on this machine.
func (a *App) HistoryPath() string {
	return filepath.Join(filepath.Dir(a.Store.Path), historyFile)
}

// recorder returns the history recorder, made on first use.
func (a *App) recorder() *history.Recorder {
	h := &a.hist
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.rec == nil {
		h.rec = history.New(a.Sys)
		h.rec.Extra = a.historyReadings
	}
	return h.rec
}

// historyReadings are the values the history takes from what diskyard
// already holds: each pool's space used, from the last storage read, and
// the SMB clients connected, from the last clients read. Nothing is probed
// for them.
func (a *App) historyReadings() []history.Reading {
	var out []history.Reading
	now := a.now()
	if rep, at, ok := a.health.storage.peek(); ok && now.Sub(at) < historyFreshFor {
		seen := map[string]bool{}
		for _, p := range rep.Pools {
			// An LVM volume group's "used" is the space handed to its
			// volumes, not data: a group that is fully handed out is
			// normal, and would read as a pool about to fill.
			if p.Kind == "lvm" || p.SizeBytes == nil || p.UsedBytes == nil || *p.SizeBytes <= 0 || seen[p.Name] {
				continue
			}
			seen[p.Name] = true
			out = append(out, history.Reading{Key: history.Key{Group: history.GroupSpace, Subject: p.Name, Metric: "used"},
				Value: float64(*p.UsedBytes), Capacity: float64(*p.SizeBytes)})
		}
	}
	if rep, at, ok := a.health.clients.peek(); ok && now.Sub(at) < historyFreshFor {
		for _, s := range rep.Sources {
			if s.Name == "smb" && s.Available && s.Error == "" {
				out = append(out, history.Reading{Key: history.Key{Group: history.GroupClients, Subject: "smb", Metric: "connected"},
					Value: float64(len(rep.SMB))})
			}
		}
	}
	return out
}

// loadHistory reads the saved history into rec. A missing file is no
// history. With setAside, a file that cannot be read (damaged, or written
// by a newer diskyard) is renamed to history.json.gz.unreadable, replacing
// an older one, so recording can start afresh without ever writing over it;
// the returned sentence says so.
func (a *App) loadHistory(rec *history.Recorder, setAside bool) (string, error) {
	path := a.HistoryPath()
	data, err := readCapped(path, history.MaxFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err == nil {
		err = rec.Decode(data)
	}
	if err == nil {
		return "", nil
	}
	why := a.Sys.Scrub(err.Error())
	if !setAside {
		return "", &Error{Code: CodeInternal, Msg: "The saved performance history could not be read: " + why + "."}
	}
	aside := path + ".unreadable"
	if rerr := os.Rename(path, aside); rerr != nil {
		return "", fmt.Errorf("the saved performance history could not be read (%s) nor moved aside: %s", why, a.Sys.Scrub(rerr.Error()))
	}
	return fmt.Sprintf("The saved performance history could not be read (%s), so it was moved to %s and recording started afresh.", why, a.Sys.Scrub(aside)), nil
}

// readCapped reads a file of at most limit bytes.
func readCapped(path string, limit int64) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Size() > limit {
		return nil, fmt.Errorf("it is larger than %d bytes", limit)
	}
	return os.ReadFile(path)
}

// saveHistory writes the history file atomically, private to root.
func (a *App) saveHistory(rec *history.Recorder) {
	data, err := rec.Encode(a.now())
	if err == nil && data != nil {
		err = fileutil.WriteAtomic(a.HistoryPath(), data, 0o600)
	}
	h := &a.hist
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case err != nil && h.saveErr == "":
		h.saveErr = a.Sys.Scrub(err.Error())
		a.logf("history: could not save %s: %s; this is logged again only once saving works", a.Sys.Scrub(a.HistoryPath()), h.saveErr)
	case err == nil && h.saveErr != "":
		h.saveErr = ""
		a.logf("history: saving works again")
	}
}

// RunHistory samples the host every 10 seconds until ctx is done, saving
// the history every 10 minutes and once more as it stops. "diskyard serve"
// and the demo run it. A saved file that cannot be read is moved aside and
// reported, never written over. It returns when the last save is done.
func (a *App) RunHistory(ctx context.Context, fake *HistoryFake) error {
	h := &a.hist
	h.mu.Lock()
	if h.running {
		h.mu.Unlock()
		return nil
	}
	h.running = true
	tick := h.tick
	h.mu.Unlock()
	rec := a.recorder()
	note, err := a.loadHistory(rec, true)
	if err != nil {
		h.mu.Lock()
		h.running = false
		h.mu.Unlock()
		return err
	}
	h.mu.Lock()
	h.setAside = note
	h.mu.Unlock()
	if note != "" {
		a.logf("history: %s", note)
	}
	if fake != nil {
		if rec.Since().IsZero() {
			rec.Seed(fake.Model, a.now(), fake.SeedDays)
		}
	}
	if tick == nil {
		tick = func(d time.Duration) <-chan time.Time { return time.After(d) }
	}
	lastSave := a.now()
	for {
		now := a.now()
		if fake != nil && a.Sys.Root != "" {
			if err := history.WriteFakeHost(a.Sys.Root, fake.Model, now); err != nil {
				a.logf("history: could not write the fake host's /proc: %s", a.Sys.Scrub(err.Error()))
			}
		}
		rec.Sample(now)
		if now.Sub(lastSave) >= historySaveEvery {
			a.saveHistory(rec)
			lastSave = now
		}
		// Sample on whole 10-second marks, so each lands in its own bucket.
		wait := history.SampleEvery*time.Second - time.Duration(now.UnixNano()%int64(history.SampleEvery*time.Second))
		select {
		case <-ctx.Done():
			a.saveHistory(rec)
			return nil
		case <-tick(wait):
		}
	}
}

func (a *App) logf(format string, v ...any) { a.logger().Printf(format, v...) }

// History returns the history over the named range: hour, day, month or
// year. While serving it is what is in memory; in any other process it is
// read from the file the server saves.
func (a *App) History(ctx context.Context, rangeName string) (history.View, error) {
	rng, ok := history.Ranges[rangeName]
	if !ok {
		return history.View{}, invalid("range must be hour, day, month or year.")
	}
	if err := ctx.Err(); err != nil {
		return history.View{}, err
	}
	h := &a.hist
	h.mu.Lock()
	running, note, saveErr := h.running, h.setAside, h.saveErr
	h.mu.Unlock()
	if running {
		v := a.recorder().View(rng, a.now())
		if note != "" {
			v.Notes = append(v.Notes, note)
		}
		if saveErr != "" {
			v.Notes = append(v.Notes, "The history could not be saved: "+saveErr+". It is kept while diskyard runs but would be lost on a restart.")
		}
		return v, nil
	}
	rec := history.New(a.Sys)
	if _, err := a.loadHistory(rec, false); err != nil {
		return history.View{}, err
	}
	v := rec.View(rng, a.now())
	if v.Since == nil {
		v.Notes = append(v.Notes, "No history has been saved yet. diskyard serve records it and saves it every 10 minutes.")
	} else {
		v.Notes = append(v.Notes, "Read from the file diskyard serve saves every 10 minutes, so the last few minutes may be missing.")
	}
	return v, nil
}
