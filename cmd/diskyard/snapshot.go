package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"diskyard/internal/app"
	"diskyard/internal/snap"
	"diskyard/internal/system"
)

// --- snapshot and volume: datasets, subvolumes, limits and snapshots ---

const snapshotUsage = `usage: diskyard snapshot list SHARE [--json]   the share's snapshots, newest first
       diskyard snapshot take SHARE          take a snapshot now (diskyard-manual_<UTC time>)
       diskyard snapshot rm SHARE NAME       delete one of diskyard's snapshots
       diskyard snapshot history SHARE       the share's last 50 scheduled runs (--json)
       diskyard snapshot log SHARE           the end of the latest scheduled run's log
       diskyard snapshot run SHARE           take what the schedule says is due and prune
                                             (what diskyard-snapshot@SHARE.service runs)
       diskyard snapshot ls SHARE SNAPSHOT [PATH] [--json]
                                             list a folder of a snapshot (its top without PATH)
       diskyard snapshot restore SHARE SNAPSHOT PATH
                                             copy a file or folder out of the snapshot back into
                                             the share at the same place; never over anything
                                             (put -- before a PATH that starts with a dash)
       diskyard snapshot restore-run SHARE   what diskyard-restore@SHARE.service runs
       diskyard snapshot unschedule SHARE    turn off a schedule set on the page, also for a
                                             share that no longer exists`

const volumeUsage = `usage: diskyard volume list [--json] [--refresh]  every share's folder: kind, size, limit, snapshots
       diskyard volume limit SHARE SIZE|none        set or remove the limit of a share's dataset or
                                                    subvolume (SIZE: bytes, or 500G, 2T, 1.5TiB)
       diskyard volume options PATH [--json]        what a new folder at PATH could be made as
       diskyard volume do ID                        what diskyard-volume@ID.service runs`

// needRootVolume refuses a volume or snapshot command not run as root,
// except on the fake host: the state is root's, and the changes need
// CAP_SYS_ADMIN.
func needRootVolume(h hostFlags, what string) error {
	if h.dev == "" && geteuid() != 0 {
		return fmt.Errorf("diskyard %s must run as root (the snapshot state is root's, and datasets, subvolumes and snapshots are changed as root); run it with sudo", what)
	}
	return nil
}

func (c *cli) snapshot(args []string) error {
	if len(args) == 0 {
		return usagef("%s", snapshotUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.snapshotList(rest)
	case "take":
		return c.snapshotTake(rest)
	case "rm":
		return c.snapshotRemove(rest)
	case "history":
		return c.snapshotHistory(rest)
	case "log":
		return c.snapshotLog(rest)
	case "run":
		return c.snapshotRun(rest)
	case "ls":
		return c.snapshotLs(rest)
	case "restore":
		return c.snapshotRestore(rest)
	case "restore-run":
		return c.snapshotRestoreRun(rest)
	case "unschedule":
		return c.snapshotUnschedule(rest)
	}
	return usagef("unknown snapshot command %q\n%s", sub, snapshotUsage)
}

func (c *cli) volume(args []string) error {
	if len(args) == 0 {
		return usagef("%s", volumeUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.volumeList(rest)
	case "limit":
		return c.volumeLimit(rest)
	case "options":
		return c.volumeOptions(rest)
	case "do":
		return c.volumeDo(rest)
	}
	return usagef("unknown volume command %q\n%s", sub, volumeUsage)
}

// openRoot parses the flags with one NAME, checks root and opens the host.
func (c *cli) openRoot(cmd string, args []string, asJSON *bool, jsonHelp string) (*app.App, string, hostFlags, error) {
	var h hostFlags
	fs := c.newFlags(cmd, &h)
	if asJSON != nil {
		fs.BoolVar(asJSON, "json", false, jsonHelp)
	}
	name, err := parse(fs, args, true)
	if err != nil {
		return nil, "", h, err
	}
	if err := needRootVolume(h, cmd); err != nil {
		return nil, "", h, err
	}
	a, err := c.open(h)
	return a, name, h, err
}

func bytesText(p *int64) string {
	if p == nil {
		return "-"
	}
	return formatSize(*p)
}

// formatSize writes bytes in binary units with one decimal: 1.5 TiB.
func formatSize(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// parseSize reads a size: plain bytes, or a number with K, M, G, T or P
// (binary: 1K is 1024 bytes), optionally followed by B or iB.
func parseSize(s string) (int64, error) {
	t := strings.TrimSpace(s)
	t = strings.TrimSuffix(strings.TrimSuffix(t, "B"), "i")
	mult := float64(1)
	if t != "" {
		switch strings.ToUpper(t[len(t)-1:]) {
		case "K":
			mult = 1 << 10
		case "M":
			mult = 1 << 20
		case "G":
			mult = 1 << 30
		case "T":
			mult = 1 << 40
		case "P":
			mult = 1 << 50
		}
		if mult != 1 {
			t = t[:len(t)-1]
		}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
	if err != nil || !(f > 0) || math.IsInf(f, 0) || f*mult > float64(system.MaxLimitBytes) {
		return 0, fmt.Errorf("%q is not a size: give bytes, or a number with K, M, G, T or P, such as 500G or 1.5T", s)
	}
	return int64(f * mult), nil
}

// accessText says whether clients can see the snapshots, and where, or
// why they cannot.
func accessText(on bool, reason, where string) string {
	switch {
	case on:
		return "on. " + where
	case reason != "":
		return "off. " + reason
	}
	return "off"
}

func (c *cli) snapshotList(args []string) error {
	var asJSON bool
	a, name, _, err := c.openRoot("snapshot list", args, &asJSON, "print JSON, as GET /api/shares/NAME/snapshots returns it")
	if err != nil {
		return err
	}
	v, err := a.ShareSnapshots(context.Background(), name)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	vol := v.Volume
	if !vol.Snapshots.CanSnapshot {
		fmt.Fprintf(c.stdout, "%s cannot have snapshots: %s\n", v.Share, vol.Snapshots.Reason)
		return nil
	}
	what := "dataset " + vol.Dataset
	if vol.Kind == system.KindSubvolume {
		what = "Btrfs subvolume " + vol.Path
	}
	fmt.Fprintf(c.stdout, "%s: %s, %s used, limit %s\n", v.Share, what, bytesText(vol.UsedBytes), bytesText(vol.LimitBytes))
	if s := vol.Snapshots.Schedule; s != nil {
		fmt.Fprintf(c.stdout, "schedule: %s\n", s.Text)
	} else {
		fmt.Fprintln(c.stdout, "schedule: none (add the share to \"snapshots\" in the config)")
	}
	pv, nfs := vol.PreviousVersions, vol.NFSSnapshots
	fmt.Fprintf(c.stdout, "previous versions (SMB): %s\n", accessText(pv.Enabled && pv.CanEnable, pv.Reason, pv.Where))
	fmt.Fprintf(c.stdout, "browse snapshots (NFS): %s\n", accessText((nfs.Enabled || nfs.AlwaysVisible) && nfs.CanEnable, nfs.Reason, nfs.Where))
	fmt.Fprintln(c.stdout)
	if len(v.Snapshots) == 0 {
		fmt.Fprintln(c.stdout, "No snapshots yet.")
		return nil
	}
	rows := [][]string{{"NAME", "TAKEN", "ORIGIN", "KEPT AS", "USED"}}
	for _, s := range v.Snapshots {
		taken := "-"
		if s.Created != nil {
			taken = s.Created.Local().Format("2006-01-02 15:04")
		}
		kept := s.KeptAs
		switch {
		case s.Origin == app.OriginScheduled && kept == "":
			kept = "(next run removes it)"
		case kept == "":
			kept = "-"
		}
		rows = append(rows, []string{s.Name, taken, s.Origin, kept, bytesText(s.UsedBytes)})
	}
	return c.table(rows)
}

func (c *cli) snapshotTake(args []string) error {
	a, name, _, err := c.openRoot("snapshot take", args, nil, "")
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	res, err := a.CreateSnapshot(ctx, name)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Took %s of %s.\n", res.Snapshot, res.Share)
	return nil
}

// snapshotUnschedule turns off a share's schedule set on the page. A
// schedule in the config file is removed there instead.
func (c *cli) snapshotUnschedule(args []string) error {
	a, name, _, err := c.openRoot("snapshot unschedule", args, nil, "")
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if err := a.RemoveSnapshotSchedule(ctx, name); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Turned off the snapshot schedule of %s. Its snapshots stay.\n", name)
	return nil
}

func (c *cli) snapshotRemove(args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usagef("snapshot rm needs SHARE and NAME")
	}
	share := args[0]
	a, name, _, err := c.openRoot("snapshot rm", args[1:], nil, "")
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if err := a.DeleteSnapshot(ctx, share, name); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Deleted %s of %s.\n", name, share)
	return nil
}

func (c *cli) snapshotHistory(args []string) error {
	var asJSON bool
	a, name, _, err := c.openRoot("snapshot history", args, &asJSON, "print JSON: {runs} as GET /api/shares/NAME/snapshots/history")
	if err != nil {
		return err
	}
	runs, err := a.SnapshotHistory(context.Background(), name)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(map[string]any{"runs": runs})
	}
	if len(runs) == 0 {
		fmt.Fprintf(c.stdout, "No scheduled snapshot run for %s yet.\n", name)
		return nil
	}
	rows := [][]string{{"STARTED", "TRIGGER", "OUTCOME", "RESULT"}}
	for _, r := range runs {
		rows = append(rows, []string{r.Started.Local().Format("2006-01-02 15:04"), r.Trigger, r.Outcome, r.Result})
	}
	return c.table(rows)
}

func (c *cli) snapshotLog(args []string) error {
	a, name, _, err := c.openRoot("snapshot log", args, nil, "")
	if err != nil {
		return err
	}
	v, err := a.SnapshotLog(context.Background(), name)
	if err != nil {
		return err
	}
	if v.Text == "" {
		return fmt.Errorf("there is no snapshot run log for %s yet", v.Share)
	}
	if v.Truncated {
		fmt.Fprintln(c.stdout, "[earlier lines left out]")
	}
	fmt.Fprint(c.stdout, v.Text)
	return nil
}

// snapshotRun is what diskyard-snapshot@SHARE.service runs.
func (c *cli) snapshotRun(args []string) error {
	a, name, h, err := c.openRoot("snapshot run", args, nil, "")
	if err != nil {
		return err
	}
	if h.dev != "" {
		return usagef("snapshot run does not run on the fake host; serve --dev runs the schedule itself")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	t, err := a.SnapshotTask(ctx, name)
	if err != nil {
		return err
	}
	if os.Getenv("INVOCATION_ID") != "" {
		t.Unit = app.SnapshotUnit(name)
	}
	t.Out = c.stdout
	rec, err := t.Run(ctx)
	a.AuditSnapshotRun(ctx, t.Share, rec, err)
	if err != nil {
		return err
	}
	if rec.Outcome == snap.OutcomeFailed {
		return errors.New(strings.TrimSuffix(rec.Result, "."))
	}
	return nil
}

func (c *cli) volumeList(args []string) error {
	var h hostFlags
	var asJSON, refresh bool
	fs := c.newFlags("volume list", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/volumes returns it")
	fs.BoolVar(&refresh, "refresh", true, "look at every folder now")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	if err := needRootVolume(h, "volume list"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	v, err := a.Volumes(context.Background(), refresh)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if len(v.Volumes) == 0 {
		fmt.Fprintln(c.stdout, "No shares yet.")
		return nil
	}
	rows := [][]string{{"SHARE", "KIND", "WHERE", "USED", "LIMIT", "SNAPSHOTS", "SCHEDULE"}}
	var notes []string
	for _, x := range v.Volumes {
		where := x.Path
		if x.Dataset != "" && x.Kind == system.KindDataset {
			where = x.Dataset
		}
		snaps := "-"
		if x.Snapshots.CanSnapshot {
			snaps = strconv.Itoa(x.Snapshots.Count)
		}
		sched := "-"
		if s := x.Snapshots.Schedule; s != nil {
			sched = s.Text
		}
		rows = append(rows, []string{x.Share, x.Kind, where, bytesText(x.UsedBytes), bytesText(x.LimitBytes), snaps, sched})
		if x.Error != "" {
			notes = append(notes, x.Share+": "+x.Error)
		}
		if r := x.Snapshots.LastRun; r != nil && r.Outcome != snap.OutcomeOK && r.Outcome != snap.OutcomeRunning {
			notes = append(notes, x.Share+": "+r.Result)
		}
	}
	if err := c.table(rows); err != nil {
		return err
	}
	for _, n := range notes {
		fmt.Fprintln(c.stdout, n)
	}
	return nil
}

func (c *cli) volumeLimit(args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usagef("volume limit needs SHARE and SIZE (or none)")
	}
	share := args[0]
	a, size, _, err := c.openRoot("volume limit", args[1:], nil, "")
	if err != nil {
		return err
	}
	var limit *int64
	if size != "none" {
		n, err := parseSize(size)
		if err != nil {
			return usagef("%s", err)
		}
		limit = &n
	}
	ctx, stop := changeContext()
	defer stop()
	v, err := a.SetShareLimit(ctx, share, limit)
	if err != nil {
		return err
	}
	if v.LimitBytes == nil {
		fmt.Fprintf(c.stdout, "%s has no limit now.\n", v.Share)
	} else {
		fmt.Fprintf(c.stdout, "%s is limited to %s now (%s used).\n", v.Share, formatSize(*v.LimitBytes), bytesText(v.UsedBytes))
	}
	return nil
}

func (c *cli) volumeOptions(args []string) error {
	var asJSON bool
	a, path, _, err := c.openRoot("volume options", args, &asJSON, "print JSON, as GET /api/folders/options returns it")
	if err != nil {
		return err
	}
	v, err := a.FolderOptions(context.Background(), path)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	for _, o := range v.Options {
		switch {
		case !o.Available:
			fmt.Fprintf(c.stdout, "%-10s not available: %s\n", o.Kind, o.Reason)
		case o.Dataset != "":
			fmt.Fprintf(c.stdout, "%-10s available, as %s\n", o.Kind, o.Dataset)
		default:
			fmt.Fprintf(c.stdout, "%-10s available\n", o.Kind)
		}
		if o.Available && !o.CanLimit {
			fmt.Fprintf(c.stdout, "%-10s no limit: %s\n", "", o.LimitReason)
		}
	}
	return nil
}

// volumeDo is what diskyard-volume@ID.service runs.
func (c *cli) volumeDo(args []string) error {
	var h hostFlags
	fs := c.newFlags("volume do", &h)
	id, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if h.dev != "" {
		return usagef("volume do does not run on the fake host")
	}
	if err := needRootVolume(h, "volume do"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	return a.VolumeHelperRun(context.Background(), id)
}
