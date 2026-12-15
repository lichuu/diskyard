package jobs

import (
	"testing"
	"time"
)

// SetStorageBusyRetry makes storage jobs look again after d while their
// storage is busy, for the rest of the test.
func SetStorageBusyRetry(t *testing.T, d time.Duration) {
	old := storageBusyRetry
	storageBusyRetry = d
	t.Cleanup(func() { storageBusyRetry = old })
}
