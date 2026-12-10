package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/repl"
)

// --- replicate: a share's snapshots sent to another pool or server ---

const replicateUsage = `usage: diskyard replicate list [--json]        every replication: where to, when, last run, how far behind
       diskyard replicate show SHARE [--json]  one replication, its problems and its last runs
       diskyard replicate run SHARE            start a run now (diskyard-replicate@SHARE.service);
                                               with --dev, the run goes on in this terminal
       diskyard replicate stop SHARE           stop the run going on; the next goes on from there
       diskyard replicate log SHARE            the end of the latest run's log
       diskyard replicate key                  diskyard's public SSH key, made if there is none
       diskyard replicate trust HOST [--port N] [--fingerprint SHA256:...]
                                               show a server's host keys; with --fingerprint,
                                               trust the one you checked on the server itself
       diskyard replicate remove SHARE         stop replicating a share set on the page; the
                                               copy is left as it is
       diskyard replicate run-unit SHARE       what diskyard-replicate@SHARE.service runs`

func (c *cli) replicate(args []string) error {
	if len(args) == 0 {
		return usagef("%s", replicateUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.replicateList(rest)
	case "show":
		return c.replicateShow(rest)
	case "run":
		return c.replicateRun(rest)
	case "stop":
		return c.replicateStop(rest)
	case "log":
		return c.replicateLog(rest)
	case "key":
		return c.replicateKey(rest)
	case "trust":
		return c.replicateTrust(rest)
	case "remove":
		return c.replicateRemove(rest)
	case "run-unit":
		return c.replicateRunUnit(rest)
	}
	return usagef("unknown replicate command %q\n%s", sub, replicateUsage)
}

// openReplicate parses the flags, with one NAME when wantName, checks root
// (the state and the key are root's) and opens the host.
func (c *cli) openReplicate(cmd string, args []string, wantName bool, more func(*flag.FlagSet)) (*app.App, string, hostFlags, error) {
	var h hostFlags
	fs := c.newFlags(cmd, &h)
	if more != nil {
		more(fs)
	}
	name, err := parse(fs, args, wantName)
	if err != nil {
		return nil, "", h, err
	}
	if h.dev == "" && geteuid() != 0 {
		return nil, "", h, fmt.Errorf("diskyard %s must run as root (the replication's state and SSH key are root's); run it with sudo", cmd)
	}
	a, err := c.open(h)
	return a, name, h, err
}

// behindText says how far a copy is behind.
func behindText(v app.ReplicationView) string {
	if v.BehindSeconds == nil {
		return "-"
	}
	d := time.Duration(*v.BehindSeconds) * time.Second
	switch {
	case d < time.Minute:
		return "up to date"
	case d < 2*time.Hour:
		return fmt.Sprintf("%d min", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d/time.Hour))
	}
	return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
}

func lastText(r *repl.Record) string {
	if r == nil {
		return "never"
	}
	return r.Started.Local().Format("2006-01-02 15:04") + " " + r.Outcome
}

func (c *cli) replicateList(args []string) error {
	var asJSON bool
	a, _, _, err := c.openReplicate("replicate list", args, false, func(fs *flag.FlagSet) {
		fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/replications returns it")
	})
	if err != nil {
		return err
	}
	v, err := a.Replications(context.Background())
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if v.SettingsError != "" {
		fmt.Fprintf(c.stderr, "warning: %s\n", v.SettingsError)
	}
	if len(v.Replications) == 0 {
		fmt.Fprintln(c.stdout, "No share is replicated.")
		return nil
	}
	rows := [][]string{{"SHARE", "COPY", "WHEN", "LAST RUN", "BEHIND"}}
	for _, r := range v.Replications {
		last := lastText(r.LastRun)
		if r.Running {
			last = "running"
		}
		rows = append(rows, []string{r.Share, r.TargetText, r.Schedule.Text, last, behindText(r)})
	}
	if err := c.table(rows); err != nil {
		return err
	}
	for _, r := range v.Replications {
		for _, p := range r.Problems {
			fmt.Fprintf(c.stdout, "problem: %s\n", p)
		}
	}
	return nil
}

func (c *cli) replicateShow(args []string) error {
	var asJSON bool
	a, name, _, err := c.openReplicate("replicate show", args, true, func(fs *flag.FlagSet) {
		fs.BoolVar(&asJSON, "json", false, "print JSON: the replication as GET /api/replications/SHARE, and its runs")
	})
	if err != nil {
		return err
	}
	ctx := context.Background()
	v, err := a.Replication(ctx, name)
	if err != nil {
		return err
	}
	runs, err := a.ReplicationHistory(ctx, name)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(map[string]any{"replication": v, "runs": runs})
	}
	out := c.stdout
	fmt.Fprintf(out, "Share:     %s (set %s)\n", v.Share, map[string]string{app.SourceConfig: "in the config file", app.SourcePage: "on the page"}[v.Source])
	fmt.Fprintf(out, "Copy:      %s\n", v.TargetText)
	fmt.Fprintf(out, "When:      %s\n", v.Schedule.Text)
	if v.NextRun != nil {
		fmt.Fprintf(out, "Next run:  %s\n", v.NextRun.Local().Format("2006-01-02 15:04"))
	}
	if v.LimitKiB > 0 {
		fmt.Fprintf(out, "Limit:     %d KiB a second\n", v.LimitKiB)
	}
	if v.Here != nil {
		fmt.Fprintf(out, "Here:      %s\n", v.Here.Name)
	}
	if v.There != nil {
		fmt.Fprintf(out, "On copy:   %s\n", v.There.Name)
	}
	fmt.Fprintf(out, "Behind:    %s\n", behindText(v))
	if v.Encrypted {
		fmt.Fprintln(out, "Encrypted: the share is encrypted and is sent raw; the copy cannot be opened without the share's key.")
	}
	if !v.Trusted {
		fmt.Fprintf(out, "Not trusted yet: run \"diskyard replicate trust %s\".\n", v.Target.Host)
	}
	if v.Reason != "" {
		fmt.Fprintf(out, "Cannot run: %s\n", v.Reason)
	}
	for _, p := range v.Problems {
		fmt.Fprintf(out, "problem: %s\n", p)
	}
	if len(runs) == 0 {
		fmt.Fprintln(out, "No run yet.")
		return nil
	}
	rows := [][]string{{"STARTED", "TRIGGER", "OUTCOME", "SENT", "RESULT"}}
	for _, r := range runs {
		rows = append(rows, []string{r.Started.Local().Format("2006-01-02 15:04"), r.Trigger, r.Outcome, formatSize(r.BytesSent), r.Result})
	}
	fmt.Fprintln(out)
	return c.table(rows)
}

func (c *cli) replicateRun(args []string) error {
	a, name, h, err := c.openReplicate("replicate run", args, true, nil)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if h.dev != "" {
		// No units on the fake host: the run goes on here, as the
		// demo's and serve --dev's do in their process.
		t, err := a.ReplicationTask(ctx, name)
		if err != nil {
			return err
		}
		return c.runReplication(ctx, a, t)
	}
	res, err := a.RunReplication(ctx, name)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Started %s. \"diskyard replicate show %s\" says how it goes.\n", res.Unit, res.Share)
	return nil
}

func (c *cli) runReplication(ctx context.Context, a *app.App, t *repl.Task) error {
	t.Out = c.stdout
	rec, err := t.Run(ctx)
	a.AuditReplicationRun(ctx, t.Share, rec, err)
	if err != nil {
		return err
	}
	if rec.Outcome == repl.OutcomeFailed {
		return errors.New(strings.TrimSuffix(rec.Result, "."))
	}
	return nil
}

func (c *cli) replicateStop(args []string) error {
	a, name, _, err := c.openReplicate("replicate stop", args, true, nil)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if err := a.StopReplication(ctx, name); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Stopping the replication of %s. What the copy received so far is kept; the next run goes on from there.\n", name)
	return nil
}

func (c *cli) replicateLog(args []string) error {
	a, name, _, err := c.openReplicate("replicate log", args, true, nil)
	if err != nil {
		return err
	}
	v, err := a.ReplicationLog(context.Background(), name)
	if err != nil {
		return err
	}
	if v.Text == "" {
		return fmt.Errorf("there is no replication log for %s yet", v.Share)
	}
	if v.Truncated {
		fmt.Fprintln(c.stdout, "[earlier lines left out]")
	}
	fmt.Fprint(c.stdout, v.Text)
	return nil
}

func (c *cli) replicateKey(args []string) error {
	a, _, _, err := c.openReplicate("replicate key", args, false, nil)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	k, err := a.ReplicationKey(ctx, true)
	if err != nil {
		return err
	}
	if k.Made {
		fmt.Fprintf(c.stderr, "Made diskyard's SSH key in %s.\n", a.ReplKeys().Dir)
	}
	fmt.Fprintln(c.stdout, k.PublicKey)
	return nil
}

func (c *cli) replicateTrust(args []string) error {
	var port int
	var fingerprint string
	a, host, _, err := c.openReplicate("replicate trust", args, true, func(fs *flag.FlagSet) {
		fs.IntVar(&port, "port", 22, "the server's SSH port")
		fs.StringVar(&fingerprint, "fingerprint", "", "the fingerprint of the host key to trust, as checked on the server")
	})
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	var v app.HostScanView
	if fingerprint == "" {
		v, err = a.ScanHost(ctx, host, port)
	} else {
		v, err = a.TrustHost(ctx, host, port, fingerprint)
	}
	if err != nil {
		return err
	}
	out := c.stdout
	fmt.Fprintf(out, "%s offers these host keys:\n", repl.Pattern(v.Host, v.Port))
	for _, k := range v.Keys {
		mark := ""
		if k.Trusted {
			mark = "  (trusted)"
		}
		fmt.Fprintf(out, "  %s %s%s\n", k.Type, k.Fingerprint, mark)
	}
	switch {
	case fingerprint != "":
		fmt.Fprintf(out, "Trusted %s.\n", fingerprint)
	case v.Changed:
		fmt.Fprintln(out, "None of them is the key diskyard trusts for this server: its key has changed. Find out why before you trust a new one.")
		fallthrough
	case !v.Trusted:
		fmt.Fprintf(out, "On the server itself, run: ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub\nIf it prints the same fingerprint, trust it with: diskyard replicate trust %s --port %d --fingerprint FINGERPRINT\n", v.Host, v.Port)
	default:
		fmt.Fprintln(out, "diskyard trusts this server.")
	}
	return nil
}

func (c *cli) replicateRemove(args []string) error {
	a, name, _, err := c.openReplicate("replicate remove", args, true, nil)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if err := a.RemoveReplication(ctx, name); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Share %s is no longer replicated. The copy is left as it is.\n", name)
	return nil
}

// replicateRunUnit is the run itself, as diskyard-replicate@SHARE.service
// runs it. SIGTERM (systemctl stop, the page's Stop) stops the transfer;
// what was received is kept, and the next run goes on from there.
func (c *cli) replicateRunUnit(args []string) error {
	a, name, h, err := c.openReplicate("replicate run-unit", args, true, nil)
	if err != nil {
		return err
	}
	if h.dev != "" {
		return usagef("replicate run-unit does not run on the fake host; use replicate run --dev")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	t, err := a.ReplicationTask(ctx, name)
	if err != nil {
		return err
	}
	if os.Getenv("INVOCATION_ID") != "" {
		t.Unit = app.ReplicationUnit(t.Share)
	}
	return c.runReplication(ctx, a, t)
}
