package jobs

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// The commands after a backup have their time from the stop on, whenever it
// comes, and all the time they need without one.
func TestCleanupHasItsBudgetFromTheStopOn(t *testing.T) {
	for name, wait := range map[string]time.Duration{"stopped before": 0, "stopped meanwhile": time.Hour} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				run, stop := context.WithCancel(t.Context())
				if wait == 0 {
					stop()
				}
				ctx, done := cleanupContext(run)
				defer done()
				time.Sleep(wait)
				synctest.Wait()
				if ctx.Err() != nil {
					t.Fatal("ended before the stop")
				}
				stop()
				time.Sleep(cleanupBudget - time.Second)
				synctest.Wait()
				if ctx.Err() != nil {
					t.Fatal("ended before its time was up")
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if ctx.Err() == nil {
					t.Fatal("still running after its time was up")
				}
			})
		})
	}
}
