package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"diskyard/internal/fileutil"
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
	// waitingSince is when this process started the reader with no new
	// report landing since; zero once one lands.
	waitingSince time.Time
	// late is set while a goroutine watches for a report that did not land
	// in time.
	late bool
	// hidden, poll and maxWait are replaced by tests.
	hidden  func(path string) bool
	poll    time.Duration
	maxWait time.Duration
}

func (a *App) smartPath() string { return filepath.Join(a.stateDir(), smartFile) }

func (a *App) smartPoll() time.Duration {
	if a.smart.poll > 0 {
		return a.smart.poll
	}
	return 250 * time.Millisecond
}

// storageOptions decides, per disk, whether this process reads it or the
// disk health reader does; start says whether this read may start the
// reader (every storage read but the one that picks up a late report).
func (a *App) storageOptions(start bool) storage.Options {
	return storage.Options{Hidden: a.nodeHidden, Elsewhere: func(ctx context.Context, disks []*storage.Disk) storage.Elsewhere {
		return a.smartElsewhere(ctx, disks, start)
	}}
}

// nodeHidden reports whether the device node at path is missing from this
// process's /dev. The fake host never hides one: its runner answers for
// its fake disks.
func (a *App) nodeHidden(path string) bool {
	if a.smart.hidden != nil {
		return a.smart.hidden(path)
	}
	if a.Sys.Root != "" {
		return false
	}
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// The problems of the disk health reader. Each is once, not per disk.
const (
	smartKeyNotInstalled = "storage:smart-reader:not-installed"
	smartKeyStartFailed  = "storage:smart-reader:start-failed"
	smartKeyStale        = "storage:smart-reader:stale"
	smartKeyBadReport    = "storage:smart-reader:bad-report"

	smartLead  = "Disk health cannot be read, so no disk alert can fire. "
	smartCheck = " Check it with \"systemctl status " + SmartUnit + "\" and \"journalctl -u " + SmartUnit + "\"."
)

// smartElsewhere fills in the health of the disks this process cannot open
// from the reader's report, starting the reader first when start is set and
// waiting a bounded time for its new report.
func (a *App) smartElsewhere(ctx context.Context, disks []*storage.Disk, start bool) storage.Elsewhere {
	unknown := func(msg string) {
		for _, d := range disks {
			d.Health = &storage.Health{Status: "unknown", Error: msg}
		}
	}
	begun := a.now()
	if start {
		if err := a.systemctlStart(ctx, SmartUnit); err != nil {
			unknown("Not read: " + SmartUnit + " could not be started; see the problems.")
			var se *unitStartError
			if errors.As(err, &se) && se.notInstalled {
				return storage.Elsewhere{Alerts: []storage.Alert{{Key: smartKeyNotInstalled,
					Text: smartLead + "diskyard's service cannot open the disks itself and reads them through " + SmartUnit + ". " + se.msg}}}
			}
			return storage.Elsewhere{Alerts: []storage.Alert{{Key: smartKeyStartFailed,
				Text: smartLead + strings.TrimSuffix(a.Sys.Scrub(err.Error()), ".") + "." + smartCheck}}}
		}
		a.smart.mu.Lock()
		if a.smart.waitingSince.IsZero() {
			a.smart.waitingSince = begun
		}
		a.smart.mu.Unlock()
	}

	f, err := a.readSmartFile()
	landed := func() bool { return err == nil && f != nil && !f.ReadAt.Before(begun) }
	// While an earlier start's report is still being watched for, this read
	// does not wait again: a reader that is slow, or broken, holds up at most
	// one storage read per watch, and the watch reads again when it lands.
	a.smart.mu.Lock()
	watching := a.smart.late
	a.smart.mu.Unlock()
	if start && !watching {
		wait := smartMaxWait
		if a.smart.maxWait > 0 {
			wait = a.smart.maxWait
		}
		until := time.Now().Add(wait)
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
				f, err = a.readSmartFile()
			}
		}
		t.Stop()
		if !landed() {
			a.watchLateSmart(begun)
		}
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
		unknown("Not read: the disk health reader's report could not be read; see the problems.")
		return storage.Elsewhere{Alerts: []storage.Alert{{Key: smartKeyBadReport,
			Text: smartLead + "The report of " + SmartUnit + " could not be read: " + strings.TrimSuffix(a.Sys.Scrub(err.Error()), ".") + "." + smartCheck}}}
	case f == nil || now.Sub(f.ReadAt) >= smartStaleAfter:
		a.smart.mu.Lock()
		since := a.smart.waitingSince
		a.smart.mu.Unlock()
		if !since.IsZero() && now.Sub(since) < smartGrace {
			// Just started, and the first report takes a while: the disks
			// are not read yet, which is not a fault.
			return storage.Elsewhere{Notes: []string{"the disk health reader (" + SmartUnit + ") has not reported yet; the disks' health shows when it does"}}
		}
		var when string
		switch {
		case f != nil:
			when = "has not reported since " + localMinute(f.ReadAt)
		case !since.IsZero():
			when = "has not reported since diskyard started it at " + localMinute(since)
		default:
			when = "has not reported"
		}
		unknown("Not read: the disk health reader, " + SmartUnit + ", " + when + ".")
		return storage.Elsewhere{Alerts: []storage.Alert{{Key: smartKeyStale,
			Text: smartLead + "The disk health reader, " + SmartUnit + ", " + when + "." + smartCheck}}}
	}

	var e storage.Elsewhere
	if f.Disks == nil {
		unknown("Not read: the disk health reader could not list the disks: " + a.Sys.Scrub(f.LsblkError))
		e.Notes = append(e.Notes, "the disk health reader: "+a.Sys.Scrub(f.LsblkError))
		return e
	}
	for _, d := range f.Fill(disks) {
		d.Health = &storage.Health{Status: "unknown", Error: "Not read: the disk health reader's last report does not list this disk."}
	}
	if f.SmartctlError != "" {
		e.Notes = append(e.Notes, "the disk health reader: "+a.Sys.Scrub(f.SmartctlError))
	}
	return e
}

// localMinute is a time as the problems show it.
func localMinute(t time.Time) string { return t.Local().Format("2006-01-02 15:04") }

// readSmartFile reads the reader's report: nil and no error when there is
// none. The file must be a regular file of this process's user that group
// and others cannot write, of at most storage.MaxHealthFile bytes.
func (a *App) readSmartFile() (*storage.HealthFile, error) {
	path := a.smartPath()
	fh, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = fh.Close() }() // read-only; nothing to lose on close
	fi, err := fh.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file", path)
	case fi.Mode().Perm()&0o022 != 0:
		return nil, fmt.Errorf("%s may be written by group or others (mode %04o)", path, fi.Mode().Perm())
	case !ok || int(st.Uid) != os.Geteuid():
		return nil, fmt.Errorf("%s belongs to another user", path)
	}
	data, err := io.ReadAll(io.LimitReader(fh, storage.MaxHealthFile+1))
	if err != nil {
		return nil, err
	}
	f, err := storage.ParseHealthFile(data, a.now())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &f, nil
}

// watchLateSmart watches, in the background, for the report of a reader
// started at begun that did not land within the storage read, and reads the
// storage again with it once it does (publishing a storage event when that
// changes the report). One watch at a time.
func (a *App) watchLateSmart(begun time.Time) {
	a.smart.mu.Lock()
	if a.smart.late {
		a.smart.mu.Unlock()
		return
	}
	a.smart.late = true
	a.smart.mu.Unlock()
	go func() {
		defer func() {
			a.smart.mu.Lock()
			a.smart.late = false
			a.smart.mu.Unlock()
		}()
		poll := 2 * time.Second
		if a.smart.poll > 0 {
			poll = a.smart.poll
		}
		for end := time.Now().Add(smartLate); time.Now().Before(end); {
			time.Sleep(poll)
			f, err := a.readSmartFile()
			if err == nil && f != nil && !f.ReadAt.Before(begun) {
				a.rereadStorage(false)
				return
			}
		}
	}()
}

// WriteDiskHealth is the disk health reader ("diskyard storage health", run
// by diskyard-smart.service): it lists the disks and reads each one's SMART
// health as a storage read does, on the same deadline, and replaces the
// report (mode 0600) atomically. It returns the report and where it went.
func (a *App) WriteDiskHealth(ctx context.Context) (storage.HealthFile, string, error) {
	ctx, cancel := context.WithTimeout(ctx, storageDeadline)
	defer cancel()
	f := storage.ReadHealth(ctx, a.Sys.Runner, func() time.Time { return a.now() })
	data, err := json.Marshal(f)
	if err != nil {
		return f, "", err
	}
	path := a.smartPath()
	if len(data) > storage.MaxHealthFile {
		return f, path, fmt.Errorf("the report is larger than %d KiB, more than the web service reads", storage.MaxHealthFile>>10)
	}
	if err := fileutil.WriteAtomic(path, append(data, '\n'), 0o600); err != nil {
		return f, path, fmt.Errorf("could not write %s: %w", path, err)
	}
	return f, path, nil
}
