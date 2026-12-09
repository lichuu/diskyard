package app

// Snapshot schedules set on the page, kept in settings.json's "snapshots"
// section in the config's own shape (system.SnapshotConfig) and checked by
// the config's own validation (system.ValidateSnapshots). A share whose
// schedule is in config.json keeps it as it stands; it cannot be changed or
// turned off from the page. Every other share's schedule comes from
// settings.json. See DESIGN.md, "Backups and snapshot schedules set on the
// page".

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"diskyard/internal/snap"
	"diskyard/internal/system"
)

const sectionSnapshots = "snapshots"

var snapshotSettings = settingsKind{
	demo:  "This demo keeps its sample schedules, so snapshot schedules cannot be changed here.",
	event: EventSnapshots,
}

func errScheduleInConfig(share string) error {
	return invalid("The snapshot schedule of %s is set in the config file, so it cannot be changed here. To set it here instead, remove the share's entry from the \"snapshots\" list in the config, restart diskyard, then set it on this page.", share)
}

// pageSnapshotsIn reads the page's "snapshots" section, checked as the
// config's list would be.
func (a *App) pageSnapshotsIn(d settingsDoc) ([]system.SnapshotConfig, error) {
	var list []system.SnapshotConfig
	ok, err := a.section(d, sectionSnapshots, &list)
	if err != nil || !ok {
		return nil, err
	}
	if err := system.ValidateSnapshots(list); err != nil {
		return nil, a.settingsError("is damaged", fmt.Errorf("%s: %w", a.SettingsPath(), err))
	}
	return list, nil
}

// snapshotsInForce is every schedule in force: the config's, then the
// page's for shares the config does not name (ignoring case). page holds
// the lower-case share names whose schedule is the page's. With a damaged
// settings.json the config's are still returned, with the error.
func (a *App) snapshotsInForce() (list []system.SnapshotConfig, page map[string]bool, err error) {
	list = append([]system.SnapshotConfig(nil), a.Sys.Cfg.Snapshots...)
	page = map[string]bool{}
	d, err := a.loadSettings()
	if err != nil {
		return list, page, err
	}
	mine, err := a.pageSnapshotsIn(d)
	if err != nil {
		return list, page, err
	}
	for _, e := range mine {
		if _, inConfig := a.Sys.Cfg.SnapshotEntry(e.Share); inConfig {
			continue
		}
		list = append(list, e)
		page[strings.ToLower(e.Share)] = true
	}
	return list, page, nil
}

// snapshotEntry finds the schedule in force of a share, ignoring case, and
// says where it is set.
func (a *App) snapshotEntry(share string) (system.SnapshotConfig, string, bool) {
	if e, ok := a.Sys.Cfg.SnapshotEntry(share); ok {
		return e, SourceConfig, true
	}
	list, page, _ := a.snapshotsInForce() // a damaged settings.json is reported by the alerts and the scheduler
	for _, e := range list {
		if page[strings.ToLower(e.Share)] && strings.EqualFold(e.Share, share) {
			return e, SourcePage, true
		}
	}
	return system.SnapshotConfig{}, "", false
}

// HasSnapshotSchedules reports whether any share has a schedule in force.
func (a *App) HasSnapshotSchedules() bool {
	list, _, _ := a.snapshotsInForce()
	return len(list) > 0
}

// SnapshotScheduleInput is a share's schedule as the page sends it: how
// many snapshots of each period to keep (0: not taken), and when the daily,
// weekly and monthly ones are taken.
type SnapshotScheduleInput struct {
	Keep       system.SnapshotKeep `json:"keep"`
	At         string              `json:"at"`
	Weekday    string              `json:"weekday"`
	DayOfMonth int                 `json:"dayOfMonth"`
}

// snapWords turns a config validation message into one for the page.
func snapWords(msg string) string {
	if i := strings.Index(msg, "): "); i >= 0 && strings.HasPrefix(msg, "config: snapshots entry") {
		msg = msg[i+3:]
	}
	msg = strings.TrimPrefix(msg, "config: ")
	for _, r := range [][2]string{{"keep.", "keep "}, {"day_of_month", "the day of the month"}, {"at must", "the time must"}} {
		msg = strings.ReplaceAll(msg, r[0], r[1])
	}
	return backupWords(msg, "")
}

// SetSnapshotSchedule turns on, or changes, a share's scheduled snapshots.
// The scheduler reads it at its next look (every 30 seconds). A schedule
// turned on waits for its first due time from now: one that was on before,
// and whose last run is long past, does not catch up the moment it is
// turned on again.
func (a *App) SetSnapshotSchedule(ctx context.Context, share string, in SnapshotScheduleInput) (VolumeView, error) {
	var name string
	err := a.settingsChangeOf(ctx, snapshotSettings, "snapshot.schedule.set", share, func() (string, error) {
		if _, ok := a.Sys.Cfg.SnapshotEntry(share); ok {
			return "", errScheduleInConfig(share)
		}
		sh, err := a.findShare(share)
		if err != nil {
			return "", err
		}
		name = sh.Name
		v, _ := a.volumeView(ctx, sh)
		if !v.Snapshots.CanSnapshot {
			why := v.Snapshots.Reason
			if why == "" {
				why = "its folder cannot have snapshots."
			}
			return "", invalid("Snapshots of %s cannot be scheduled: %s", sh.Name, why)
		}
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		page, err := a.pageSnapshotsIn(d)
		if err != nil {
			return "", err
		}
		e := system.SnapshotConfig{Share: sh.Name, Keep: in.Keep, At: strings.TrimSpace(in.At), Weekday: in.Weekday, DayOfMonth: in.DayOfMonth}
		at := -1
		for i, p := range page {
			if strings.EqualFold(p.Share, sh.Name) {
				at = i
			}
		}
		next := append([]system.SnapshotConfig(nil), page...)
		if at >= 0 {
			next[at] = e
		} else {
			next = append(next, e)
		}
		// The config's own rules, against every schedule in force.
		all := append([]system.SnapshotConfig(nil), a.Sys.Cfg.Snapshots...)
		for _, p := range next {
			if _, inConfig := a.Sys.Cfg.SnapshotEntry(p.Share); !inConfig {
				all = append(all, p)
			}
		}
		if err := system.ValidateSnapshots(all); err != nil {
			return "", invalid("%s", snapWords(err.Error()))
		}
		if at < 0 {
			// Wait for the first due time from now.
			dir := a.snapDir(sh.Name)
			st, rerr := snap.ReadScheduler(dir)
			if rerr != nil {
				st = snap.SchedulerState{}
			}
			st.Since = a.now().UTC()
			st.StartError = ""
			if err := snap.WriteScheduler(dir, st); err != nil {
				return "", &Error{Code: CodeInternal, Msg: "The schedule's state could not be saved: " + a.Sys.Scrub(err.Error())}
			}
		}
		if err := d.put(sectionSnapshots, next); err != nil {
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			return "", err
		}
		verb := "changed"
		if at < 0 {
			verb = "turned on"
		}
		return fmt.Sprintf("%s: %s, %s", sh.Name, verb, snap.Describe(e)), nil
	})
	if err != nil {
		return VolumeView{}, err
	}
	a.forgetVolumes()
	return a.ShareVolume(ctx, name)
}

// RemoveSnapshotSchedule turns a share's scheduled snapshots off. The
// snapshots already taken stay, as do those taken by hand; nothing is
// deleted. It works for a share that no longer exists too, by name.
func (a *App) RemoveSnapshotSchedule(ctx context.Context, share string) error {
	return a.settingsChangeOf(ctx, snapshotSettings, "snapshot.schedule.remove", share, func() (string, error) {
		return a.removeSchedule(share)
	})
}

// removeSchedule takes the share's schedule out of settings.json. Called
// with the change lock held.
func (a *App) removeSchedule(share string) (string, error) {
	if _, ok := a.Sys.Cfg.SnapshotEntry(share); ok {
		return "", errScheduleInConfig(share)
	}
	d, err := a.loadSettings()
	if err != nil {
		return "", err
	}
	page, err := a.pageSnapshotsIn(d)
	if err != nil {
		return "", err
	}
	var next []system.SnapshotConfig
	name := ""
	for _, p := range page {
		if strings.EqualFold(p.Share, share) {
			name = p.Share
			continue
		}
		next = append(next, p)
	}
	if name == "" {
		return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("Share %s has no snapshot schedule set on this page.", share)}
	}
	var section any = next
	if len(next) == 0 {
		section = nil
	}
	if err := d.put(sectionSnapshots, section); err != nil {
		return "", err
	}
	if err := a.saveSettings(d); err != nil {
		return "", err
	}
	a.forgetVolumes()
	return name + ": turned off", nil
}

// moveSchedule follows a renamed share with its schedule set on the page,
// so renaming a share does not turn its snapshots off. The run history
// stays under the old name; the schedule waits for its next time under the
// new one. A failure is logged and shows as "snapshot:OLD:missing".
func (a *App) moveSchedule(ctx context.Context, from, to string) {
	if from == to {
		return
	}
	_, page, err := a.snapshotsInForce()
	if err != nil || !page[strings.ToLower(from)] {
		return
	}
	err = a.settingsChangeOf(ctx, snapshotSettings, "snapshot.schedule.rename", from+" to "+to, func() (string, error) {
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		mine, err := a.pageSnapshotsIn(d)
		if err != nil {
			return "", err
		}
		for i := range mine {
			if strings.EqualFold(mine[i].Share, from) {
				mine[i].Share = to
			}
		}
		if err := system.ValidateSnapshots(mine); err != nil {
			return "", err
		}
		if err := d.put(sectionSnapshots, mine); err != nil {
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			return "", err
		}
		a.forgetVolumes()
		return from + ": now " + to, nil
	})
	if err != nil {
		a.logger().Printf("warning: the snapshot schedule of share %s did not follow its new name %s: %s", from, to, a.Sys.Scrub(err.Error()))
	}
}

// dropSchedule removes a deleted share's schedule set on the page, so a
// share made later with the same name does not inherit it. A failure is
// logged; the share is gone either way, and the schedule then shows as a
// problem ("snapshot:NAME:missing") until it is removed.
func (a *App) dropSchedule(ctx context.Context, share string) {
	list, page, err := a.snapshotsInForce()
	if err != nil || !page[strings.ToLower(share)] || len(list) == 0 {
		return
	}
	err = a.settingsChangeOf(ctx, snapshotSettings, "snapshot.schedule.remove", share, func() (string, error) {
		return a.removeSchedule(share)
	})
	var ae *Error
	if err != nil && !(errors.As(err, &ae) && ae.Code == CodeNotFound) {
		a.logger().Printf("warning: the snapshot schedule of the deleted share %s could not be removed: %s", share, a.Sys.Scrub(err.Error()))
	}
}
