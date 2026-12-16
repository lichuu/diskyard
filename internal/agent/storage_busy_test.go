package agent_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// A refusal because the storage is busy stays busy across the socket, both
// as a plain answer (planning) and as the end of a streamed run, so a
// scheduled job on the web side can wait for it. Other refusals do not.
func TestAgentCarriesBusyRefusals(t *testing.T) {
	h := driver.NewMock()
	h.SetStorageOpTime(time.Minute)
	cli := startAgentAt(t, h, t.TempDir(), filepath.Join(t.TempDir(), "agent.sock"))
	ctx := context.Background()
	scrub := domain.StorageOpRequest{Action: "scrub_pool", Kind: "zfs", Pool: "tank"}

	// A plan made while the pool was free, then work started by hand.
	early, err := cli.PlanStorageOp(ctx, scrub)
	if err != nil {
		t.Fatal(err)
	}
	byHand, err := h.PlanStorageOp(ctx, scrub)
	if err != nil {
		t.Fatal(err)
	}
	op, err := h.StartStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: byHand.PlanID, ConfirmPhrase: byHand.ConfirmPhrase})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.StopStorageOperation(context.Background(), op.ID) })

	err = cli.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: early.PlanID, ConfirmPhrase: early.ConfirmPhrase}, nil)
	if !errors.Is(err, domain.ErrStorageBusy) || !strings.Contains(err.Error(), "is busy") {
		t.Errorf("a streamed run refused busy = %v", err)
	}
	// The pool reports the scrub a moment after the operation started.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err = cli.PlanStorageOp(ctx, scrub); err != nil || time.Now().After(deadline) {
			break
		}
	}
	if !errors.Is(err, domain.ErrStorageBusy) || !strings.Contains(err.Error(), "is busy") {
		t.Errorf("a plan refused busy = %v", err)
	}
	// The refused run left its plan unused; starting it by hand is still
	// refused at once, as busy.
	_, err = cli.StartStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: early.PlanID, ConfirmPhrase: early.ConfirmPhrase})
	if !errors.Is(err, domain.ErrStorageBusy) {
		t.Errorf("a start refused busy = %v", err)
	}
	if _, err := cli.PlanStorageOp(ctx, domain.StorageOpRequest{Action: "scrub_pool", Kind: "zfs", Pool: "nosuch"}); err == nil || errors.Is(err, domain.ErrStorageBusy) {
		t.Errorf("an unknown pool = %v", err)
	}
}
