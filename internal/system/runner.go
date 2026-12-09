package system

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Result is what a finished command produced. A non-zero Code is not an error
// by itself; the caller decides what it means.
type Result struct {
	Stdout string
	Stderr string
	Code   int
}

// Runner runs the handful of system tools diskyard needs. Tools are named,
// never given as paths by a caller, and arguments are always a list: nothing
// here goes through a shell.
type Runner interface {
	Has(tool string) bool
	Run(ctx context.Context, tool string, args []string, stdin string) (Result, error)
}

// The complete set of programs diskyard may execute.
var allowedTools = map[string]bool{
	"testparm": true, "smbcontrol": true, "pdbedit": true, "smbpasswd": true,
	"exportfs": true, "useradd": true, "userdel": true, "getent": true, "systemctl": true,
	// Read-only storage status (internal/storage); its fixed argument lists
	// are the whole of how these are run.
	"lsblk": true, "smartctl": true, "zpool": true,
	// Read-only Btrfs device names (btrfs device stats) and LVM reports
	// (vgs, pvs, lvs), internal/storage, fixed argument lists.
	"btrfs": true, "vgs": true, "pvs": true, "lvs": true,
	// Read-only list of connected clients (internal/clients).
	"smbstatus": true,
	// Read-only: the audit log of a share (ShareAudit), fixed arguments.
	"journalctl": true,
	// Read-only backup status (internal/backup); the argument lists are fixed there.
	"restic": true, "borg": true, "proxmox-backup-client": true, "kopia": true,
	// Read-only, for whether Time Machine shares are announced to Macs
	// (TimeMachine); each only ever with the arguments in fixedArgs.
	"smbd": true, "avahi-browse": true,
}

// fixedArgs are the only argument lists some tools may be run with: smbd
// is the Samba server itself, and only "smbd -b" (print how it was built,
// then exit) is read-only.
var fixedArgs = map[string][]string{
	"smbd":         {"-b"},
	"avahi-browse": avahiBrowseArgs,
}

// argsAllowed refuses a tool with fixed arguments run with any others.
func argsAllowed(tool string, args []string) error {
	want, ok := fixedArgs[tool]
	if !ok || slices.Equal(want, args) {
		return nil
	}
	return fmt.Errorf("refusing to run %s with arguments other than %q", tool, strings.Join(want, " "))
}

var toolDirs = []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"}

const commandTimeout = 30 * time.Second

// ExecRunner runs the real tools, found in fixed system directories rather
// than through PATH.
type ExecRunner struct{}

func (ExecRunner) path(tool string) string {
	if !allowedTools[tool] {
		return ""
	}
	for _, d := range toolDirs {
		p := filepath.Join(d, tool)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

func (r ExecRunner) Has(tool string) bool { return r.path(tool) != "" }

func (r ExecRunner) Run(ctx context.Context, tool string, args []string, stdin string) (Result, error) {
	if err := argsAllowed(tool, args); err != nil {
		return Result{}, err
	}
	p := r.path(tool)
	if p == "" {
		return Result{}, fmt.Errorf("%s is not installed", tool)
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	cmd.Stdin = strings.NewReader(stdin)
	// A child that forks a helper holding our pipes would otherwise keep Run
	// waiting after the timeout killed the tool itself.
	cmd.WaitDelay = 5 * time.Second
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := Result{Stdout: out.String(), Stderr: errb.String()}
	if ctx.Err() != nil {
		return res, fmt.Errorf("%s did not finish within %s", tool, commandTimeout)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		res.Code = exit.ExitCode()
		return res, nil
	}
	return res, err
}

// EnvRunner runs a tool that needs settings or credentials passed in its
// environment, such as a backup tool reading a repository password.
type EnvRunner interface {
	RunEnv(ctx context.Context, tool string, args []string, env []string, timeout time.Duration) (Result, error)
}

const (
	// maxEnvTimeout caps RunEnv; a timeout of zero or less means commandTimeout.
	maxEnvTimeout = 5 * time.Minute
	// A listing of a large backup repository runs to megabytes; anything
	// beyond this is refused rather than held in memory.
	maxEnvStdout = 32 << 20
	maxEnvStderr = 64 << 10
)

// RunEnv is Run for tools that need extra environment variables. The same
// allowlist and fixed directories apply. Each entry of env is NAME=VALUE and is
// appended to the fixed base environment, which it may not override; the
// values may be secrets, so no error here ever contains one. Stdin is empty.
// The tool runs in a session of its own, so it has no terminal to prompt on
// and a timeout kills any helper it started (such as ssh) along with it.
func (r ExecRunner) RunEnv(ctx context.Context, tool string, args []string, env []string, timeout time.Duration) (Result, error) {
	for _, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			return Result{}, fmt.Errorf("refusing to run %s: an environment entry has no name", tool)
		}
		if name == "LC_ALL" || name == "PATH" || strings.HasPrefix(name, "LD_") || strings.ContainsRune(kv, 0) {
			return Result{}, fmt.Errorf("refusing to run %s with environment variable %q", tool, name)
		}
	}
	if err := argsAllowed(tool, args); err != nil {
		return Result{}, err
	}
	p := r.path(tool)
	if p == "" {
		return Result{}, fmt.Errorf("%s is not installed", tool)
	}
	base := []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	if timeout <= 0 {
		timeout = commandTimeout
	}
	timeout = min(timeout, maxEnvTimeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Env = append(base, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out := &capBuffer{max: maxEnvStdout}
	errb := &capBuffer{max: maxEnvStderr}
	cmd.Stdout, cmd.Stderr = out, errb
	err := cmd.Run()
	res := Result{Stdout: out.buf.String(), Stderr: errb.buf.String()}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return res, fmt.Errorf("%s did not finish within %s", tool, timeout)
	}
	if ctx.Err() != nil {
		return res, fmt.Errorf("%s was stopped: %w", tool, ctx.Err())
	}
	if out.over {
		return res, fmt.Errorf("%s printed more than %d MiB, which is more than diskyard reads", tool, maxEnvStdout>>20)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		res.Code = exit.ExitCode()
		return res, nil
	}
	return res, err
}

// capBuffer keeps the first max bytes written to it and discards the rest,
// without failing the write, so the tool is not killed by a broken pipe.
type capBuffer struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (c *capBuffer) Write(p []byte) (int, error) {
	room := c.max - c.buf.Len()
	if len(p) > room {
		c.over = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

// firstLines trims command output to something that fits in an error message.
func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "; ")
}
