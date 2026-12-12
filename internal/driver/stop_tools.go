package driver

import (
	"os"
	"os/exec"
	"time"
)

// toolStopGrace is how long a stopped tool has to finish stopping before it
// is killed. It is well inside systemd's TimeoutStopSec for diskyardd.
const toolStopGrace = 20 * time.Second

// resticUnlockAfterStop bounds the restic unlock that follows a stopped
// backup, so the run still ends well inside TimeoutStopSec.
var resticUnlockAfterStop = 10 * time.Second

// stopGently makes cmd, when its context ends (the run is canceled, the
// service stops, the requester went away), stop as on Ctrl-C: restic
// removes its repository lock, rclone and rsync remove their partial files,
// a zfs or btrfs receive discards the unfinished stream. Only a tool still
// running toolStopGrace later is killed.
func stopGently(cmd *exec.Cmd) *exec.Cmd {
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = toolStopGrace
	return cmd
}
