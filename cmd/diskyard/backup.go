package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"diskyard/internal/job"
	"diskyard/internal/system"
)

// --- backup: the backup jobs diskyard runs ---

const backupUsage = `usage: diskyard backup list [--json]
       diskyard backup plan NAME      print every step of a run and a verify, changing nothing
       diskyard backup run NAME       make a backup now (what diskyard-backup@NAME.service runs)
       diskyard backup verify NAME    check the repository now (diskyard-backup-verify@NAME.service)
       diskyard backup log NAME       print the end of the latest run's log (--verify: the verify's)
       diskyard backup test-ssh NAME  test each pull source's SSH connection as a run makes it (as root)
       diskyard backup ls NAME [SNAPSHOT [PATH]]
                                      a restic backup's snapshots, or one folder of one (--json)
       diskyard backup restore NAME SNAPSHOT PATH [--to FOLDER]
                                      get a file or folder back from a restic backup into a share, never over anything
       diskyard backup restore-run NAME
                                      what diskyard-backup-restore@NAME.service runs`

func (c *cli) backup(args []string) error {
	if len(args) == 0 {
		return usagef("%s", backupUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.backupList(rest)
	case "plan":
		return c.backupPlan(rest)
	case "run", "verify":
		return c.backupRun(sub, rest)
	case "log":
		return c.backupLog(rest)
	case "test-ssh":
		return c.backupTestSSH(rest)
	case "ls":
		return c.backupLs(rest)
	case "restore":
		return c.backupRestore(rest)
	case "restore-run":
		return c.backupRestoreRun(rest)
	}
	return usagef("unknown backup command %q\n%s", sub, backupUsage)
}

// needRoot refuses a backup command not run as root, except on the fake
// host: the config, the env files and the state are root's, and a run
// takes snapshots and mounts them.
func needRoot(h hostFlags, what string) error {
	if h.dev == "" && geteuid() != 0 {
		return fmt.Errorf("diskyard backup %s must run as root (the config, env files and job state are root's, and a run snapshots and mounts volumes); run it with sudo", what)
	}
	return nil
}

func (c *cli) backupList(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("backup list", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON: [{name, job}] with job as GET /api/backups shows it")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	if err := needRoot(h, "list"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	jobs := a.Jobs()
	if asJSON {
		return c.writeJSON(jobs)
	}
	if len(jobs) == 0 {
		fmt.Fprintln(c.stdout, `No backup has a job. Add a "job" to a restic entry of "backups" in the config for diskyard to run it.`)
		return nil
	}
	rows := [][]string{{"BACKUP", "SCHEDULE", "NEXT RUN", "LAST RUN", "STATE", "LAST VERIFY"}}
	for _, j := range jobs {
		v := j.Job
		next := "-"
		if v.NextRun != nil {
			next = v.NextRun.Local().Format("2006-01-02 15:04")
		}
		last, state, verify := "never", "-", "-"
		if r := v.LastRun; r != nil {
			last, state = r.Started.Local().Format("2006-01-02 15:04"), r.State
		}
		if v.Running {
			state = "running " + v.RunningKind + ": " + v.Step
		}
		if r := v.LastVerify; r != nil {
			verify = r.Started.Local().Format("2006-01-02") + " " + r.State
		} else if v.VerifySchedule == nil {
			verify = "not configured"
		}
		rows = append(rows, []string{j.Name, v.Schedule.Text, next, last, state, verify})
	}
	if err := c.table(rows); err != nil {
		return err
	}
	for _, j := range jobs {
		v := j.Job
		for _, msg := range []string{v.Error, v.StartError} {
			if msg != "" {
				fmt.Fprintf(c.stdout, "\n%s: %s", j.Name, msg)
			}
		}
		for _, r := range []*job.Record{v.LastRun, v.LastVerify} {
			if r != nil && r.Error != "" && r.State != job.StateRunning {
				fmt.Fprintf(c.stdout, "\n%s %s: %s", j.Name, r.Kind, r.Error)
			}
		}
	}
	fmt.Fprintln(c.stdout)
	return nil
}

func (c *cli) backupPlan(args []string) error {
	var h hostFlags
	fs := c.newFlags("backup plan", &h)
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := needRoot(h, "plan"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	j, err := a.Job(name)
	if err != nil {
		return err
	}
	fmt.Fprint(c.stdout, a.Sys.Scrub(j.Plan(time.Now())))
	return nil
}

func (c *cli) backupRun(sub string, args []string) error {
	var h hostFlags
	fs := c.newFlags("backup "+sub, &h)
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if h.dev != "" {
		return usagef("backup %s does not run on the fake host; use Run now in the web UI of serve --dev, which pretends a run", sub)
	}
	if err := needRoot(h, sub); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	j, err := a.Job(name)
	if err != nil {
		return err
	}
	if err := system.LowerPriority(); err != nil {
		fmt.Fprintf(c.stderr, "warning: could not lower this run's priority: %v\n", err)
	}
	j.Out = c.stdout
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var rec job.Record
	if sub == "verify" {
		rec, err = j.Verify(ctx)
	} else {
		rec, err = j.Run(ctx)
	}
	if rec.HeartbeatError != "" {
		fmt.Fprintf(c.stderr, "warning: %s\n", rec.HeartbeatError)
	}
	return err
}

func (c *cli) backupLog(args []string) error {
	var h hostFlags
	var verify bool
	fs := c.newFlags("backup log", &h)
	fs.BoolVar(&verify, "verify", false, "print the latest verify's log instead of the latest run's")
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := needRoot(h, "log"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	which := "run"
	if verify {
		which = "verify"
	}
	v, err := a.JobLog(name, which)
	if err != nil {
		return err
	}
	if v.Text == "" {
		return errors.New("there is no log yet: the job has not run on this host")
	}
	if v.Truncated {
		fmt.Fprintln(c.stdout, "[earlier lines left out; the whole log is in the job's directory]")
	}
	fmt.Fprint(c.stdout, v.Text)
	return nil
}
