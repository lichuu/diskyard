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
	"syscall"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/storage"
)

// The reader's two reports, and LVM through it. diskyard-smart.service
// writes smart.json (the disks' SMART health, smart.go) and lvm.json (the
// rows of vgs, pvs and lvs): vgs must open the physical volumes, which the
// packaged web service's private /dev hides, just as smartctl must open the
// disks. When a storage read finds a physical volume's device node missing,
// it takes the volume groups from lvm.json under the same rules as the
// disks' health: the same start (once per read, shared with the disk
// health path), the same bounded wait and late watch, the same freshness.

// LVMReportName is the reader's LVM report, beside smart.json in the state
// directory.
const LVMReportName = "lvm.json"

// lvmCheck is the next step in the lvm source's notes.
const lvmCheck = " Check \"journalctl -u " + SmartUnit + "\"."

func (a *App) lvmPath() string { return filepath.Join(a.stateDir(), LVMReportName) }

// lvmElsewhere gives the LVM report for a storage read that cannot see a
// physical volume's device node: the report, or the lvm source's note
// saying why there is none to use, or an error when it cannot be read. It
// starts the reader (unless the disk health path already did in this read)
// and waits a bounded time for a new report, as smartElsewhere does.
func (a *App) lvmElsewhere(ctx context.Context, run *readerRun) (*storage.LVMFile, string, error) {
	begun := a.now()
	if run.start {
		started, err := a.startReader(ctx, run)
		if err != nil {
			return nil, "LVM isn't shown: couldn't start " + SmartUnit + "." + lvmCheck, nil
		}
		begun = started
		a.smart.mu.Lock()
		if a.smart.lvmWaitingSince.IsZero() {
			a.smart.lvmWaitingSince = begun
		}
		a.smart.mu.Unlock()
	}

	f, err := a.readLVMFile()
	landed := func() bool { return err == nil && f != nil && !f.ReadAt.Before(begun) }
	if run.start && !run.healthLanded {
		a.awaitReport(ctx, landed, func() { f, err = a.readLVMFile() }, func() bool {
			f, err := a.readLVMFile()
			return err == nil && f != nil && !f.ReadAt.Before(begun)
		})
	}
	a.smart.mu.Lock()
	if err == nil && f != nil && !a.smart.lvmWaitingSince.IsZero() && !f.ReadAt.Before(a.smart.lvmWaitingSince) {
		a.smart.lvmWaitingSince = time.Time{}
	}
	since := a.smart.lvmWaitingSince
	a.smart.mu.Unlock()

	now := a.now()
	switch {
	case err != nil:
		return nil, "", fmt.Errorf("couldn't read the LVM report of %s: %s", SmartUnit, strings.TrimSuffix(a.Sys.Scrub(err.Error()), "."))
	case f == nil || now.Sub(f.ReadAt) >= smartStaleAfter:
		if !since.IsZero() && now.Sub(since) < a.readerGrace() {
			// Just started, and the first report takes a while.
			return nil, "Waiting for the first LVM report from " + SmartUnit + ".", nil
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
		return nil, "LVM isn't shown: " + SmartUnit + " " + when + "." + lvmCheck, nil
	}
	return f, "", nil
}

// readLVMFile reads the reader's LVM report: nil and no error when there is
// none.
func (a *App) readLVMFile() (*storage.LVMFile, error) {
	path := a.lvmPath()
	data, err := readStateFile(path, storage.MaxLVMFile)
	if data == nil || err != nil {
		return nil, err
	}
	f, err := storage.ParseLVMFile(data, a.now())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &f, nil
}

// readStateFile reads one of the reader's reports: nil and no error when
// there is none. The file must be a regular file of this process's user
// that group and others cannot write, of at most max bytes (one more is
// read, so a larger one fails its parse); it is opened without following a
// link.
func readStateFile(path string, max int) ([]byte, error) {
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
	data, err := io.ReadAll(io.LimitReader(fh, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if data == nil {
		data = []byte{}
	}
	return data, nil
}

// readSmartFile reads the reader's disk health report: nil and no error
// when there is none.
func (a *App) readSmartFile() (*storage.HealthFile, error) {
	path := a.smartPath()
	data, err := readStateFile(path, storage.MaxHealthFile)
	if data == nil || err != nil {
		return nil, err
	}
	f, err := storage.ParseHealthFile(data, a.now())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &f, nil
}

// watchLate watches, in the background, for a report that did not land
// within the storage read (check reads it afresh and says whether it has),
// and reads the storage again with it once it does (publishing a storage
// event when that changes the report). One watch at a time.
func (a *App) watchLate(check func() bool) {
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
			if check() {
				a.rereadStorage(false)
				return
			}
		}
	}()
}

// WriteDiskHealth is the disk health reader ("diskyard storage health", run
// by diskyard-smart.service): it lists the disks and reads each one's SMART
// health, then LVM, as a storage read does, on the same deadline, and
// replaces both reports (mode 0600) atomically: the LVM report first, so a
// new disk health report means the LVM report of the same run is there
// too. It returns the reports and where the disk health report went (the
// LVM report is beside it).
func (a *App) WriteDiskHealth(ctx context.Context) (storage.HealthFile, storage.LVMFile, string, error) {
	ctx, cancel := context.WithTimeout(ctx, storageDeadline)
	defer cancel()
	f, lf := storage.ReadHealth(ctx, a.Sys.Runner, a.readerCanOpen(), func() time.Time { return a.now() })
	var errs []error
	if err := writeReaderReport(a.lvmPath(), lf, storage.MaxLVMFile); err != nil {
		errs = append(errs, err)
	}
	if err := writeReaderReport(a.smartPath(), f, storage.MaxHealthFile); err != nil {
		errs = append(errs, err)
	}
	return f, lf, a.smartPath(), errors.Join(errs...)
}

// writeReaderReport replaces one of the reader's reports, mode 0600.
func writeReaderReport(path string, v any, max int) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data) > max {
		return fmt.Errorf("the report %s would be larger than %d KiB", path, max>>10)
	}
	if err := fileutil.WriteAtomic(path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("couldn't write %s: %w", path, err)
	}
	return nil
}

// readerCanOpen tries to open a physical volume read-only before LVM is
// read, so one the reader's sandbox does not let in is reported as such
// rather than as a missing physical volume. The fake host has no device
// nodes, so it tries nothing.
func (a *App) readerCanOpen() func(string) error {
	if a.smart.canOpen != nil {
		return a.smart.canOpen
	}
	if a.Sys.Root != "" {
		return nil
	}
	return func(path string) error {
		fh, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		return fh.Close()
	}
}
