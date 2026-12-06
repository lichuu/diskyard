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
// Recheck asks, until ctx is done. Call it once, usually in its own goroutine.
func (c *Checker) Run(ctx context.Context) {
	for {
		c.checkAll(ctx)
		t := time.NewTimer(c.interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-c.recheck:
			t.Stop()
		}
	}
}

// Recheck asks Run to check again now. It is refused (false) within a minute
// of the last check starting, and is a no-op while one is already queued.
func (c *Checker) Recheck() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.lastStart.IsZero() && c.prober.now().Sub(c.lastStart) < c.minRecheck {
		return false
	}
	select {
	case c.recheck <- struct{}{}:
	default:
	}
	return true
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
	defer func() {
		c.mu.Lock()
		c.current.Checking = false
		c.mu.Unlock()
	}()
	for i, b := range c.backups {
		if ctx.Err() != nil {
			return
		}
		cctx, cancel := context.WithTimeout(ctx, c.timeout)
		s := c.prober.Check(cctx, b)
		cancel()
		if ctx.Err() != nil {
			// Stopped mid-check: keep the last real result rather than
			// reporting a failure diskyard caused itself.
			return
		}
		c.mu.Lock()
		c.current.Backups[i] = s
		c.mu.Unlock()
	}
}
