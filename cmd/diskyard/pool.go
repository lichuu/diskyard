package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"diskyard/internal/app"
	"diskyard/internal/maint"
	"diskyard/internal/system"
)

// --- pool: pool maintenance (scrubs, checks, syncs) ---

const poolUsage = `usage: diskyard pool list [--json]
       diskyard pool scrub NAME      scrub a ZFS pool or SnapRAID now, in this terminal
       diskyard pool check NAME      check an md array now (counts mismatches; never repairs)
       diskyard pool sync NAME       sync SnapRAID now (--force: sync anyway past the diff limits)
       diskyard pool stop NAME       stop what diskyard-maintenance@ runs on the pool
       diskyard pool history NAME    the pool's last 50 runs (--json)
       diskyard pool log NAME        the end of the latest run's log (--operation scrub|check|sync)
       diskyard pool run KIND-OPERATION-POOL
                                     what diskyard-maintenance@KIND-OPERATION-POOL.service runs`

func (c *cli) pool(args []string) error {
	if len(args) == 0 {
		return usagef("%s", poolUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.poolList(rest)
	case system.OpScrub, system.OpCheck, system.OpSync:
		return c.poolRun(sub, rest)
	case "run":
		return c.poolUnit(rest)
	case "stop":
		return c.poolStop(rest)
	case "history":
		return c.poolHistory(rest)
	case "log":
		return c.poolLog(rest)
	}
	return usagef("unknown pool command %q\n%s", sub, poolUsage)
}

// needRootPool refuses a pool command not run as root, except on the fake
// host: the state is root's, and the operations need /dev/zfs and sysfs.
func needRootPool(h hostFlags, what string) error {
	if h.dev == "" && geteuid() != 0 {
		return fmt.Errorf("diskyard pool %s must run as root (the maintenance state is root's, and scrubs and checks need the pool devices); run it with sudo", what)
	}
	return nil
}

func (c *cli) poolList(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("pool list", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON: the pools as GET /api/storage shows them, with operations, running and lastRun")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	if err := needRootPool(h, "list"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	v, err := a.Storage(context.Background(), false)
	if err != nil {
		return err
	}
	var pools []app.PoolView
	for _, p := range v.Pools {
		if len(p.Operations) > 0 {
			pools = append(pools, p)
		}
	}
	if asJSON {
		if pools == nil {
			pools = []app.PoolView{}
		}
		return c.writeJSON(pools)
	}
	if len(pools) == 0 {
		fmt.Fprintln(c.stdout, "diskyard found no ZFS pool, md array with redundancy or SnapRAID to maintain.")
		return nil
	}
	rows := [][]string{{"POOL", "KIND", "OPERATION", "SCHEDULE", "NEXT RUN", "LAST RUN", "OUTCOME"}}
	var notes []string
	for _, p := range pools {
		for _, o := range p.Operations {
			sched, next, last, out := "-", "-", "never", "-"
			if o.Schedule != nil {
				sched = o.Schedule.Text
			}
			if o.NextRun != nil {
				next = o.NextRun.Local().Format("2006-01-02 15:04")
			}
			if r := o.LastRun; r != nil {
				last, out = r.Started.Local().Format("2006-01-02 15:04"), r.Outcome
			}
			if p.Running != nil && p.Running.Operation == o.Name {
				out = "running: " + p.Running.Step
				if p.Running.Percent != nil {
					out += fmt.Sprintf(" %.0f%%", *p.Running.Percent)
				}
			}
			rows = append(rows, []string{p.Name, p.Kind, o.Name, sched, next, last, out})
			if r := o.LastRun; r != nil && r.Outcome != maint.OutcomeRunning && r.Outcome != maint.OutcomeOK {
				notes = append(notes, fmt.Sprintf("%s %s: %s", p.Name, o.Name, r.Result))
			}
			if o.StartError != "" {
				notes = append(notes, fmt.Sprintf("%s %s: %s", p.Name, o.Name, o.StartError))
			}
		}
		if p.MaintenanceError != "" {
			notes = append(notes, p.Name+": "+p.MaintenanceError)
		}
	}
	if err := c.table(rows); err != nil {
		return err
	}
	for _, n := range notes {
		fmt.Fprintf(c.stdout, "\n%s", n)
	}
	if len(notes) > 0 {
		fmt.Fprintln(c.stdout)
	}
	return nil
}

// poolRun runs an operation in this terminal; Ctrl-C stops it the way
// systemctl stop does. It is audited with the invoker.
func (c *cli) poolRun(op string, args []string) error {
	var h hostFlags
	var force bool
	fs := c.newFlags("pool "+op, &h)
	if op == system.OpSync {
		fs.BoolVar(&force, "force", false, "sync anyway: pass the limits on files removed and updated (never the warning that a disk's files are all missing)")
	}
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if h.dev != "" {
		return usagef("pool %s does not run on the fake host; use the button in the web UI of serve --dev, which pretends a run", op)
	}
	if err := needRootPool(h, op); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	t, err := a.PoolTask(ctx, "", name, op)
	if err != nil {
		return err
	}
	t.By, t.Force = app.ActorFrom(ctx).Name, force
	if force && !(t.Kind == system.PoolSnapRAID && op == system.OpSync) {
		return usagef("--force applies only to a SnapRAID sync")
	}
	a.AuditPoolRun(ctx, t.Name, op, force, nil)
	return c.runTask(ctx, t)
}

// poolUnit is what diskyard-maintenance@.service runs.
func (c *cli) poolUnit(args []string) error {
	var h hostFlags
	fs := c.newFlags("pool run", &h)
	inst, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if h.dev != "" {
		return usagef("pool run does not run on the fake host")
	}
	if err := needRootPool(h, "run"); err != nil {
		return err
	}
	kind, op, name, err := system.ParseMaintInstance(inst)
	if err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	t, err := a.PoolTask(ctx, kind, name, op)
	if err != nil {
		return err
	}
	if os.Getenv("INVOCATION_ID") != "" {
		t.Unit = app.MaintUnit(kind, op, name)
	}
	return c.runTask(ctx, t)
}

func (c *cli) runTask(ctx context.Context, t *maint.Task) error {
	if err := system.LowerPriority(); err != nil {
		fmt.Fprintf(c.stderr, "warning: could not lower this run's priority: %v\n", err)
	}
	t.Out = c.stdout
	rec, err := t.Run(ctx)
	if err != nil {
		return err
	}
	if rec.Outcome != maint.OutcomeOK {
		return errors.New(strings.TrimSuffix(rec.Result, "."))
	}
	return nil
}

func (c *cli) poolStop(args []string) error {
	var h hostFlags
	fs := c.newFlags("pool stop", &h)
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := needRootPool(h, "stop"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	res, err := a.StopPoolOperation(ctx, name)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Asked the %s of %s to stop; diskyard pool history %s shows when it has.\n", res.Operation, res.Pool, res.Pool)
	return nil
}

func (c *cli) poolHistory(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("pool history", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON: {runs} as GET /api/storage/pools/NAME/history")
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := needRootPool(h, "history"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	runs, err := a.PoolHistory(context.Background(), name)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(map[string]any{"runs": runs})
	}
	if len(runs) == 0 {
		fmt.Fprintf(c.stdout, "diskyard has not run anything on %s yet.\n", name)
		return nil
	}
	rows := [][]string{{"STARTED", "OPERATION", "TRIGGER", "DURATION", "OUTCOME", "RESULT"}}
	for _, r := range runs {
		trig := r.Trigger
		if r.By != "" {
			trig += " (" + r.By + ")"
		}
		rows = append(rows, []string{r.Started.Local().Format("2006-01-02 15:04"), r.Operation, trig,
			fmt.Sprintf("%ds", r.DurationSeconds), r.Outcome, r.Result})
	}
	return c.table(rows)
}

func (c *cli) poolLog(args []string) error {
	var h hostFlags
	var op string
	fs := c.newFlags("pool log", &h)
	fs.StringVar(&op, "operation", "", "scrub, check or sync; default the one that ran last")
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := needRootPool(h, "log"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	v, err := a.PoolLog(context.Background(), name, op)
	if err != nil {
		return err
	}
	if v.Text == "" {
		return fmt.Errorf("there is no %s log for %s yet", v.Operation, v.Pool)
	}
	if v.Truncated {
		fmt.Fprintln(c.stdout, "[earlier lines left out; the whole log is in the pool's maintenance directory]")
	}
	fmt.Fprint(c.stdout, v.Text)
	return nil
}
