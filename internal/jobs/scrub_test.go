package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// scrubHost reports a scrub the way the Linux driver does: the log says what
// the scrub found, and the run fails when it found errors.
type scrubHost struct {
	*driver.MockHost
	result string
	err    error
}

func (h scrubHost) ExecuteStoragePlan(_ context.Context, _ domain.ExecutePlanRequest, logOut io.Writer) error {
	_, _ = fmt.Fprintf(logOut, "→ Wait for the scrub to finish\nResult: %s\n", h.result)
	return h.err
}

func TestScrubJobRecordsWhatTheScrubFound(t *testing.T) {
	d := &scrubDriver{locks: &storageLocks{}, host: scrubHost{MockHost: driver.NewMock(), result: "scrub repaired 0B with 0 errors"}}
	var log strings.Builder
	sum, err := d.Run(context.Background(), "j", []byte(`{"kind":"zfs","pool":"tank"}`), &log)
	if err != nil || sum != "Scrubbed zfs pool tank: scrub repaired 0B with 0 errors" {
		t.Fatalf("summary %q, err %v", sum, err)
	}
	if !strings.Contains(log.String(), "Wait for the scrub to finish") {
		t.Errorf("log = %q", log.String())
	}

	d = &scrubDriver{locks: &storageLocks{}, host: scrubHost{MockHost: driver.NewMock(), result: "scrub repaired 0B with 3 errors", err: errors.New("scrub found 3 errors it could not repair")}}
	if _, err := d.Run(context.Background(), "j", []byte(`{"kind":"zfs","pool":"tank"}`), io.Discard); err == nil || !strings.Contains(err.Error(), "3 errors") {
		t.Fatalf("a scrub that found errors must fail the job: %v", err)
	}
}
