//go:build linux

package driver

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// After a scrub or a repair, SnapRAID is asked what is left. A status that
// failed says nothing about errors, so it is no "0 errors".
func TestSnapRAIDResultNeedsAStatusThatWorked(t *testing.T) {
	step := domain.StorageStep{Op: "result", Program: "snapraid"}
	for name, c := range map[string]struct{ script, wantErr, wantLog string }{
		"no errors":    {`echo "No error detected."`, "", "Result: 0 errors in the array\n"},
		"errors":       {`echo "DANGER! In the array there are 3 errors!"; exit 1`, "SnapRAID reports 3 errors: run Fix", "Result: 3 errors in the array\n"},
		"cannot start": {`echo "Error locking /var/snapraid.content.lock" >&2; exit 1`, "cannot tell whether errors are left: snapraid status: Error locking", ""},
		"silent":       {`exit 3`, "cannot tell whether errors are left: snapraid status: exit status 3", ""},
		"killed":       {`kill -9 $$`, "cannot tell whether errors are left: snapraid status: ", ""},
	} {
		t.Run(name, func(t *testing.T) {
			fakeTool(t, "snapraid", c.script)
			var log bytes.Buffer
			err := storageResult(context.Background(), step, &log)
			if (err == nil) != (c.wantErr == "") || err != nil && !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("err = %v, want %q", err, c.wantErr)
			}
			if log.String() != c.wantLog {
				t.Errorf("log = %q, want %q", log.String(), c.wantLog)
			}
		})
	}
}
