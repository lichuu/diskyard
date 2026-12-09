package system

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The programs a backup job (internal/job) may run, found like the other
// tools in fixed directories, never through PATH. They are apart from
// allowedTools on purpose: only "diskyard backup run" and "verify" use
// JobExec, never the web service.
var jobTools = map[string]bool{
	"restic": true, "rsync": true, "ssh": true,
	"lvcreate": true, "lvchange": true, "lvremove": true, "lvs": true,
	"mount": true, "umount": true,
}

// JobCommand is one program a backup job runs.
type JobCommand struct {
	// Program is the absolute path (from JobExec.Path, or a hook's own).
	Program string
	Args    []string
	// Env is appended to the fixed LC_ALL=C and PATH, which it may not
	// override (nor set LD_*). Values may be secrets.
	Env []string
	// Timeout of zero means none: a backup may run for a day.
	Timeout time.Duration
	// Stdout and Stderr get each line of output, without its newline. A
	// line longer than 1 MiB is cut. Nil discards.
	Stdout, Stderr func(line string)
	// SplitCR also ends a line at a carriage return, for a program that
	// redraws a progress line (snapraid); empty lines are then dropped.
	SplitCR bool
	// ExtraFiles are passed to the program as descriptors 3 and up (a
	// restore hands cp the two folders it copies between).
	ExtraFiles []*os.File
	// StopGrace is how long the program has after SIGTERM before it and
	// its group are killed; zero is 30 seconds.
	StopGrace time.Duration
}

// JobExec runs a backup job's programs: argument lists only, no shell, in a
// session of their own (no terminal to prompt on, and a timeout or a stop
// ends any helper such as ssh along with them), with empty stdin.
type JobExec struct{}

// Path returns the absolute path of an allowed job tool, or "" when it is
// not installed.
func (JobExec) Path(tool string) string { return findTool(jobTools, tool) }

// homeDir is HOME for the job's programs: the invoking user's home from
// the account database, since a systemd service has no HOME of its own and
// restic's rclone and sftp backends, ssh and the hooks look there (keys,
// known_hosts, rclone.conf). An env file may set its own.
func homeDir() string {
	if u, err := user.Current(); err == nil && u.HomeDir != "" && filepath.IsAbs(u.HomeDir) {
		return u.HomeDir
	}
	if os.Geteuid() == 0 {
		return "/root"
	}
	return "/"
}

// stopGrace is how long a stopped program has to exit after SIGTERM before
// it and its group are killed: restic removes its lock on SIGTERM.
const stopGrace = 30 * time.Second

const maxJobLine = 1 << 20

// Run runs c and returns its exit status. err is set when it could not be
// started, timed out, or was stopped through ctx; the status is then -1.
func (JobExec) Run(ctx context.Context, c JobCommand) (int, error) {
	if !filepath.IsAbs(c.Program) {
		return -1, fmt.Errorf("refusing to run %q: not an absolute path", c.Program)
	}
	for _, kv := range c.Env {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" || name == "LC_ALL" || name == "PATH" || strings.HasPrefix(name, "LD_") || strings.ContainsRune(kv, 0) {
			return -1, fmt.Errorf("refusing to run %s with environment variable %q", filepath.Base(c.Program), name)
		}
	}
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Program, c.Args...)
	cmd.Env = append([]string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=" + homeDir()}, c.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = c.ExtraFiles
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	if c.StopGrace > 0 {
		cmd.WaitDelay = c.StopGrace
	}
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	cmd.Stdout, cmd.Stderr = outW, errW
	var wg sync.WaitGroup
	wg.Add(2)
	var out, errs io.Reader = outR, errR
	outFn, errFn := c.Stdout, c.Stderr
	if c.SplitCR {
		out, errs = crReader{outR}, crReader{errR}
		outFn, errFn = skipEmpty(outFn), skipEmpty(errFn)
	}
	go lines(&wg, out, outFn)
	go lines(&wg, errs, errFn)
	err := cmd.Start()
	if err != nil {
		_ = outW.Close()
		_ = errW.Close()
		wg.Wait()
		return -1, fmt.Errorf("could not start %s: %w", filepath.Base(c.Program), err)
	}
	err = cmd.Wait()
	_ = outW.Close()
	_ = errW.Close()
	wg.Wait()
	// Whatever is left of the group (a helper that ignored SIGTERM) goes.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return -1, fmt.Errorf("%s did not finish within %s", filepath.Base(c.Program), c.Timeout)
	case ctx.Err() != nil:
		return -1, fmt.Errorf("%s was stopped", filepath.Base(c.Program))
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() < 0 {
			return -1, fmt.Errorf("%s was killed by a signal", filepath.Base(c.Program))
		}
		return exit.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// crReader turns carriage returns into newlines.
type crReader struct{ r io.Reader }

func (c crReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	for i := range p[:n] {
		if p[i] == '\r' {
			p[i] = '\n'
		}
	}
	return n, err
}

func skipEmpty(fn func(string)) func(string) {
	if fn == nil {
		return nil
	}
	return func(s string) {
		if s != "" {
			fn(s)
		}
	}
}

// lines feeds r to fn one line at a time, cutting lines over maxJobLine.
func lines(wg *sync.WaitGroup, r io.Reader, fn func(string)) {
	defer wg.Done()
	br := bufio.NewReaderSize(r, 64<<10)
	var cur []byte
	for {
		part, isPrefix, err := br.ReadLine()
		if len(part) > 0 && len(cur) < maxJobLine {
			cur = append(cur, part[:min(len(part), maxJobLine-len(cur))]...)
		}
		if err != nil {
			if len(cur) > 0 && fn != nil {
				fn(string(cur))
			}
			_, _ = io.Copy(io.Discard, r)
			return
		}
		if !isPrefix {
			if fn != nil {
				fn(string(cur))
			}
			cur = cur[:0]
		}
	}
}

// ioprio_set(2), which package syscall does not wrap.
const (
	ioprioWhoProcess = 1
	ioprioClassIdle  = 3
	ioprioClassShift = 13
	niceLowest       = 19
	procSelfTaskDir  = "/proc/self/task"
)

// ioprioSyscall is ioprio_set's number on this architecture, 0 if unknown.
func ioprioSyscall() int {
	switch runtime.GOARCH {
	case "amd64":
		return 251
	case "arm64", "riscv64", "loong64":
		return 30
	case "386":
		return 289
	case "arm":
		return 314
	case "ppc64", "ppc64le":
		return 273
	case "s390x":
		return 282
	}
	return 0
}

// LowerPriority gives every thread of this process, and so every program it
// starts afterwards, the lowest CPU priority (nice 19) and the idle I/O
// class, as nice -n 19 ionice -c3 would, without those programs. Linux
// keeps both per thread and a new thread or child takes its creator's, so
// each existing thread is set. The unit sets the same (Nice=19,
// IOSchedulingClass=idle); this covers a run started from a shell.
func LowerPriority() error {
	ents, err := os.ReadDir(procSelfTaskDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range ents {
		tid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, tid, niceLowest); err != nil {
			errs = append(errs, fmt.Errorf("nice: %w", err))
		}
		if nr := ioprioSyscall(); nr > 0 {
			if _, _, e := syscall.Syscall(uintptr(nr), ioprioWhoProcess, uintptr(tid), ioprioClassIdle<<ioprioClassShift); e != 0 {
				errs = append(errs, fmt.Errorf("ionice: %w", e))
			}
		}
	}
	return errors.Join(errs...)
}
