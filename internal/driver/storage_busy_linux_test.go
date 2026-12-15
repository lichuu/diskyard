package driver

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// A refusal because other work holds the storage is marked busy, so a
// scheduled job can wait for it; the message stays as it was.
func TestBusyStorageRefusalsAreMarkedBusy(t *testing.T) {
	t.Parallel()
	k := &fakeKernel{release: make(chan struct{})}
	defer close(k.release)
	s := newStorageOperations(k.hooks(), "", 5*time.Millisecond)
	req, plan := checkPlan("md100")
	if _, err := startOp(t, s, req, plan); err != nil {
		t.Fatal(err)
	}
	_, err := startOp(t, s, req, plan)
	if !errors.Is(err, domain.ErrStorageBusy) || err.Error() == "" {
		t.Fatalf("a second operation on the same pool: %v", err)
	}
	if errors.Is(errors.New("no imported ZFS pool tank"), domain.ErrStorageBusy) {
		t.Fatal("a plain error must not be busy")
	}
}

// An operation whose first step is refused because SnapRAID is in use did
// nothing, so it ends busy. One refused later on has done work, and its
// failure stands.
func TestOperationRefusedAtItsFirstStepEndsBusy(t *testing.T) {
	t.Parallel()
	refuseAt := func(n int) error {
		i := 0
		s := newStorageOperations(opHooks{run: func(context.Context, opRef, domain.StorageStep, io.Writer) error {
			i++
			if i == n {
				return errSnapRAIDInUse
			}
			return nil
		}}, "", 5*time.Millisecond)
		req := domain.StorageOpRequest{Action: "sync_array", Kind: "snapraid", Pool: "snapraid"}
		op, err := startOp(t, s, req, domain.StoragePlan{Steps: []domain.StorageStep{{Description: "one"}, {Description: "two"}}})
		if err != nil {
			t.Fatal(err)
		}
		err = waitStorageOp(context.Background(), s, op.ID, io.Discard)
		// Only an operation that did work stays in the history.
		if kept := len(s.list()); kept != min(n-1, 1) {
			t.Errorf("refused at step %d: %d operations in the history", n, kept)
		}
		return err
	}
	if err := refuseAt(1); !errors.Is(err, domain.ErrStorageBusy) || err.Error() != errSnapRAIDInUse.Error() {
		t.Errorf("refused at the first step: %v", err)
	}
	if err := refuseAt(2); err == nil || errors.Is(err, domain.ErrStorageBusy) {
		t.Errorf("refused after a step ran: %v", err)
	}
}

// snapraid diff refusing because another snapraid command holds the lock is
// busy, not a failed safety check.
func TestSyncGuardSeesSnapRAIDInUse(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	data := filepath.Join(base, "disk1")
	_ = os.MkdirAll(data, 0o755)
	_ = os.WriteFile(filepath.Join(data, "f"), []byte("x"), 0o644)
	conf := filepath.Join(base, "snapraid.conf")
	_ = os.WriteFile(conf, []byte("parity "+filepath.Join(base, "snapraid.parity")+"\ndata d1 "+data+"\n"), 0o644)
	err := runSnapRAIDSyncGuard(context.Background(), conf, 100, func(string) (bool, error) { return true, nil },
		func(context.Context) (string, string, int, error) {
			return "", "Error creating the lock file '/var/snapraid/snapraid.content.lock'. SnapRAID is already in use!\n", 1, nil
		}, io.Discard)
	if !errors.Is(err, domain.ErrStorageBusy) {
		t.Fatalf("diff refused by the lock: %v", err)
	}
}
