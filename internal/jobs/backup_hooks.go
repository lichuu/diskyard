package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// A restic backup's commands before and after, and its LVM snapshot
// sources, run in V1's order (domain/backup_hooks.go):
//
//	cleanup of what a crashed run left, commands before, snapshots,
//	source guard, backup and retention, commands after, cleanup.
//
// Both run as root, so only an admin may set or change them; whoever may
// run jobs can still edit the rest of such a job, which keeps them as they
// are.

// cleanupBudget bounds the commands after and the cleanup once a run is
// stopped, as in V1.
const cleanupBudget = 3 * time.Minute

// rootSpecFields returns the parts of a restic backup spec that run as root.
func rootSpecFields(kind string, spec json.RawMessage) (before, after [][]string, lvm []domain.LVMSnapshotSource) {
	if kind != "backup.restic" || len(spec) == 0 {
		return nil, nil, nil
	}
	var s backupSpec
	if json.Unmarshal(spec, &s) != nil {
		return nil, nil, nil
	}
	return s.Before, s.After, s.LVMSnapshots
}

// AdminOnlyError is a change only an admin may make.
type AdminOnlyError struct{ Msg string }

func (e *AdminOnlyError) Error() string { return e.Msg }

// IsAdminOnly reports an AdminOnlyError.
func IsAdminOnly(err error) bool {
	var a *AdminOnlyError
	return errors.As(err, &a)
}

// CheckRootFields refuses a job change by someone who is not an admin when
// it sets, changes or removes commands run before or after a backup, or
// LVM snapshot sources. cur is the stored spec (nil for a new job).
func CheckRootFields(kind string, cur, next json.RawMessage, admin bool) error {
	if admin {
		return nil
	}
	cb, ca, cl := rootSpecFields(kind, cur)
	nb, na, nl := rootSpecFields(kind, next)
	if !sameHooks(cb, nb) || !sameHooks(ca, na) {
		return &AdminOnlyError{Msg: "only an admin can set or change the commands run before and after a backup: they run as root"}
	}
	if !reflect.DeepEqual(normLVM(cl), normLVM(nl)) {
		return &AdminOnlyError{Msg: "only an admin can set or change LVM snapshot sources: they are taken and mounted as root"}
	}
	return nil
}

// CheckOutsideSources refuses a change by someone who is not an admin that
// has a backup read more than shares: folders outside the share folders, or
// Diskyard's own settings, which hold its secrets. Nor may they point a
// backup that reads such a source, or an LVM volume, at another repository,
// where they could open it. cur is the stored spec (nil for a new job).
//
// A backup.watch job's paths read nothing, but they tell Protection a share
// is backed up, so they follow the same rule as a backup's folders: anyone
// who may create a backup of a share may say an outside tool backs it up.
func CheckOutsideSources(ctx context.Context, st *store.Store, kind string, cur, next json.RawMessage, admin bool) error {
	if admin || kind != "backup.restic" && kind != "backup.watch" {
		return nil
	}
	cfg, err := st.GetConfig(ctx)
	if err != nil {
		return err
	}
	read := func(raw json.RawMessage) (s backupSpec, outside []string) {
		if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
			return s, nil
		}
		for _, p := range s.Paths {
			inside := false
			for _, r := range cfg.ShareRoots {
				inside = inside || domain.PathWithin(filepath.Clean(r), p)
			}
			if !inside {
				outside = append(outside, p)
			}
		}
		return s, outside
	}
	was, wasOutside := read(cur)
	now, nowOutside := read(next)
	for _, p := range nowOutside {
		if !slices.Contains(wasOutside, p) {
			if kind == "backup.watch" {
				return &AdminOnlyError{Msg: fmt.Sprintf("only an admin can mark %s as backed up: it is outside the share folders", p)}
			}
			return &AdminOnlyError{Msg: fmt.Sprintf("only an admin can back up %s: it is outside the share folders", p)}
		}
	}
	if kind == "backup.watch" {
		return nil
	}
	if now.Settings && !was.Settings {
		return &AdminOnlyError{Msg: "only an admin can back up Diskyard's settings: they hold its secrets"}
	}
	private := now.Settings || len(nowOutside) > 0 || len(now.LVMSnapshots) > 0
	if private && was.Repo != "" && strings.TrimSpace(was.Repo) != strings.TrimSpace(now.Repo) {
		return &AdminOnlyError{Msg: "only an admin can change the repository of a backup that reads more than shares"}
	}
	return nil
}

func sameHooks(a, b [][]string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

func normLVM(l []domain.LVMSnapshotSource) []domain.LVMSnapshotSource {
	if len(l) == 0 {
		return nil
	}
	return l
}

// cleanupContext is the context for the commands after and the cleanup. A stop
// does not end it, before or during them: what was stopped must be started
// again and the snapshots removed. They have cleanupBudget from the stop on.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	unwatch := context.AfterFunc(ctx, func() {
		select {
		case <-time.After(cleanupBudget):
			cancel()
		case <-cctx.Done():
		}
	})
	return cctx, func() {
		unwatch()
		cancel()
	}
}

// runBackupSteps runs backup between the commands before and after and the
// LVM snapshots. backup gets the snapshots' mount folders.
func (d *backupDriver) runBackupSteps(ctx context.Context, jobID string, s backupSpec, logOut io.Writer, backup func(context.Context, []string) (string, error)) (string, error) {
	if logOut == nil {
		logOut = io.Discard
	}
	lvm := s.LVMSnapshots
	if len(lvm) > 0 {
		_, _ = fmt.Fprintln(logOut, "== Cleaning up what an earlier run may have left")
		if err := d.host.ReleaseLVMSnapshots(ctx, jobID, lvm, logOut); err != nil {
			return "", fmt.Errorf("couldn't clean up after an earlier run: %w. Nothing was backed up", err)
		}
	}
	name := jobID
	if d.store != nil {
		if j, err := d.store.GetJob(ctx, jobID); err == nil && j.Name != "" {
			name = j.Name
		}
	}
	var runErr error
	if len(s.Before) > 0 {
		_, _ = fmt.Fprintln(logOut, "== Commands before the backup")
		if err := d.host.RunBackupHooks(ctx, domain.BackupHooksRequest{JobID: jobID, JobName: name, Commands: s.Before}, logOut); err != nil {
			runErr = fmt.Errorf("a command before the backup failed: %w. Nothing was backed up", err)
		}
	}
	var dirs []string
	if runErr == nil && len(lvm) > 0 {
		_, _ = fmt.Fprintln(logOut, "== LVM snapshots")
		var err error
		if dirs, err = d.host.MountLVMSnapshots(ctx, jobID, lvm, logOut); err != nil {
			runErr = fmt.Errorf("couldn't snapshot and mount an LVM volume: %w. Nothing was backed up", err)
		}
	}
	sum := ""
	if runErr == nil {
		sum, runErr = backup(ctx, dirs)
	}
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	if len(s.After) > 0 {
		_, _ = fmt.Fprintln(logOut, "== Commands after the backup")
		if err := d.host.RunBackupHooks(cctx, domain.BackupHooksRequest{JobID: jobID, JobName: name, Commands: s.After}, logOut); err != nil {
			if runErr != nil {
				runErr = fmt.Errorf("%w. The commands after the backup also failed: %v", runErr, err)
			} else {
				runErr = fmt.Errorf("a command after the backup failed: %w", err)
			}
		}
	}
	if len(lvm) > 0 {
		_, _ = fmt.Fprintln(logOut, "== Removing the LVM snapshots")
		if err := d.host.ReleaseLVMSnapshots(cctx, jobID, lvm, logOut); err != nil {
			msg := fmt.Errorf("couldn't remove the LVM snapshots: %v. Remove them by hand, or the next run will try again", err)
			if runErr != nil {
				runErr = fmt.Errorf("%w. Also %v", runErr, msg)
			} else {
				runErr = msg
			}
		}
	}
	if runErr != nil {
		return "", runErr
	}
	return sum, nil
}
