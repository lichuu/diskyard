// Package cronspec reads the cron expressions that jobs run on.
package cronspec

import (
	"fmt"
	"strings"

	"github.com/robfig/cron/v3"
)

// Parse reads a standard cron expression, with an optional time zone
// (TZ=Europe/Berlin 0 3 * * *) before it.
func Parse(spec string) (cron.Schedule, error) {
	// The library panics on a time zone with nothing after it.
	if strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ=") {
		if !strings.Contains(spec, " ") {
			return nil, fmt.Errorf("no schedule after the time zone: %s", spec)
		}
	}
	return cron.ParseStandard(spec)
}
