package web

import (
	"context"
	"sync"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

const (
	// storageFreshFor is how long a storage report is handed out as it is.
	storageFreshFor = 45 * time.Second
	// storageStaleFor is how long an older report is still handed out while
	// a new one is fetched behind it.
	storageStaleFor = 10 * time.Minute
)

// storageCachingHost remembers the last storage report. Reading every
// disk's health and every pool's state takes seconds, and the overview, the
// protection summary, the alerts and the metrics all ask for it; none of
// them should make a page wait. Plans and operations are made by the agent
// from its own fresh look, never from this copy.
type storageCachingHost struct {
	driver.Host
	lifetime context.Context

	mu         sync.Mutex
	rep        domain.StorageReport
	at         time.Time
	gen        uint64
	refreshing bool
	now        func() time.Time
}

// CacheStorageReports wraps host so its storage report is remembered, and
// forgotten whenever events says storage changed.
func CacheStorageReports(lifetime context.Context, host driver.Host, events *EventBroker) driver.Host {
	c := &storageCachingHost{Host: host, lifetime: lifetime, now: time.Now}
	if events != nil {
		events.onPublish(func(topic string) {
			if topic == "storage" {
				c.forget()
			}
		})
	}
	return c
}

func (c *storageCachingHost) forget() {
	c.mu.Lock()
	c.at = time.Time{}
	c.gen++
	c.mu.Unlock()
}

func (c *storageCachingHost) InspectStorage(ctx context.Context) (domain.StorageReport, error) {
	c.mu.Lock()
	age := c.now().Sub(c.at)
	if !c.at.IsZero() && age < storageStaleFor {
		rep := c.rep
		if age >= storageFreshFor && !c.refreshing {
			c.refreshing = true
			go c.refresh(c.gen)
		}
		c.mu.Unlock()
		return rep, nil
	}
	gen := c.gen
	c.mu.Unlock()

	rep, err := c.Host.InspectStorage(ctx)
	if err == nil {
		c.keep(rep, gen)
	}
	return rep, err
}

func (c *storageCachingHost) refresh(gen uint64) {
	ctx, cancel := context.WithTimeout(c.lifetime, 2*time.Minute)
	defer cancel()
	rep, err := c.Host.InspectStorage(ctx)
	c.mu.Lock()
	c.refreshing = false
	c.mu.Unlock()
	if err == nil {
		c.keep(rep, gen)
	}
}

// keep stores a report unless storage changed while it was being read.
func (c *storageCachingHost) keep(rep domain.StorageReport, gen uint64) {
	c.mu.Lock()
	if c.gen == gen {
		c.rep, c.at = rep, c.now()
	}
	c.mu.Unlock()
}
