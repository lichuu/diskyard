package backup

import (
	"context"
	"sync"
	"time"
)

const (
	checkInterval = 30 * time.Minute
	// minRecheck is how soon after a check starts another may be asked for.
	minRecheck = time.Minute
)

// Checker checks every configured backup in the background, one at a time,
// so a page load never waits on a repository. Safe for concurrent use.
type Checker struct {
	backups []Config
	prober  *Prober

	// Set by NewChecker; tests shorten them.
	interval   time.Duration
	minRecheck time.Duration
	timeout    time.Duration

	recheck chan struct{}
	// runMu keeps CheckOnce from running two checks at once.
	runMu sync.Mutex

	mu        sync.Mutex
	current   Report
	lastStart time.Time // zero until the first check starts
	// full asks Run for a check of every backup; one names the backups
	// asked for alone (RecheckOne). Both are taken when Run wakes.
	full bool
	one  map[string]bool

	// OnChange, when set (before Run), is called after a backup's result is
	// stored, with its name, and when a check of several starts or ends,
	// with "". It must not block.
	OnChange func(name string)
}

func (c *Checker) changed(name string) {
	if c.OnChange != nil {
		c.OnChange(name)
	}
}

// NewChecker validates backups (filling in defaults) and returns a Checker
// that reports every backup as not checked yet until Run gets to it.
func NewChecker(backups []Config, p *Prober) (*Checker, error) {
	list := append([]Config(nil), backups...)
	if err := Validate(list); err != nil {
		return nil, err
	}
	c := &Checker{
		backups: list, prober: p,
		interval: checkInterval, minRecheck: minRecheck, timeout: checkTimeout,
		recheck: make(chan struct{}, 1),
	}
	c.current.Backups = make([]Status, len(list))
	for i, b := range list {
		c.current.Backups[i] = Status{
			Name: b.Name, Kind: b.Kind, Repository: b.Repository, MaxAgeHours: b.MaxAgeHours,
			State: StateUnknown, Summary: "Not checked yet.",
		}
	}
	return c, nil
}

// Run checks every backup now and then every 30 minutes, or sooner when
// Recheck asks, until ctx is done. A Recheck within a minute of the last full
// check starting is not dropped: that check runs once the minute is up. A
// RecheckOne checks only the backups it names, at once, and leaves the
// timer as it was. Call it once, usually in its own goroutine.
func (c *Checker) Run(ctx context.Context) {
	for {
		c.checkAll(ctx)
		t := time.NewTimer(c.interval)
	wait:
		for {
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
				break wait
			case <-c.recheck:
				full, names := c.takeAsked()
				if full {
					t.Stop()
					wait := c.untilRecheck()
					if wait <= 0 {
						break wait
					}
					// Too soon after the last full check: run it when the
					// minute is up, rather than forget it was asked for.
					t = time.NewTimer(wait)
				}
				c.checkNames(ctx, names)
			}
		}
	}
}

// untilRecheck is how long until a full check may start again: zero or less
// when it may start now.
func (c *Checker) untilRecheck() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastStart.IsZero() {
		return 0
	}
	return c.minRecheck - c.prober.now().Sub(c.lastStart)
}

// Recheck asks Run to check every backup again. It reports true when the
// check starts now, and false when the last full check started under a
// minute ago: the check then starts once the minute is up (a backup job's
// new snapshot is never left unseen until the 30-minute check).
func (c *Checker) Recheck() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	soon := !c.lastStart.IsZero() && c.prober.now().Sub(c.lastStart) < c.minRecheck
	c.full = true
	c.wake()
	return !soon
}

// RecheckOne asks Run to check the backup called name again now, and only
// that one: a backup job's run or verify has just finished, so its
// repository has changed. It is not limited like Recheck, since a run
// finishing is rare and checks a single repository. It reports false for a
// name that is not configured.
func (c *Checker) RecheckOne(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	found := false
	for _, b := range c.backups {
		if b.Name == name {
			found = true
		}
	}
	if !found {
		return false
	}
	if c.one == nil {
		c.one = map[string]bool{}
	}
	c.one[name] = true
	c.wake()
	return true
}

// wake makes sure Run wakes up once. Called with mu held.
func (c *Checker) wake() {
	select {
	case c.recheck <- struct{}{}:
	default:
	}
}

// takeAsked returns and clears what was asked for since Run last woke.
func (c *Checker) takeAsked() (full bool, names map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	full, names = c.full, c.one
	c.full, c.one = false, nil
	return full, names
}

// checkNames checks the backups named, in config order, marking the report
// as checking meanwhile.
func (c *Checker) checkNames(ctx context.Context, names map[string]bool) {
	if len(names) == 0 {
		return
	}
	c.mu.Lock()
	c.current.Checking = true
	c.mu.Unlock()
	c.changed("")
	defer func() {
		c.mu.Lock()
		c.current.Checking = false
		c.mu.Unlock()
		c.changed("")
	}()
	for i, b := range c.backups {
		if !names[b.Name] {
			continue
		}
		if !c.checkOne(ctx, i, b) {
			return
		}
	}
}

// CheckOnce checks every backup now and returns when done, for a process
// that does not Run the Checker (the command line, the MCP server). Like
// Recheck it is skipped (false) within a minute of the last check starting,
// so the results of that check stand. Do not use it alongside Run.
func (c *Checker) CheckOnce(ctx context.Context) bool {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	c.mu.Lock()
	recent := !c.lastStart.IsZero() && c.prober.now().Sub(c.lastStart) < c.minRecheck
	c.mu.Unlock()
	if recent {
		return false
	}
	c.checkAll(ctx)
	return true
}

// Current returns the latest results at once. The Report is a copy the
// caller may keep.
func (c *Checker) Current() Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := Report{Checking: c.current.Checking, Backups: make([]Status, len(c.current.Backups))}
	for i, s := range c.current.Backups {
		if s.LastSnapshot != nil {
			snap := *s.LastSnapshot
			snap.Paths = append([]string{}, snap.Paths...)
			if snap.SizeBytes != nil {
				n := *snap.SizeBytes
				snap.SizeBytes = &n
			}
			s.LastSnapshot = &snap
		}
		if s.CheckedAt != nil {
			t := *s.CheckedAt
			s.CheckedAt = &t
		}
		r.Backups[i] = s
	}
	return r
}

func (c *Checker) checkAll(ctx context.Context) {
	c.mu.Lock()
	c.lastStart = c.prober.now()
	c.current.Checking = true
	c.mu.Unlock()
	c.changed("")
	defer func() {
		c.mu.Lock()
		c.current.Checking = false
		c.mu.Unlock()
		c.changed("")
	}()
	for i, b := range c.backups {
		if !c.checkOne(ctx, i, b) {
			return
		}
	}
}

// checkOne checks backup i and stores the result; false when ctx ended.
func (c *Checker) checkOne(ctx context.Context, i int, b Config) bool {
	if ctx.Err() != nil {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, c.timeout)
	s := c.prober.Check(cctx, b)
	cancel()
	if ctx.Err() != nil {
		// Stopped mid-check: keep the last real result rather than
		// reporting a failure diskyard caused itself.
		return false
	}
	c.mu.Lock()
	c.current.Backups[i] = s
	c.mu.Unlock()
	c.changed(b.Name)
	return true
}
