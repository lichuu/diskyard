package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"diskyard/internal/domain"
)

// Commands before and after a backup, and LVM snapshot sources, as V1 ran
// them (see domain/backup_hooks.go for the order and the rules).

func init() {
	for _, t := range []string{"lvchange", "lvremove", "nice", "ionice"} {
		allowedTools[t] = true
	}
}

var (
	// hookTimeout is how long one command may run, as in V1.
	hookTimeout = time.Hour
	// hookStopGrace is how long a stopped command has after SIGTERM before
	// it and its group are killed.
	hookStopGrace = 30 * time.Second
	lvmTimeout    = 2 * time.Minute
	// lvmMountOwner must own every folder from / down to a snapshot's mount
	// point, none writable by anyone else: no other user can then swap a
	// folder for a link and have root mount the snapshot somewhere else.
	lvmMountOwner    = 0
	lvmMountinfoPath = "/proc/self/mountinfo"
)

func hookEnv(jobName string) []string {
	return []string{"LC_ALL=C", "PATH=" + toolPath, "HOME=/root", "DISKYARD_BACKUP=" + jobName}
}

var plainArgRe = regexp.MustCompile(`^[A-Za-z0-9._/:=,%+@-]+$`)

// displayArgv shows an argument list as a person would type it.
func displayArgv(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		if plainArgRe.MatchString(a) {
			out[i] = a
		} else {
			out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(out, " ")
}

func (h *LinuxHost) RunBackupHooks(ctx context.Context, req domain.BackupHooksRequest, logOut io.Writer) error {
	if err := domain.ValidateBackupHooks(req.Commands, nil); err != nil {
		return err
	}
	if logOut == nil {
		logOut = io.Discard
	}
	for _, argv := range req.Commands {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := runHook(ctx, argv, req.JobName, logOut); err != nil {
			return err
		}
	}
	return nil
}

// runHook runs one command in a session of its own with empty stdin, so a
// stop or the timeout ends whatever it started along with it.
func runHook(ctx context.Context, argv []string, jobName string, logOut io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, hookTimeout)
	defer cancel()
	_, _ = fmt.Fprintf(logOut, "$ %s\n", displayArgv(argv))
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = hookEnv(jobName)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = hookStopGrace
	// stdout and stderr are copied by two goroutines into the one log.
	out := &lockedWriter{w: logOut}
	var tail tailBuffer
	cmd.Stdout = out
	cmd.Stderr = io.MultiWriter(out, &tail)
	prog := filepath.Base(argv[0])
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("could not start %s: %w", argv[0], err)
	}
	err := cmd.Wait()
	// Whatever is left of the group (a helper that ignored SIGTERM) goes.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Errorf("%s did not finish within %s", prog, hookTimeout)
	case ctx.Err() != nil:
		return fmt.Errorf("%s was stopped", prog)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() < 0 {
			return fmt.Errorf("%s was killed by a signal", prog)
		}
		msg := tail.String()
		if msg == "" {
			msg = "no message"
		}
		_, _ = fmt.Fprintf(logOut, "  exit status %d\n", exit.ExitCode())
		return fmt.Errorf("%s exited with status %d: %s", argv[0], exit.ExitCode(), lastLines(msg, 3))
	}
	if err != nil {
		return fmt.Errorf("%s: %w", argv[0], err)
	}
	_, _ = fmt.Fprintf(logOut, "  exit status 0\n")
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSuffix(strings.Join(lines, "; "), ".")
}

// lvmRun runs an LVM or mount tool, logging the command and its output.
func lvmRun(ctx context.Context, logOut io.Writer, tool string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, lvmTimeout)
	defer cancel()
	_, _ = fmt.Fprintf(logOut, "$ %s\n", displayArgv(append([]string{tool}, args...)))
	out, stderr, code, err := runLongTool(ctx, tool, args, nil)
	if s := strings.TrimSpace(out + stderr); s != "" {
		_, _ = fmt.Fprintf(logOut, "  %s\n", strings.ReplaceAll(s, "\n", "\n  "))
	}
	if err != nil {
		return out, err
	}
	if code != 0 {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = "no message"
		}
		return out, fmt.Errorf("%s exited with status %d: %s", tool, code, lastLines(msg, 3))
	}
	return out, nil
}

func (h *LinuxHost) MountLVMSnapshots(ctx context.Context, jobID string, srcs []domain.LVMSnapshotSource, logOut io.Writer) ([]string, error) {
	if err := domain.ValidateLVMSnapshotSources(srcs, nil); err != nil {
		return nil, err
	}
	if logOut == nil {
		logOut = io.Discard
	}
	dirs := make([]string, 0, len(srcs))
	for _, s := range srcs {
		vg, lv := domain.SplitLVMVolume(s.Volume)
		snap := domain.LVMSnapshotName(jobID, lv)
		dir := domain.LVMSnapshotMountDir(jobID, s)
		layout, err := lvmRun(ctx, logOut, "lvs", "--noheadings", "-o", "lv_layout", "--", s.Volume)
		if err != nil {
			return dirs, fmt.Errorf("LVM volume %s: %w", s.Volume, err)
		}
		layout = strings.TrimSpace(layout)
		if !strings.Contains(layout, "thin") || strings.Contains(layout, "pool") {
			return dirs, fmt.Errorf("%s is not a thin LVM volume (its layout is %q): Diskyard snapshots thin volumes only", s.Volume, layout)
		}
		// The folder first: a folder that will not do leaves no snapshot.
		if err := prepareLVMMountDir(dir); err != nil {
			return dirs, err
		}
		if _, err := lvmRun(ctx, logOut, "lvcreate", "-qq", "-s", "-n", snap, "--addtag", domain.LVMSnapshotTag, "--", s.Volume); err != nil {
			return dirs, err
		}
		if _, err := lvmRun(ctx, logOut, "lvchange", "-qq", "-ay", "-K", "--", vg+"/"+snap); err != nil {
			return dirs, err
		}
		if _, err := lvmRun(ctx, logOut, "mount", "-o", domain.LVMSnapshotMountOptions(s), "--", "/dev/"+vg+"/"+snap, dir); err != nil {
			return dirs, err
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

// prepareLVMMountDir makes dir, then checks that only root can change any
// folder down to it, that nothing is mounted on it and that it is empty, so
// the snapshot hides nothing.
func prepareLVMMountDir(dir string) error {
	// What is there already is checked first, so that nothing is created behind
	// a link or in a folder somebody else can change.
	if err := checkLVMMountDir(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("couldn't create the mount folder %s: %w", dir, err)
		}
	} else if err != nil {
		return err
	}
	if err := checkLVMMountDir(dir); err != nil {
		return err
	}
	if m, _ := mountedAt(dir); m != nil {
		return fmt.Errorf("%s is already mounted on %s", m.source, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("mount folder %s: %w", dir, err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("the mount folder %s is not empty; the snapshot would hide its files", dir)
	}
	return nil
}

// checkLVMMountDir refuses a path with a part that is no plain folder or that
// somebody other than root can change.
func checkLVMMountDir(dir string) error {
	p := "/"
	for _, part := range append([]string{""}, strings.Split(strings.TrimPrefix(dir, "/"), "/")...) {
		p = filepath.Join(p, part)
		fi, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("mount folder %s: %w", dir, err)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 || !ok {
			return fmt.Errorf("the mount folder %s is not a plain folder path: %s is not a folder", dir, p)
		}
		if st.Uid != 0 && int(st.Uid) != lvmMountOwner || fi.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("the mount folder %s is not safe for root to mount on: %s can be changed by a user other than root", dir, p)
		}
	}
	return nil
}

// mountedAt returns the mount on dir, the last one when several are stacked.
func mountedAt(dir string) (*mountEntry, error) {
	raw, err := os.ReadFile(lvmMountinfoPath)
	if err != nil {
		return nil, err
	}
	var found *mountEntry
	for _, e := range parseMountinfo(string(raw)) {
		if e.point == dir {
			e := e
			found = &e
		}
	}
	return found, nil
}

func (h *LinuxHost) ReleaseLVMSnapshots(ctx context.Context, jobID string, srcs []domain.LVMSnapshotSource, logOut io.Writer) error {
	if err := domain.ValidateLVMSnapshotSources(srcs, nil); err != nil {
		return err
	}
	if logOut == nil {
		logOut = io.Discard
	}
	var errs []error
	for _, s := range srcs {
		vg, lv := domain.SplitLVMVolume(s.Volume)
		snap := vg + "/" + domain.LVMSnapshotName(jobID, lv)
		dir := domain.LVMSnapshotMountDir(jobID, s)
		m, err := mountedAt(dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if m != nil {
			if m.source != domain.LVMSnapshotMapperPath(jobID, s.Volume) && m.source != "/dev/"+snap {
				errs = append(errs, fmt.Errorf("%s is mounted on %s, not the snapshot of %s; Diskyard left it alone", m.source, dir, s.Volume))
				continue
			}
			if _, err := lvmRun(ctx, logOut, "umount", "--", dir); err != nil {
				errs = append(errs, err)
				continue // removing a mounted snapshot would fail anyway
			}
		}
		qctx, cancel := context.WithTimeout(ctx, lvmTimeout)
		tags, stderr, code, err := runLongTool(qctx, "lvs", []string{"--noheadings", "-o", "lv_tags", "--", snap}, nil)
		cancel()
		if err == nil && code != 0 && lvmVolumeMissing(stderr, vg, snap) {
			continue // nothing to remove
		}
		if err != nil || code != 0 {
			errs = append(errs, fmt.Errorf("can't tell whether the snapshot %s is still there: lvs: %s", snap, toolFailure(stderr, code, err)))
			continue
		}
		if !hasLVMTag(tags, domain.LVMSnapshotTag) {
			errs = append(errs, fmt.Errorf("LVM volume %s exists but Diskyard did not create it (it has no %s tag); rename or remove it, Diskyard left it alone", snap, domain.LVMSnapshotTag))
			continue
		}
		if _, err := lvmRun(ctx, logOut, "lvremove", "-fy", "--", snap); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// lvmVolumeMissing says whether lvs failed because there is no such volume. Its
// exit status is the same when it could not look, as without a lock.
func lvmVolumeMissing(stderr, vg, volume string) bool {
	return strings.Contains(stderr, `Failed to find logical volume "`+volume+`"`) || strings.Contains(stderr, `Volume group "`+vg+`" not found`)
}

func hasLVMTag(out, tag string) bool {
	for _, t := range strings.Split(strings.TrimSpace(out), ",") {
		if strings.TrimSpace(t) == tag {
			return true
		}
	}
	return false
}
