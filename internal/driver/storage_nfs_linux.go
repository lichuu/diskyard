package driver

import (
	"context"
	"io"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"
)

// stoppedNFS brings the NFS server back after a plan stopped it by accident.
//
// nfs-utils makes nfs-server.service require the mount of every exported
// folder. `systemctl stop` of such a mount therefore stops the NFS server for
// every share, and starting the mount again does not start the server.
type stoppedNFS struct {
	mu sync.Mutex
	// ops holds, by operation id, the mount units the plan stopped and has not
	// started again. An operation that found the server off is not in it.
	ops map[string]map[string]bool
}

const nfsServerUnit = "nfs-server.service"

func nfsServerRuns(ctx context.Context) bool {
	_, _, code, err := runTool(ctx, "systemctl", []string{"is-active", "--quiet", nfsServerUnit}, "")
	return err == nil && code == 0
}

// mountUnitStep is the mount unit a step stops or starts ("" for others).
func mountUnitStep(step domain.StorageStep, verb string) string {
	if step.Op != "" || step.Program != "systemctl" || len(step.Args) != 2 || step.Args[0] != verb || !strings.HasSuffix(step.Args[1], ".mount") {
		return ""
	}
	return step.Args[1]
}

// beforeStep notes, before a mount is stopped, whether the NFS server runs.
func (n *stoppedNFS) beforeStep(ctx context.Context, id string, step domain.StorageStep) bool {
	unit := mountUnitStep(step, "stop")
	if unit == "" {
		return false
	}
	known := n.pending(id)
	if !known && !nfsServerRuns(ctx) {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ops == nil {
		n.ops = map[string]map[string]bool{}
	}
	if n.ops[id] == nil {
		n.ops[id] = map[string]bool{}
	}
	n.ops[id][unit] = true
	return true
}

// resume takes up a plan again that an earlier run of diskyardd began: its
// end starts the NFS server.
func (n *stoppedNFS) resume(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ops == nil {
		n.ops = map[string]map[string]bool{}
	}
	n.ops[id] = map[string]bool{}
}

func (n *stoppedNFS) pending(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ops[id] != nil
}

// afterStep starts the NFS server again once every mount the plan stopped is
// back, so that it does not stay away for the rest of a long plan.
func (n *stoppedNFS) afterStep(id string, step domain.StorageStep, log io.Writer) {
	unit := mountUnitStep(step, "start")
	n.mu.Lock()
	mounts := n.ops[id]
	back := mounts[unit]
	delete(mounts, unit)
	back = back && len(mounts) == 0
	n.mu.Unlock()
	if back && startNFSAgain(log) == nil {
		n.mu.Lock()
		delete(n.ops, id)
		n.mu.Unlock()
	}
}

// settle starts the NFS server again at the end of an operation, whatever
// became of it, and says so when that fails.
func (n *stoppedNFS) settle(id string, log io.Writer) string {
	n.mu.Lock()
	stopped := n.ops[id] != nil
	delete(n.ops, id)
	n.mu.Unlock()
	if !stopped {
		return ""
	}
	return restoreNFS(log)
}

func restoreNFS(log io.Writer) string {
	if err := startNFSAgain(log); err != nil {
		return "the NFS server stopped with the mount and could not be started again: " + err.Error()
	}
	return ""
}

func startNFSAgain(log io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if nfsServerRuns(ctx) {
		return nil
	}
	return runStorageStep(ctx, domain.StorageStep{Description: "Start the NFS server again, which stopped with the mount", Program: "systemctl", Args: []string{"start", nfsServerUnit}}, log)
}
