package web

import "time"

// SetRecoveryClock makes readiness measure run age against now until the
// returned function restores the real clock.
func SetRecoveryClock(now func() time.Time) (restore func()) {
	prev := recoveryNow
	recoveryNow = now
	return func() { recoveryNow = prev }
}
