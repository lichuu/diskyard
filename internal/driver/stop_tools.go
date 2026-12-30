package driver

import (
	"context"
	"os"
	"os/exec"
	"time"

	"golang.org/x/sys/unix"
)

// toolStopGrace is how long a stopped tool has to finish stopping before it
// is killed. It is well inside systemd's TimeoutStopSec for diskyardd.
const toolStopGrace = 20 * time.Second

// stopGently makes cmd, when its context ends (the run is canceled, the
// service stops, the requester went away), stop as on Ctrl-C: restic
// removes its repository lock, rclone and rsync remove their partial files,
// a zfs or btrfs receive discards the unfinished stream. Only a tool still
// running toolStopGrace later is killed.
func stopGently(cmd *exec.Cmd) *toolCmd {
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = toolStopGrace
	return &toolCmd{Cmd: cmd}
}

// RunInterruptible runs a transfer with the same stop and cleanup as a backup.
func RunInterruptible(cmd *exec.Cmd) error {
	return stopGently(cmd).Run()
}

// A transfer can leave a writer behind even after it has closed its pipes.
// Short system commands (mount, for example) may start a lasting service
// on purpose, so keep their children unless the call was stopped.
type toolCmd struct {
	*exec.Cmd
	keepChildrenWhile context.Context
	done              chan struct{}
}

func (c *toolCmd) Run() error {
	if err := c.Start(); err != nil {
		return err
	}
	return c.Wait()
}

func (c *toolCmd) Start() error {
	c.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	if err := c.Cmd.Start(); err != nil {
		return err
	}
	c.done = make(chan struct{})
	go func() {
		defer close(c.done)
		// Leave the leader waitable until the group is gone, so its
		// number cannot be reused. A reader may still be waiting for EOF.
		pid := c.Process.Pid
		var info unix.Siginfo
		for {
			err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if err == unix.EINTR {
				continue
			}
			if err == nil && (c.keepChildrenWhile == nil || c.keepChildrenWhile.Err() != nil) {
				_ = unix.Kill(-pid, unix.SIGKILL)
			}
			return
		}
	}()
	return nil
}

func (c *toolCmd) Wait() error {
	<-c.done
	return c.Cmd.Wait()
}
