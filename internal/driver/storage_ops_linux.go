package driver

import (
	"context"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// storageOpsFile is where diskyardd keeps its record of storage operations,
// under its systemd StateDirectory.
const storageOpsFile = "storage-operations.json"

// UseStateDir makes the host keep its record of storage operations in dir
// and carries on watching the ones that were running when diskyardd
// stopped. Call it once, before the host serves requests. Moves a crash
// stopped half way are finished or undone first, while a maintenance window
// left behind still keeps the folder closed, and only then is the window
// given back.
func (h *LinuxHost) UseStateDir(dir string) {
	h.opsFile = filepath.Join(dir, storageOpsFile)
	h.placement.stateDir = dir
	// Covers a crash left on a folder are taken on first, so the moves it
	// interrupted are finished beneath them while the folder stays closed.
	if err := adoptPlacementCovers(filepath.Join(dir, placementGateCover)); err != nil {
		log.Printf("placement maintenance window: the folders a stopped diskyardd closed cannot be reached beneath their covers, so its moves are finished after they come off: %v", err)
	}
	h.recoverPlacementMoves(context.Background())
	if err := h.reconcilePlacementGate(context.Background()); err != nil {
		log.Printf("placement maintenance window: %v", err)
	}
	_ = h.operations()
}

func (h *LinuxHost) operations() *storageOperations {
	h.opsOnce.Do(func() {
		h.ops = newStorageOperations(opHooks{
			run: func(ctx context.Context, op opRef, step domain.StorageStep, log io.Writer) error {
				if step.Op == placementMoveOp {
					return h.runPlacementMoveStep(ctx, step, log)
				}
				if step.Program == "snapraid" && len(step.Args) > 0 && slices.Contains([]string{"sync", "scrub", "fix"}, step.Args[0]) {
					// Parity read while a folder is closed would take it
					// for deleted.
					done, err := h.bulkRead(ctx, log, "SnapRAID "+step.Args[0])
					if err != nil {
						return err
					}
					defer done()
				}
				err := runStorageStep(ctx, step, log)
				if err == nil && step.Program == "snapraid" && len(step.Args) > 0 && step.Args[0] == "sync" {
					h.releaseCoveredMoves(ctx, "", log, func(ruleID string) (func(), string) {
						return h.operations().hold(op.ID, domain.PlacementRuleKey(ruleID))
					})
				}
				return err
			},
			stop: func(_ opRef, step domain.StorageStep, log io.Writer) {
				stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_, stderr, code, err := runTool(stopCtx, step.Cancel[0], step.Cancel[1:], "")
				_, _ = fmt.Fprintf(log, "Stopped: $ %s (exit %d) %s\n", strings.Join(step.Cancel, " "), code, toolFailure(stderr, code, err))
			},
			nfs:       &h.nfsStopped,
			progress:  linuxStepProgress,
			resumable: func(step domain.StorageStep) bool { return step.Op == "await" },
			finished: func(op domain.StorageOperation, _ opRef, _ error) {
				if op.Kind == "snapraid" {
					h.snapraid.invalidate()
				}
			},
			devName: kernelName,
		}, h.opsFile, storagePollInterval)
	})
	return h.ops
}

// StartStoragePlan starts a confirmed plan and returns at once; the plan runs
// in diskyardd until it ends or is stopped.
func (h *LinuxHost) StartStoragePlan(ctx context.Context, req domain.ExecutePlanRequest) (domain.StorageOperation, error) {
	var asked domain.StorageOpRequest
	return h.operations().start(
		func() (r domain.StorageOpRequest, err error) {
			asked, err = h.plans.peek(req)
			return asked, err
		},
		func() (domain.StoragePlan, domain.StorageOpRequest, error) {
			if err := h.putBackWindowOf(ctx, asked); err != nil {
				return domain.StoragePlan{}, domain.StorageOpRequest{}, err
			}
			sp, err := h.plans.takeStored(h.storageEnv(ctx), req)
			return sp.plan, sp.req, err
		})
}

func (h *LinuxHost) ListStorageOperations(context.Context) ([]domain.StorageOperation, error) {
	return h.operations().list(), nil
}

func (h *LinuxHost) GetStorageOperation(_ context.Context, id string) (domain.StorageOperation, error) {
	return h.operations().get(id)
}

func (h *LinuxHost) StopStorageOperation(_ context.Context, id string) (domain.StorageOperation, error) {
	return h.operations().stop(id)
}

// ExecuteStoragePlan runs a confirmed plan as an operation and waits for it
// to end; cancelling ctx stops it. Scheduled scrubs and syncs use it.
func (h *LinuxHost) ExecuteStoragePlan(ctx context.Context, req domain.ExecutePlanRequest, logOut io.Writer) error {
	op, err := h.StartStoragePlan(ctx, req)
	if err != nil {
		return err
	}
	return waitStorageOp(ctx, h.operations(), op.ID, logOut)
}

func waitStorageOp(ctx context.Context, ops *storageOperations, id string, logOut io.Writer) error {
	op, err := ops.wait(ctx, id)
	if err != nil {
		return err
	}
	if logOut != nil {
		_, _ = io.WriteString(logOut, op.Log)
	}
	if op.Status != "ok" {
		if ctx.Err() != nil {
			return fmt.Errorf("cancelled: %w", ctx.Err())
		}
		if ops.dropBusy(id) {
			return domain.StorageBusy(op.Result)
		}
		return fmt.Errorf("%s", op.Result)
	}
	return nil
}

// linuxStepProgress reads how far a running step has got from the tool or
// the kernel doing the work.
func linuxStepProgress(ctx context.Context, _ opRef, step domain.StorageStep, log string) *domain.Progress {
	var a *domain.PoolActivity
	last := ""
	if n := len(step.Args); n > 0 {
		last = step.Args[n-1]
	}
	switch {
	case step.Op == "await" && step.Program == "zpool":
		if out, _, code, err := runTool(ctx, "zpool", []string{"status", step.Text}, ""); err == nil && code == 0 {
			a = zpoolActivity(out)
		}
	case step.Op == "await" && step.Program == "mdadm" && domain.MDArrayNameRe.MatchString(step.Text):
		a = mdActivity(func(f string) string { return readSys("/sys/block/" + step.Text + "/md/" + f) })
	case step.Op == "" && step.Program == "btrfs" && len(step.Args) > 2 && step.Args[0] == "scrub" && step.Args[1] == "start":
		if out, _, _, err := runTool(ctx, "btrfs", []string{"scrub", "status", last}, ""); err == nil {
			a = btrfsScrubActivity(out)
		}
	case step.Op == "" && step.Program == "btrfs" && len(step.Args) > 2 && step.Args[0] == "replace" && step.Args[1] == "start":
		if out, _, _, err := runTool(ctx, "btrfs", []string{"replace", "status", "-1", last}, ""); err == nil {
			a = btrfsReplaceActivity(out)
		}
	case step.Op == "" && isBtrfsBalance(step):
		if out, _, _, err := runTool(ctx, "btrfs", []string{"balance", "status", last}, ""); err == nil {
			a = btrfsBalanceActivity(out)
		}
	case step.Op == "" && step.Program == "snapraid":
		return snapraidProgress(log)
	}
	if a == nil {
		return nil
	}
	return &a.Progress
}

// Activity reads what the pool is busy with from the machine.
func (e linuxStorageEnv) Activity(kind, pool string) *domain.PoolActivity {
	switch kind {
	case "zfs":
		if findTool("zpool") == "" {
			return nil
		}
		if out, _, code, err := runTool(e.ctx, "zpool", []string{"status", pool}, ""); err == nil && code == 0 {
			return zpoolActivity(out)
		}
	case "mdadm":
		if domain.MDArrayNameRe.MatchString(pool) {
			return mdActivity(func(f string) string { return readSys("/sys/block/" + pool + "/md/" + f) })
		}
	case "btrfs":
		fs, ok := e.Btrfs(pool)
		if !ok || fs.Mountpoint == "" {
			return nil
		}
		for _, q := range []struct {
			args  []string
			parse func(string) *domain.PoolActivity
		}{
			{[]string{"scrub", "status", fs.Mountpoint}, btrfsScrubActivity},
			{[]string{"replace", "status", "-1", fs.Mountpoint}, btrfsReplaceActivity},
			{[]string{"balance", "status", fs.Mountpoint}, btrfsBalanceActivity},
		} {
			if out, _, _, err := runTool(e.ctx, "btrfs", q.args, ""); err == nil {
				if a := q.parse(out); a != nil {
					return a
				}
			}
		}
	}
	return nil
}
