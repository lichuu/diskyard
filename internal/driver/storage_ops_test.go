package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"diskyard/internal/domain"
)

// fakeKernel stands in for work the kernel goes on doing by itself: an
// await step ends when release is closed.
type fakeKernel struct {
	mu      sync.Mutex
	release chan struct{}
	ran     []string
}

func (k *fakeKernel) hooks() opHooks {
	return opHooks{
		run: func(ctx context.Context, _ opRef, step domain.StorageStep, log io.Writer) error {
			k.mu.Lock()
			k.ran = append(k.ran, step.Description)
			k.mu.Unlock()
			_, _ = fmt.Fprintf(log, "→ %s\n", step.Description)
			if step.Op != "await" {
				return nil
			}
			select {
			case <-k.release:
				_, _ = fmt.Fprintln(log, "Result: check found 0 mismatched sectors")
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		stop: func(_ opRef, step domain.StorageStep, log io.Writer) {
			_, _ = fmt.Fprintf(log, "Stopped: $ %s\n", strings.Join(step.Cancel, " "))
		},
		progress: func(context.Context, opRef, domain.StorageStep, string) *domain.Progress {
			return &domain.Progress{Percent: pct(40)}
		},
		resumable: func(step domain.StorageStep) bool { return step.Op == "await" },
		devName:   filepath.Base,
	}
}

func checkPlan(pool string) (domain.StorageOpRequest, domain.StoragePlan) {
	req := domain.StorageOpRequest{Action: "scrub_pool", Kind: "mdadm", Pool: pool}
	stop := []string{"mdadm", "--action=idle", "/dev/" + pool}
	return req, domain.StoragePlan{Action: req.Action, Kind: req.Kind, Pool: pool, Summary: "Scrub mdadm pool " + pool, Steps: []domain.StorageStep{
		{Description: "Start an array check", Program: "mdadm", Args: []string{"--action=check", "/dev/" + pool}, Cancel: stop},
		{Description: "Wait for the check to finish", Op: "await", Program: "mdadm", Args: []string{"check"}, Text: pool, Cancel: stop},
		{Description: "Grow the filesystem", Program: "resize2fs", Args: []string{"/dev/" + pool}},
	}}
}

func startOp(t *testing.T, s *storageOperations, req domain.StorageOpRequest, plan domain.StoragePlan) (domain.StorageOperation, error) {
	t.Helper()
	plan.Action, plan.Kind, plan.Pool = req.Action, req.Kind, req.Pool
	return s.start(func() (domain.StorageOpRequest, error) { return req, nil },
		func() (domain.StoragePlan, domain.StorageOpRequest, error) { return plan, req, nil })
}

func waitStatus(t *testing.T, s *storageOperations, id, want string) domain.StorageOperation {
	t.Helper()
	for i := 0; i < 400; i++ {
		op, err := s.get(id)
		if err != nil {
			t.Fatal(err)
		}
		if op.Status == want {
			// The record is saved after the status changes in memory: let that
			// finish, or the save races the removal of the test's folder.
			if want != "running" {
				s.mu.Lock()
				o := s.find(id)
				s.mu.Unlock()
				if o != nil {
					select {
					case <-o.done:
					case <-time.After(time.Second):
					}
				}
			}
			return op
		}
		time.Sleep(5 * time.Millisecond)
	}
	op, _ := s.get(id)
	t.Fatalf("operation never became %s: %+v", want, op)
	return op
}

func TestStorageOperationsRefuseASecondOperationOnTheSamePoolOrDisk(t *testing.T) {
	t.Parallel()
	k := &fakeKernel{release: make(chan struct{})}
	s := newStorageOperations(k.hooks(), "", 5*time.Millisecond)
	req, plan := checkPlan("md100")
	op, err := startOp(t, s, req, plan)
	if err != nil || op.Status != "running" {
		t.Fatalf("start: %+v %v", op, err)
	}
	taken := false
	_, err = s.start(func() (domain.StorageOpRequest, error) { return req, nil },
		func() (domain.StoragePlan, domain.StorageOpRequest, error) { taken = true; return plan, req, nil })
	if err == nil || !strings.Contains(err.Error(), "pool md100 is busy") || taken {
		t.Fatalf("second check on the same array: %v (plan taken: %v)", err, taken)
	}
	// A disk the running operation uses, named another way.
	_, _ = startOp(t, s, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sdx"}}, domain.StoragePlan{Steps: []domain.StorageStep{{Op: "await"}}})
	if _, err := startOp(t, s, domain.StorageOpRequest{Action: "create_pool", Kind: "zfs", Pool: "new", Devices: []string{"/dev/disk/by-id/../../sdx"}}, plan); err == nil || !strings.Contains(err.Error(), "disk /dev/sdx is busy") {
		t.Fatalf("a disk in use by another operation: %v", err)
	}
	// Another pool is free.
	other, err := startOp(t, s, domain.StorageOpRequest{Action: "scrub_pool", Kind: "mdadm", Pool: "md101"}, plan)
	if err != nil {
		t.Fatalf("another array: %v", err)
	}
	// SnapRAID and the mergerfs pool over its disks are one.
	if _, err := startOp(t, s, domain.StorageOpRequest{Action: "sync_array", Kind: "snapraid", Pool: "snapraid"}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := startOp(t, s, domain.StorageOpRequest{Action: "remove_disk", Kind: "mergerfs", Pool: "storage", TargetMember: "/mnt/disk1"}, plan); err == nil || !strings.Contains(err.Error(), "SnapRAID array is busy") {
		t.Fatalf("mergerfs while SnapRAID syncs: %v", err)
	}
	close(k.release)
	waitStatus(t, s, op.ID, "ok")
	waitStatus(t, s, other.ID, "ok")
	if _, err := startOp(t, s, req, plan); err != nil {
		t.Fatalf("the array is free again: %v", err)
	}
}

func TestStorageOperationStopRunsTheStepsStopCommand(t *testing.T) {
	t.Parallel()
	k := &fakeKernel{release: make(chan struct{})}
	s := newStorageOperations(k.hooks(), "", 5*time.Millisecond)
	req, plan := checkPlan("md100")
	op, _ := startOp(t, s, req, plan)
	for i := 0; i < 200; i++ {
		if cur, _ := s.get(op.ID); cur.Progress != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cur, _ := s.get(op.ID); cur.StepIndex != 2 || cur.Progress == nil || *cur.Progress.Percent != 40 {
		t.Fatalf("running: %+v", cur)
	}
	got, err := s.stop(op.ID)
	if err != nil || got.Status != "stopped" || !strings.Contains(got.Log, "Stopped: $ mdadm --action=idle /dev/md100") {
		t.Fatalf("stop: %+v %v", got, err)
	}
	if _, err := s.stop(op.ID); err == nil {
		t.Fatal("stopping a stopped operation must fail")
	}
}

// diskyardd restarts while an md check runs: the check goes on in the
// kernel, so the operation is watched again from where it was and ends with
// the check's result. A step that was cut short is marked interrupted.
func TestStorageOperationsCarryOnAfterARestart(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "ops.json")
	k := &fakeKernel{release: make(chan struct{})}
	s := newStorageOperations(k.hooks(), file, 5*time.Millisecond)
	req, plan := checkPlan("md100")
	op, _ := startOp(t, s, req, plan)
	waitStep := func() {
		for i := 0; i < 200; i++ {
			if cur, _ := s.get(op.ID); cur.StepIndex == 2 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("the check never started")
	}
	waitStep()
	// A second, non-kernel operation was cut short in step 1.
	cut := savedOp{StorageOperation: domain.StorageOperation{ID: "cut", Action: "sync_array", Kind: "snapraid", Summary: "Sync", Status: "running",
		StepIndex: 1, StepCount: 1, Step: "Synchronize", Steps: []domain.StorageStep{{Description: "Synchronize", Program: "snapraid", Args: []string{"sync"}}}}}
	s.mu.Lock()
	s.ops = append(s.ops, &opState{op: cut.StorageOperation, done: make(chan struct{})})
	s.mu.Unlock()
	s.save()

	// "Restart": a new registry reads the record; the old one is abandoned.
	k2 := &fakeKernel{release: make(chan struct{})}
	s2 := newStorageOperations(k2.hooks(), file, 5*time.Millisecond)
	if c, _ := s2.get("cut"); c.Status != "interrupted" || !strings.Contains(c.Result, "diskyardd stopped during step 1") {
		t.Fatalf("cut short: %+v", c)
	}
	again, err := s2.get(op.ID)
	if err != nil || again.Status != "running" || again.StepIndex != 2 {
		t.Fatalf("after restart: %+v %v", again, err)
	}
	// It still keeps the array to itself.
	if _, err := startOp(t, s2, req, plan); err == nil {
		t.Fatal("a second check started while the first is still watched")
	}
	close(k2.release)
	done := waitStatus(t, s2, op.ID, "ok")
	if done.Result != "check found 0 mismatched sectors" || !strings.Contains(done.Log, "diskyardd restarted") {
		t.Fatalf("finished after restart: %+v", done)
	}
	k2.mu.Lock()
	ran := strings.Join(k2.ran, "|")
	k2.mu.Unlock()
	if ran != "Wait for the check to finish|Grow the filesystem" {
		t.Fatalf("after the restart it must carry on from the wait, not start over: %s", ran)
	}
	// The status turns ok in memory before it is written: wait for the
	// operation to end, record included.
	s2.mu.Lock()
	var ended chan struct{}
	for _, o := range s2.ops {
		if o.op.ID == op.ID {
			ended = o.done
		}
	}
	s2.mu.Unlock()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the operation never ended")
	}
	// The record lasts: a third start sees both as they ended.
	s3 := newStorageOperations(k2.hooks(), file, 0)
	if l := s3.list(); len(l) != 2 || l[0].Status != "interrupted" || l[1].Status != "ok" {
		t.Fatalf("record: %+v", l)
	}
	// The first registry stands for the diskyardd that stopped: its check
	// never ends (k.release stays open), so it writes nothing more.
}

// longFailure is what a failed sync returns: a line for every changed file
// between the tool's exit code and its final error.
func longFailure() string {
	var b strings.Builder
	b.WriteString("snapraid failed (exit 1): first cause\n")
	for i := range 5000 {
		_, _ = fmt.Fprintf(&b, "WARNING! Unexpected change of file-%05d.bin\n", i)
	}
	b.WriteString("the final error")
	return b.String()
}

// A step that fails with a very long error leaves a short result with both
// ends and what could not be taken back, and does not push the operation's
// earlier output out of its log.
func TestStorageOperationBoundsALongFailure(t *testing.T) {
	t.Parallel()
	long := longFailure()
	var hookErr error
	s := newStorageOperations(opHooks{
		run: func(_ context.Context, _ opRef, step domain.StorageStep, log io.Writer) error {
			if step.Description == "Unmount" {
				return errors.New("target is busy")
			}
			_, _ = fmt.Fprintln(log, "earlier output")
			return errors.New(long)
		},
		finished: func(_ domain.StorageOperation, _ opRef, err error) { hookErr = err },
		devName:  filepath.Base,
	}, "", 0)
	op, err := startOp(t, s, domain.StorageOpRequest{Action: "sync_array", Kind: "snapraid", Pool: "snapraid"}, domain.StoragePlan{
		Steps: []domain.StorageStep{{Description: "Synchronize"}}, Undo: []domain.StorageStep{{Description: "Unmount"}}})
	if err != nil {
		t.Fatal(err)
	}
	got := waitStatus(t, s, op.ID, "failed")
	if len(got.Result) > storageOpResultMax {
		t.Errorf("the result has %d bytes", len(got.Result))
	}
	if !strings.HasPrefix(got.Result, "snapraid failed (exit 1): first cause\n") || !strings.Contains(got.Result, " bytes left out]\n") ||
		!strings.HasSuffix(got.Result, "the final error; undo incomplete: Unmount: target is busy") {
		t.Errorf("an end is missing: %q", got.Result)
	}
	if !strings.Contains(got.Log, "earlier output") || !strings.Contains(got.Log, "failed: snapraid failed (exit 1)") {
		t.Errorf("the log lost its earlier output or the failure: %d bytes", len(got.Log))
	}
	if l := s.list(); l[0].Result != got.Result {
		t.Errorf("the listing bounded the result again: %q", l[0].Result)
	}
	if hookErr == nil || hookErr.Error() != long {
		t.Error("the finished hook did not get the whole error")
	}
}

// A record saved before results were bounded is short in a listing, and still
// whole when it is opened and in the file.
func TestStorageOperationsListAnOldLongResultShort(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "ops.json")
	long := longFailure()
	raw, err := json.Marshal([]savedOp{{StorageOperation: domain.StorageOperation{ID: "old", Kind: "snapraid", Status: "failed", Result: long}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s := newStorageOperations(opHooks{}, file, 0)
	if l := s.list(); len(l) != 1 || len(l[0].Result) > storageOpResultMax || !strings.HasSuffix(l[0].Result, "the final error") {
		t.Errorf("listed with a result of %d bytes", len(l[0].Result))
	}
	// Loading wrote the file again: a second start reads what it kept.
	for _, s := range []*storageOperations{s, newStorageOperations(opHooks{}, file, 0)} {
		if op, err := s.get("old"); err != nil || op.Result != long {
			t.Errorf("opened with a result of %d of %d bytes: %v", len(op.Result), len(long), err)
		}
	}
}

func TestBoundResult(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"", "Done", strings.Repeat("x", storageOpResultMax)} {
		if got := boundResult(s); got != s {
			t.Errorf("%d bytes that fit became %d", len(s), len(got))
		}
	}
	// Every offset of a cut within a three-byte character.
	for i := range 3 {
		for j := range 3 {
			got := boundResult(strings.Repeat("x", i) + strings.Repeat("€", storageOpResultMax) + strings.Repeat("y", j))
			if !utf8.ValidString(got) || len(got) > storageOpResultMax || !strings.Contains(got, " bytes left out]") {
				t.Errorf("cut at %d, %d: %d bytes, valid %v", i, j, len(got), utf8.ValidString(got))
			}
		}
	}
}
