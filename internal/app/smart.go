package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"diskyard/internal/storage"
)

// Disk health through a helper unit. The packaged web service has a private
// /dev and neither CAP_SYS_RAWIO nor CAP_SYS_ADMIN, so smartctl cannot open
// a disk inside it. When a storage read finds a disk's device node missing
// from its /dev, it starts diskyard-smart.service, which runs "diskyard
// storage health" (the same lsblk and smartctl reads, outside that sandbox
// but in a tight one of its own) and writes smart.json in the state
// directory; the storage read waits a bounded time for a new report and
// takes those disks' health from it. A process that can see the nodes (a
// terminal, a container, an unsandboxed unit) reads them itself, as before.
// The same unit reads LVM too (reader.go).

const (
	// SmartUnit is the disk health reader's unit.
	SmartUnit = "diskyard-smart.service"
	// smartFile is its report, beside the state file.
	smartFile = "smart.json"
	// smartStaleAfter is how old a report may be before the disks it covers
	// are unknown: three of the monitor's storage reads.
	smartStaleAfter = 3 * monitorStorageEvery
	// smartGrace is how long after this process first started the reader a
	// missing or old report is still "not reported yet" rather than stale.
	smartGrace = 2 * time.Minute
	// smartMaxWait bounds the wait for a new report inside a storage read
	// (which has storageDeadline in all); a report that lands later is
	// picked up by smartLate.
	smartMaxWait = 40 * time.Second
	// smartLate is how long a report that did not land in time is watched
	// for; when it lands, the storage report is read again with it.
	smartLate = 5 * time.Minute
)

// smartState is App's share of the disk health reader.
type smartState struct {
	mu sync.Mutex
	// waitingSince is when this process started the reader for the disks
	// with no new health report landing since; zero once one lands.
	// lvmWaitingSince is the same for the LVM report.
	waitingSince    time.Time
	lvmWaitingSince time.Time
	// late is set while a goroutine watches for a report that did not land
	// in time.
	late bool
	// hidden, poll, maxWait and canOpen are replaced by tests.
	hidden  func(path string) bool
	poll    time.Duration
	maxWait time.Duration
	canOpen func(path string) error
}

// readerRun is one storage read's use of the reader: the first of the disk
// health and LVM paths that needs it starts it, and the other uses that
// start rather than starting it again.
type readerRun struct {
	// start says whether this read may start the reader.
	start bool
	tried bool
	begun time.Time
	err   error
	// healthLanded is set when the disk health path saw a new report land
	// in this read. The reader writes the LVM report first, so the LVM path
	// then has nothing to wait for.
	healthLanded bool
}

func (a *App) smartPath() string { return filepath.Join(a.stateDir(), smartFile) }

func (a *App) smartPoll() time.Duration {
	if a.smart.poll > 0 {
		return a.smart.poll
	}
	return 250 * time.Millisecond
}

// readerWait is the longest a storage read waits for a new report; the fake
// host, where no reader writes one, waits a second.
func (a *App) readerWait() time.Duration {
	switch {
	case a.smart.maxWait > 0:
		return a.smart.maxWait
	case a.Sys.Root != "":
		return time.Second
	}
	return smartMaxWait
}

// readerGrace is smartGrace, or none on the fake host, so its pages show
// at once what a reader that never reports looks like.
func (a *App) readerGrace() time.Duration {
	if a.Sys.Root != "" {
		return 0
	}
	return smartGrace
}

// storageOptions decides, per disk and for LVM, whether this process reads
// it or the disk health reader does; start says whether this read may start
// the reader (every storage read but the one that picks up a late report).
func (a *App) storageOptions(start bool) storage.Options {
	run := &readerRun{start: start}
	return storage.Options{Hidden: a.nodeHidden,
		Elsewhere: func(ctx context.Context, disks []*storage.Disk) storage.Elsewhere {
			return a.smartElsewhere(ctx, disks, run)
		},
		LVM: func(ctx context.Context, devs []string) (*storage.LVMFile, string, error) {
			return a.lvmElsewhere(ctx, run)
		}}
}

// fakeHiddenFile lists, on the fake host, the device paths (one a line) to
// treat as missing from this process's /dev, as the packaged service's
// private /dev would, so dev mode can show the readings that go through
// the reader.
const fakeHiddenFile = "fake/hidden-devices.txt"

// nodeHidden reports whether the device node at path is missing from this
// process's /dev. The fake host hides only what fakeHiddenFile lists: its
// runner answers for its fake disks.
func (a *App) nodeHidden(path string) bool {
	if a.smart.hidden != nil {
		return a.smart.hidden(path)
	}
	if a.Sys.Root != "" {
		data, err := os.ReadFile(filepath.Join(a.Sys.Root, fakeHiddenFile))
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(line) == path {
				return true
			}
		}
		return false
	}
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// startReader starts the reader once in a storage read, when the read may:
// the first caller starts it, later ones get the same answer. begun is when
// it was started (zero when it was not).
func (a *App) startReader(ctx context.Context, run *readerRun) (begun time.Time, err error) {
	if !run.start {
		return time.Time{}, nil
	}
	if !run.tried {
		run.tried = true
		run.begun = a.now()
		run.err = a.systemctlStart(ctx, SmartUnit)
	}
	if run.err != nil {
		return time.Time{}, run.err
	}
	return run.begun, nil
}

// awaitReport waits a bounded time for landed, re-reading the report with
// reread, as a storage read that started the reader does. While an earlier
// start's report is still being watched for it does not wait again: a
// reader that is slow, or broken, holds up at most one storage read per
// watch, and the watch reads again when it lands. When nothing lands in
// time it starts that watch, with check reading the report afresh.
func (a *App) awaitReport(ctx context.Context, landed func() bool, reread func(), check func() bool) {
	a.smart.mu.Lock()
	watching := a.smart.late
	a.smart.mu.Unlock()
	if watching {
		return
	}
	until := time.Now().Add(a.readerWait())
	if dl, ok := ctx.Deadline(); ok && dl.Add(-time.Second).Before(until) {
		until = dl.Add(-time.Second)
	}
	t := time.NewTicker(a.smartPoll())
wait:
	for !landed() && time.Now().Before(until) {
		select {
		case <-ctx.Done():
			break wait
		case <-t.C:
			reread()
		}
	}
	t.Stop()
	if !landed() {
		a.watchLate(check)
	}
}

// The problems of the disk health reader. Each is once, not per disk.
const (
	smartKeyNotInstalled = "storage:smart-reader:not-installed"
	smartKeyStartFailed  = "storage:smart-reader:start-failed"
	smartKeyStale        = "storage:smart-reader:stale"
	smartKeyBadReport    = "storage:smart-reader:bad-report"

	smartLead  = "Can't read disk health, so disk alerts can't fire. "
	smartCheck = " Check \"systemctl status " + SmartUnit + "\" and \"journalctl -u " + SmartUnit + "\"."
)

// smartElsewhere fills in the health of the disks this process cannot open
// from the reader's report, starting the reader first when start is set and
// waiting a bounded time for its new report.
func (a *App) smartElsewhere(ctx context.Context, disks []*storage.Disk, run *readerRun) storage.Elsewhere {
	unknown := func(msg string) {
		for _, d := range disks {
			d.Health = &storage.Health{Status: "unknown", Error: msg}
		}
	}
	begun := a.now()
	if run.start {
		started, err := a.startReader(ctx, run)
		if err != nil {
			unknown("Not read: couldn't start " + SmartUnit + ".")
			var se *unitStartError
			if errors.As(err, &se) && se.notInstalled {
				return storage.Elsewhere{Alerts: []storage.Alert{{Key: smartKeyNotInstalled,
					Text: smartLead + se.msg}}}
			}
			return storage.Elsewhere{Alerts: []storage.Alert{{Key: smartKeyStartFailed,
				Text: smartLead + strings.TrimSuffix(a.Sys.Scrub(err.Error()), ".") + "." + smartCheck}}}
		}
		begun = started
		a.smart.mu.Lock()
		if a.smart.waitingSince.IsZero() {
			a.smart.waitingSince = begun
		}
		a.smart.mu.Unlock()
	}

	f, err := a.readSmartFile()
	landed := func() bool { return err == nil && f != nil && !f.ReadAt.Before(begun) }
	if run.start {
		a.awaitReport(ctx, landed, func() { f, err = a.readSmartFile() }, func() bool {
			f, err := a.readSmartFile()
			return err == nil && f != nil && !f.ReadAt.Before(begun)
		})
		run.healthLanded = landed()
	}
	// A report read after the reader was first started ends the wait.
	a.smart.mu.Lock()
	if err == nil && f != nil && !a.smart.waitingSince.IsZero() && !f.ReadAt.Before(a.smart.waitingSince) {
		a.smart.waitingSince = time.Time{}
	}
	a.smart.mu.Unlock()

	now := a.now()
	switch {
	case err != nil:
		unknown("Not read: couldn't read the disk health report.")
		return storage.Elsewhere{Alerts: []storage.Alert{{Key: smartKeyBadReport,
			Text: smartLead + "Couldn't read the report of " + SmartUnit + ": " + strings.TrimSuffix(a.Sys.Scrub(err.Error()), ".") + "." + smartCheck}}}
	case f == nil || now.Sub(f.ReadAt) >= smartStaleAfter:
		a.smart.mu.Lock()
		since := a.smart.waitingSince
		a.smart.mu.Unlock()
		if !since.IsZero() && now.Sub(since) < a.readerGrace() {
			// Just started, and the first report takes a while: the disks
			// are not read yet, which is not a fault.
			return storage.Elsewhere{Notes: []string{"waiting for the first report from " + SmartUnit}}
		}
		var when string
		switch {
		case f != nil:
			when = "hasn't reported since " + localMinute(f.ReadAt)
		case !since.IsZero():
			when = "hasn't reported since it was started at " + localMinute(since)
		default:
			when = "hasn't reported"
		}
		unknown("Not read: " + SmartUnit + " " + when + ".")
		return storage.Elsewhere{Alerts: []storage.Alert{{Key: smartKeyStale,
			Text: smartLead + SmartUnit + " " + when + "." + smartCheck}}}
	}

	var e storage.Elsewhere
	if f.Disks == nil {
		unknown("Not read: the disk health reader couldn't list the disks: " + a.Sys.Scrub(f.LsblkError))
		e.Notes = append(e.Notes, "the disk health reader: "+a.Sys.Scrub(f.LsblkError))
		return e
	}
	for _, d := range f.Fill(disks) {
		d.Health = &storage.Health{Status: "unknown", Error: "Not read: the last disk health report doesn't list this disk."}
	}
	if f.SmartctlError != "" {
		e.Notes = append(e.Notes, "the disk health reader: "+a.Sys.Scrub(f.SmartctlError))
	}
	return e
}

// localMinute is a time as the problems show it.
func localMinute(t time.Time) string { return t.Local().Format("2006-01-02 15:04") }
