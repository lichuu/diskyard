package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"diskyard/internal/alert"
	"diskyard/internal/storage"
	"diskyard/internal/system"
)

// Alerts: gather the problems the other reports see, decide with
// alert.Evaluate what is new, and deliver it. Only "diskyard serve" runs the
// loop (RunAlerts); nothing in it changes the host or writes the audit log.

const (
	alertFirst = 60 * time.Second
	alertEvery = 5 * time.Minute
	// alertsFile sits beside the state file.
	alertsFile = "alerts.json"
)

// alertSources maps each source of problems to the key prefixes it owns, so
// a source that could not be read keeps its earlier problems.
var alertSources = map[string][]string{
	"storage": {"disk:", "pool:", "storage:"},
	"backups": {"backup:"},
	"jobs":    {"job:"},
	// Pool maintenance (maintenance.go).
	"maintenance": {"maintenance:"},
	// Cloud mirrors (mirrors.go).
	"mirrors": {"mirror:"},
	// Snapshot schedules (volumes.go).
	"snapshots": {"snapshot:"},
	// Folders from other servers (remotes.go).
	"remotes": {"remote:"},
	// Replications (replication.go).
	"replication": {"replication:"},
	"services":    {"service:"},
	"files":       {"files:", "samba:"},
}

// sourceOf names the source that owns key, "" for none.
func sourceOf(key string) string {
	for src, prefixes := range alertSources {
		for _, p := range prefixes {
			if strings.HasPrefix(key, p) {
				return src
			}
		}
	}
	return ""
}

// notifiersMade counts every Notifier this process built, so a test can show
// the demo never builds one.
var notifiersMade atomic.Int64

// NotifiersMade is how many alert Notifiers this process has built.
func NotifiersMade() int64 { return notifiersMade.Load() }

// newNotifier builds a Notifier for cfg, which has passed validation. A
// Notifier keeps nothing between sends, so one is built for every check from
// the destinations in force then: a change made on the page takes effect at
// the next check, and what the alert state knows is untouched.
func (a *App) newNotifier(cfg alert.Config) *alert.Notifier {
	notifiersMade.Add(1)
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "this server"
	}
	return alert.New(cfg, host)
}

// alertState is App's share of the alert loop.
type alertState struct {
	mu        sync.Mutex
	lastError string
	lastCycle time.Time
	running   bool
	// first and every are replaced by tests.
	first, every time.Duration
}

// AlertsPath is the alert state beside the state file.
func (a *App) AlertsPath() string {
	return filepath.Join(filepath.Dir(a.Sys.HostPath(a.Sys.Cfg.StateFile)), alertsFile)
}

// gathered is one look at every source.
type gathered struct {
	problems []alert.Problem
	// failed names the sources that could not be read, with why.
	failed map[string]string
	// pending names the sources not read yet (the first storage probe or
	// backup check after start), with a note; like failed they give no
	// problems, but nothing is wrong.
	pending map[string]string
}

// gatherProblems collects the problems of every source now. A source that
// could not be read is named in failed, and one not read yet in pending;
// neither gives problems, and the caller carries their earlier ones
// forward. With cached, storage comes only from the report the daemon
// already holds (GET /api/health, /metrics, the heartbeat): nothing is
// probed.
func (a *App) gatherProblems(ctx context.Context, cached bool) gathered {
	g := gathered{failed: map[string]string{}, pending: map[string]string{}}
	add := func(key, text string) { g.problems = append(g.problems, alert.Problem{Key: key, Text: text}) }

	// Storage: a backend that is present but could not be read means the
	// report may be missing problems that are still there.
	var v StorageView
	var err error
	if cached {
		rep, at, ok := a.health.storage.peek()
		if !ok {
			g.pending["storage"] = "Disks and pools have not been read yet since diskyard started; they are read in the background."
		}
		v = StorageView{Report: rep, CheckedAt: at}
	} else {
		v, err = a.Storage(ctx, false)
	}
	if err != nil {
		g.failed["storage"] = err.Error()
	} else if g.pending["storage"] == "" {
		for _, s := range v.Sources {
			if s.Available && s.Error != "" {
				g.failed["storage"] = s.Name + ": " + s.Error
				break
			}
		}
		for _, al := range v.Alerts {
			add(al.Key, al.Text)
		}
	}

	// Backups: only once every configured backup has been checked.
	if len(a.backupList()) > 0 {
		c := a.currentChecker()
		checked := c != nil
		if c != nil {
			r := c.Current()
			for _, b := range r.Backups {
				if b.CheckedAt == nil {
					checked = false
				}
			}
			if checked {
				clean := backupCleaner(a.Sys, r)
				for _, p := range r.Problems() {
					add(p.Key, clean(p.Message))
				}
			}
		}
		if !checked {
			g.pending["backups"] = "Not every backup has been checked yet since diskyard started."
		}
	}

	// Backup jobs: a failed last run or verify, or a run that could not
	// be started.
	if a.HasJobs() {
		jp, err := a.jobProblems()
		if err != nil {
			g.failed["jobs"] = a.Sys.Scrub(err.Error())
		}
		for _, p := range jp {
			add(p.Key, p.Message)
		}
	}

	// Cloud mirrors: a failed or refused last run, no good run for twice
	// the schedule's interval, a run that could not be started.
	if a.HasMirrors() {
		mp, err := a.mirrorProblems()
		if err != nil {
			g.failed["mirrors"] = a.Sys.Scrub(err.Error())
		}
		for _, p := range mp {
			add(p.Key, p.Message)
		}
	}

	// Pool maintenance: a failed, refused or erroring last run, a start
	// that failed, a scheduled operation whose pool is missing.
	var rep *storage.Report
	if g.pending["storage"] == "" && g.failed["storage"] == "" {
		rep = &v.Report
	}
	mp, merr := a.maintProblems(rep)
	if merr != nil {
		g.failed["maintenance"] = a.Sys.Scrub(merr.Error())
	}
	for _, p := range mp {
		add(p.Key, p.Message)
	}

	// Snapshot schedules: a share gone or not snapshottable, a failed run,
	// pruning refused, a start that failed, a time missed.
	sp, serr := a.snapshotProblems()
	if serr != nil {
		g.failed["snapshots"] = a.Sys.Scrub(serr.Error())
	}
	for _, p := range sp {
		add(p.Key, p.Message)
	}

	// Folders from other servers: down, not answering, or something else
	// mounted on them.
	fp, fpending, ferr := a.remoteProblems(ctx, cached)
	switch {
	case ferr != nil:
		g.failed["remotes"] = a.Sys.Scrub(ferr.Error())
	case fpending != "":
		g.pending["remotes"] = fpending
	}
	for _, p := range fp {
		add(p.Key, p.Message)
	}

	// Replications: a share gone, a failed run, a start that failed, a
	// copy more than twice its interval behind.
	rp, rerr := a.replicationProblems(ctx)
	if rerr != nil {
		g.failed["replication"] = a.Sys.Scrub(rerr.Error())
	}
	for _, p := range rp {
		add(p.Key, p.Message)
	}

	// File services and generated files.
	st, err := a.load()
	if err != nil {
		g.failed["services"] = err.Error()
		g.failed["files"] = err.Error()
		return g
	}
	status := a.Sys.Status(ctx, &st)
	smb, nfs := 0, 0
	for _, sh := range st.Shares {
		if sh.SMB.Enabled {
			smb++
		}
		if sh.NFS.Enabled {
			nfs++
		}
	}
	for _, svc := range []struct {
		key, name string
		s         system.ServiceStatus
		shares    int
		proto     string
		cli       string
	}{
		{"service:samba:stopped", "Samba", status.Samba, smb, "SMB", "smb"},
		{"service:nfs:stopped", "The NFS server", status.NFS, nfs, "NFS", "nfs"},
	} {
		if !svc.s.Installed || svc.shares == 0 {
			continue
		}
		if svc.s.Active == "active" {
			// Running now, but not at the next boot.
			if svc.s.Enabled == "disabled" {
				add(strings.TrimSuffix(svc.key, "stopped")+"disabled", fmt.Sprintf("%s is running but does not start at boot, so %d %s shared over %s will be unreachable after a restart; use Start on the status page (diskyard service start %s), or systemctl enable %s.",
					svc.name, svc.shares, plural(svc.shares, "share", "shares"), svc.proto, svc.cli, svc.s.Unit))
			}
			continue
		}
		if svc.s.Active == "unknown" {
			g.failed["services"] = "systemd could not say whether " + svc.name + " is running"
			continue
		}
		add(svc.key, fmt.Sprintf("%s is %s, so %d %s shared over %s cannot be reached; use Start on the status page (diskyard service start %s), or systemctl enable --now %s.",
			svc.name, svc.s.Active, svc.shares, plural(svc.shares, "share", "shares"), svc.proto, svc.cli, svc.s.Unit))
	}
	// A share a file a person wrote still defines (an import whose lines
	// were not removed yet).
	for _, d := range status.Duplicates {
		add("files:duplicate:"+d.Protocol+":"+d.Share, fmt.Sprintf("Share %s is still defined in %s (lines %s, %s) as well as by diskyard; remove those lines, then choose I have removed them in the web console, or run diskyard apply.",
			d.Share, d.File, d.Lines, d.What))
	}
	// What exportfs refuses in an exports file a person wrote.
	for _, p := range status.ExportsProblems {
		add(p.Key(), p.Message)
	}
	if !status.InSync {
		add("files:drift", "The generated Samba or NFS files differ from the stored shares ("+strings.Join(status.Drift, ", ")+"); run \"diskyard apply\" to write them again.")
	}
	switch {
	case status.IncludeError != "":
		g.failed["files"] = a.Sys.Scrub(status.IncludeError)
	case smb > 0 && !status.IncludePresent:
		add("samba:include-missing", fmt.Sprintf("%s does not include %s, so Samba ignores every share; run \"diskyard setup\".", a.Sys.Cfg.SambaMain, a.Sys.Cfg.SambaInclude))
	}
	return g
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// carryForward adds, for every source that could not be read or has not
// been read yet, the problems prev remembers from it, so a failed read never
// resolves an alert.
func carryForward(g gathered, prev alert.State) []alert.Problem {
	out := append([]alert.Problem(nil), g.problems...)
	have := map[string]bool{}
	for _, p := range out {
		have[p.Key] = true
	}
	keys := make([]string, 0, len(prev.Problems))
	for k := range prev.Problems {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if have[k] {
			continue
		}
		if src := sourceOf(k); g.failed[src] != "" || g.pending[src] != "" {
			out = append(out, alert.Problem{Key: k, Text: prev.Problems[k].Text})
			have[k] = true
		}
	}
	return out
}

// RunAlerts checks for problems 60 seconds after it starts and then every 5
// minutes until ctx is done, and delivers what is new to the configured
// destinations and to every browser with notifications on. Only "diskyard
// serve" calls it. It runs without an alerts block too, for the browsers,
// keeping alerts.json; it does nothing only when there is no alerts block,
// notifications are off and nothing may be sent anywhere (the demo). The
// destinations are read at every check, from the config's block or the
// page's settings, so one set on the page needs no restart.
func (a *App) RunAlerts(ctx context.Context) {
	if a.Sys.Cfg.Alerts == nil && a.PushOff && a.NoOutbound {
		return
	}
	h := &a.alerts
	h.mu.Lock()
	if h.running {
		h.mu.Unlock()
		return
	}
	h.running = true
	first, every := h.first, h.every
	h.mu.Unlock()
	if first <= 0 {
		first = alertFirst
	}
	if every <= 0 {
		every = alertEvery
	}
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.alertCycle(ctx)
		t.Reset(every)
	}
}

// alertCycle is one look at every source, one evaluation and one delivery.
// The state is saved every time, delivered or not. Without a destination in
// force nothing is queued, and only the browsers are told. The browsers are
// told beside the other destinations, never in their way: a push that fails
// is recorded on its subscription and is not retried. When the page's
// settings cannot be read the check is skipped, so nothing is evaluated
// that could not be delivered.
func (a *App) alertCycle(ctx context.Context) {
	log := a.logger()
	path := a.AlertsPath()
	fail := func(msg string) {
		log.Printf("alerts: %s", msg)
		a.alerts.mu.Lock()
		a.alerts.lastError = msg
		a.alerts.lastCycle = a.now().UTC()
		a.alerts.mu.Unlock()
	}
	cfg, _, err := a.alertsInForce()
	if err != nil {
		fail(err.Error())
		return
	}
	var n *alert.Notifier
	if cfg != nil {
		n = a.newNotifier(*cfg)
	}
	prev, err := alert.Load(path)
	if err != nil {
		fail(a.Sys.Scrub(err.Error()))
		return
	}
	g := a.gatherProblems(ctx, false)
	srcs := make([]string, 0, len(g.failed))
	for s := range g.failed {
		srcs = append(srcs, s)
	}
	for s := range g.pending {
		srcs = append(srcs, s)
	}
	sort.Strings(srcs)
	for _, s := range srcs {
		why := g.failed[s]
		if why == "" {
			why = "not checked yet"
		}
		log.Printf("alerts: %s could not be read (%s); its earlier problems are kept as they were", s, why)
	}
	opts := a.alertOptions()
	problems := carryForward(g, prev)
	next, events := alert.Evaluate(prev, problems, a.now().UTC(), opts)
	counts := map[alert.Kind]int{}
	for _, e := range events {
		counts[e.Kind]++
	}
	var pushed sync.WaitGroup
	if len(events) > 0 && a.pushCount() > 0 {
		pushed.Add(1)
		go func() {
			defer pushed.Done()
			a.sendPush(ctx, pushMessage(hostName(), events), "")
		}()
	}
	var ferr error
	if n != nil {
		ferr = n.Flush(ctx, &next, events)
	} else {
		next.Outbox = []alert.Queued{} // no destination is owed anything
	}
	pushed.Wait()
	if alertsChanged(prev, next) {
		a.publishAlerts(len(problems))
	}
	if err := alert.Save(path, next); err != nil {
		fail("could not save the alert state: " + a.Sys.Scrub(err.Error()))
		return
	}
	msg := ""
	if ferr != nil {
		msg = "could not deliver every alert: " + ferr.Error()
		log.Printf("alerts: %s", msg)
	}
	if len(events) > 0 {
		log.Printf("alerts: %d raised, %d reminders, %d resolved", counts[alert.Raised], counts[alert.Reminder], counts[alert.Resolved])
	}
	a.alerts.mu.Lock()
	a.alerts.lastError = msg
	a.alerts.lastCycle = a.now().UTC()
	a.alerts.mu.Unlock()
}

// alertsChanged reports whether an evaluation changed what GET /api/alerts
// shows of the problems: which are tracked, or which have been announced.
func alertsChanged(prev, next alert.State) bool {
	if len(prev.Problems) != len(next.Problems) {
		return true
	}
	for k, e := range next.Problems {
		p, ok := prev.Problems[k]
		if !ok || p.Raised != e.Raised || p.Text != e.Text {
			return true
		}
	}
	return false
}

// publishAlerts publishes EventAlerts with the number of problems in the
// last health answer, or seen, when there has been no health answer yet.
// It reads only what is held: no source is looked at again.
func (a *App) publishAlerts(seen int) {
	if v, _, ok := a.monitor.snap.peek(); ok {
		seen = len(v.Problems)
	}
	a.Publish(EventAlerts, map[string]int{"count": seen})
}

// AlertsView is what GET /api/alerts returns. It never holds a webhook URL
// or a password.
type AlertsView struct {
	// Configured is whether alerts go anywhere: the config has an alerts
	// block, or the page has set at least one destination.
	Configured bool `json:"configured"`
	// Source says where the destinations are set: "config" (the config
	// file, read-only on the page), "page" (settings.json), or "" for
	// nowhere.
	Source       string             `json:"source"`
	Destinations []AlertDestination `json:"destinations"`
	// Current is every problem the alerts track now. With no alerts block
	// and no browser subscribed it is what the sources report at this
	// moment, with no since.
	Current []CurrentAlert `json:"current"`
	// Pending counts alerts waiting to be delivered to some destination.
	Pending int `json:"pending"`
	// LastError is why the last check or delivery failed; "" when it did
	// not, or when this process does not run the alert loop.
	LastError string `json:"lastError"`
	// LastCheck is when this process last ran the alert loop; null if never.
	LastCheck *time.Time `json:"lastCheck"`
	// PushSubscriptions counts the browsers with notifications on: alerts
	// go to them as well as to Destinations, with or without an alerts
	// block.
	PushSubscriptions int `json:"pushSubscriptions"`
}

// AlertDestination is one place alerts go.
type AlertDestination struct {
	Name string `json:"name"`
	// Kind is the webhook format (ntfy, discord, slack, json, gotify, pushover,
	// telegram or apprise) or "email".
	Kind string `json:"kind"`
	// To lists the addresses, for email.
	To []string `json:"to,omitempty"`
}

// CurrentAlert is one tracked problem.
type CurrentAlert struct {
	Key  string `json:"key"`
	Text string `json:"text"`
	// Since is when it was first seen; null when not tracked.
	Since *time.Time `json:"since"`
	// Announced is whether it has been sent (raised) yet.
	Announced bool `json:"announced"`
}

// Alerts describes the alert setup and the problems open now.
func (a *App) Alerts(ctx context.Context) (AlertsView, error) {
	v := AlertsView{Destinations: []AlertDestination{}, Current: []CurrentAlert{}, PushSubscriptions: a.pushCount()}
	// The page's settings could not be read: say so below, and show what
	// the alert state holds.
	cfg, source, serr := a.alertsInForce()
	// Nothing is sent anywhere: list what the sources report now. A browser
	// with notifications on is sent alerts like a destination, so the
	// tracked state is shown for it, alerts block or not.
	if cfg == nil && v.PushSubscriptions == 0 && serr == nil {
		for _, p := range a.gatherProblems(ctx, false).problems {
			v.Current = append(v.Current, CurrentAlert{Key: p.Key, Text: alert.CleanText(p.Text, p.Key)})
		}
		return v, nil
	}
	if cfg != nil {
		v.Configured, v.Source = true, source
		for _, w := range cfg.Webhooks {
			v.Destinations = append(v.Destinations, AlertDestination{Name: w.Name, Kind: w.Format})
		}
		if e := cfg.Email; e != nil {
			v.Destinations = append(v.Destinations, AlertDestination{Name: "email", Kind: "email", To: append([]string{}, e.To...)})
		}
	}
	a.alerts.mu.Lock()
	v.LastError = a.alerts.lastError
	if !a.alerts.lastCycle.IsZero() {
		t := a.alerts.lastCycle
		v.LastCheck = &t
	}
	a.alerts.mu.Unlock()
	if serr != nil {
		v.LastError = serr.Error()
	}
	st, err := alert.Load(a.AlertsPath())
	if err != nil {
		v.LastError = a.Sys.Scrub(err.Error())
		return v, nil
	}
	keys := make([]string, 0, len(st.Problems))
	for k := range st.Problems {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		e := st.Problems[k]
		since := e.FirstSeen
		v.Current = append(v.Current, CurrentAlert{Key: k, Text: e.Text, Since: &since, Announced: e.Raised})
	}
	v.Pending = len(st.Outbox)
	return v, nil
}

// TestAlerts sends one test message to every destination and every
// browser with notifications on, and reports per destination (a browser is
// "push:<id>", with its label). It is logged as alerts.test; it changes
// nothing on the host, so it does not take the change lock (a send may take
// a minute).
func (a *App) TestAlerts(ctx context.Context) ([]alert.Result, error) {
	browsers := a.pushCount()
	cfg, _, err := a.alertsInForce()
	if err == nil && cfg == nil && browsers == 0 {
		err = invalid("Alerts are not configured. Add a destination on the Alerts page, or turn on notifications in the app, to send them.")
	}
	if err != nil {
		if lerr := a.record(ctx, "alerts.test", "", outcome(err), nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
		return nil, err
	}
	results := []alert.Result{}
	var wg sync.WaitGroup
	var pushed []PushResult
	if browsers > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := alert.Event{Kind: alert.TestKind, Key: "diskyard:test", Text: alert.TestText(hostName()), At: a.now()}
			pushed = a.sendPush(ctx, pushMessage(hostName(), []alert.Event{ev}), "")
		}()
	}
	if cfg != nil {
		results = append(results, a.newNotifier(*cfg).Test(ctx)...)
	}
	wg.Wait()
	for _, p := range pushed {
		results = append(results, alert.Result{Destination: "push:" + p.ID, Label: p.Label, OK: p.OK, Error: p.Error})
	}
	result := "ok"
	var failed []string
	for _, r := range results {
		if !r.OK {
			result = "failed"
			failed = append(failed, r.Destination)
		}
	}
	if lerr := a.record(ctx, "alerts.test", strings.Join(failed, ", "), result, nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
	return results, nil
}
