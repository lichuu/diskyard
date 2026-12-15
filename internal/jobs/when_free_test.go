package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// A job that loses the race for storage that just came free (to another
// waiter or to an operation started by hand) is refused busy again, and goes
// back to waiting instead of failing. Each try plans afresh, and only the
// output of the try that ran reaches the log.
func TestWhenFreeTriesAgainWhileBusy(t *testing.T) {
	SetStorageBusyRetry(t, time.Millisecond)
	tries := 0
	var log strings.Builder
	err := whenFree(context.Background(), &log, func(out io.Writer) error {
		tries++
		_, _ = fmt.Fprintf(out, "plan %d\n", tries)
		if tries < 3 {
			return domain.StorageBusy(fmt.Sprintf("pool tank is busy (try %d)", tries))
		}
		return nil
	})
	if err != nil || tries != 3 {
		t.Fatalf("err %v after %d tries", err, tries)
	}
	if want := "Waiting until it is free: pool tank is busy (try 1)\nplan 3\n"; log.String() != want {
		t.Errorf("log = %q, want %q", log.String(), want)
	}

	tries = 0
	refused := errors.New("no imported ZFS pool tank")
	if err := whenFree(context.Background(), io.Discard, func(io.Writer) error { tries++; return refused }); err != refused || tries != 1 {
		t.Errorf("another refusal: %v after %d tries", err, tries)
	}
}
