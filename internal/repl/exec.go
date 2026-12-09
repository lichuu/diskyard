package repl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"diskyard/internal/system"
)

// Out is what a finished command printed and how it ended.
type Out struct {
	Code   int
	Stdout string
	Stderr string
}

// Proc is a started command of a pipe: a sender's output or a receiver's
// input.
type Proc interface {
	// Stdout is the sender's output; nil for a receiver.
	Stdout() io.ReadCloser
	// Stdin is the receiver's input; nil for a sender.
	Stdin() io.WriteCloser
	// Wait waits for the end: the exit status (-1 when killed or stopped),
	// the end of what it printed on stderr, and err when it could not be
	// waited for.
	Wait() (code int, stderr string, err error)
}

// Side says which end of a pipe a command is.
type Side int

const (
	// Sender writes the stream on its stdout.
	Sender Side = iota
	// Receiver reads the stream on its stdin.
	Receiver
)

// Exec runs the commands of a replication. HostExec runs the real
// programs; FakeExec plays them on the fake host.
type Exec interface {
	// Output runs c to its end. A non-zero exit is not an error; err is
	// set when it could not be run, timed out or was stopped.
	Output(ctx context.Context, c Cmd, timeout time.Duration) (Out, error)
	// Start starts one end of a pipe. Stopping ctx stops it.
	Start(ctx context.Context, c Cmd, side Side) (Proc, error)
}

const (
	maxStdout = 8 << 20
	maxStderr = 16 << 10
	// stopGrace is how long a stopped program has between SIGTERM and
	// SIGKILL.
	stopGrace = 20 * time.Second
)

// HostExec runs the real programs, by absolute path from the fixed system
// directories, each checked by CheckCommand first, in a session of its
// own, with LC_ALL=C, a fixed PATH and a HOME that holds nothing (ssh
// reads no file but diskyard's own: SSHOptions).
type HostExec struct {
	Keys Keys
}

func (h HostExec) command(ctx context.Context, c Cmd) (*exec.Cmd, error) {
	if err := CheckCommand(c, h.Keys); err != nil {
		return nil, err
	}
	p := system.ReplToolPath(c.Tool)
	if p == "" {
		return nil, fmt.Errorf("%s is not installed on this server", c.Tool)
	}
	cmd := exec.CommandContext(ctx, p, c.Args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/nonexistent"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	return cmd, nil
}

// tail keeps the first max bytes written to it, without failing a write.
type tail struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if room := t.max - t.buf.Len(); room > 0 {
		t.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}

func exitCode(err error) (int, error) {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ee.ExitCode() < 0 {
			return -1, nil
		}
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// Output runs c to its end.
func (h HostExec) Output(ctx context.Context, c Cmd, timeout time.Duration) (Out, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd, err := h.command(ctx, c)
	if err != nil {
		return Out{Code: -1}, err
	}
	out, errs := &tail{max: maxStdout}, &tail{max: maxStderr}
	cmd.Stdout, cmd.Stderr = out, errs
	err = cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // anything left of its group
	}
	res := Out{Stdout: out.String(), Stderr: strings.TrimSpace(errs.String())}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return Out{Code: -1, Stderr: res.Stderr}, fmt.Errorf("%s did not finish within %s", c.Tool, timeout)
	case ctx.Err() != nil:
		return Out{Code: -1, Stderr: res.Stderr}, fmt.Errorf("%s was stopped", c.Tool)
	}
	res.Code, err = exitCode(err)
	return res, err
}

type hostProc struct {
	cmd  *exec.Cmd
	out  io.ReadCloser
	in   io.WriteCloser
	errs *tail
}

func (p *hostProc) Stdout() io.ReadCloser { return p.out }
func (p *hostProc) Stdin() io.WriteCloser { return p.in }

func (p *hostProc) Wait() (int, string, error) {
	err := p.cmd.Wait()
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	code, err := exitCode(err)
	return code, strings.TrimSpace(p.errs.String()), err
}

// Start starts one end of a pipe.
func (h HostExec) Start(ctx context.Context, c Cmd, side Side) (Proc, error) {
	cmd, err := h.command(ctx, c)
	if err != nil {
		return nil, err
	}
	p := &hostProc{cmd: cmd, errs: &tail{max: maxStderr}}
	cmd.Stderr = p.errs
	if side == Sender {
		if p.out, err = cmd.StdoutPipe(); err != nil {
			return nil, err
		}
	} else if p.in, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("could not start %s: %w", c.Tool, err)
	}
	return p, nil
}

// PipeResult is how a pipe ended.
type PipeResult struct {
	// Bytes is how many bytes went through.
	Bytes int64
	// SendCode and RecvCode are the two exit statuses (-1: killed,
	// stopped or never started); SendErr and RecvErr the end of each one's
	// stderr.
	SendCode, RecvCode int
	SendErr, RecvErr   string
	// CopyErr is a failure of the copy between them, "" when none.
	CopyErr string
	// Stopped is set when ctx was stopped (the unit was stopped).
	Stopped bool
}

// OK reports whether both ends exited 0 and the copy had no error.
func (r PipeResult) OK() bool {
	return !r.Stopped && r.SendCode == 0 && r.RecvCode == 0 && r.CopyErr == ""
}

// pipeChunk is the most the copy moves at a time.
const pipeChunk = 128 << 10

// Pipe runs send | recv with the copy between them in Go: both started,
// the sender's output copied to the receiver's input and counted, at most
// limitKiB KiB a second when limitKiB is above 0, progress called with the
// running total at most every half second. When the receiver stops
// reading, the sender's output is closed so it ends too; when ctx is
// stopped both are stopped. Both exit statuses and both stderrs are kept.
func Pipe(ctx context.Context, x Exec, send, recv Cmd, limitKiB int, progress func(n int64)) (PipeResult, error) {
	res := PipeResult{SendCode: -1, RecvCode: -1}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r, err := x.Start(ctx, recv, Receiver)
	if err != nil {
		return res, err
	}
	s, err := x.Start(ctx, send, Sender)
	if err != nil {
		_ = r.Stdin().Close()
		cancel()
		res.RecvCode, res.RecvErr, _ = r.Wait()
		return res, err
	}
	out, in := s.Stdout(), r.Stdin()
	var lim *limiter
	if limitKiB > 0 {
		lim = &limiter{rate: float64(limitKiB) * 1024, start: time.Now()}
	}
	chunk := pipeChunk
	if lim != nil {
		// Small enough that the limit is smooth: a tenth of a second.
		chunk = max(4096, min(pipeChunk, limitKiB*1024/10))
	}
	buf := make([]byte, chunk)
	lastReport := time.Time{}
	for {
		n, rerr := out.Read(buf)
		if n > 0 {
			if _, werr := in.Write(buf[:n]); werr != nil {
				if ctx.Err() == nil {
					res.CopyErr = "the receiving side stopped reading: " + werr.Error()
				}
				break
			}
			res.Bytes += int64(n)
			if progress != nil && time.Since(lastReport) >= 500*time.Millisecond {
				progress(res.Bytes)
				lastReport = time.Now()
			}
			if lim != nil && !lim.wait(ctx, res.Bytes) {
				break
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if ctx.Err() == nil {
				res.CopyErr = "reading the sending side failed: " + rerr.Error()
			}
			break
		}
	}
	if ctx.Err() != nil {
		res.Stopped = true
	}
	// The receiver sees the end of the stream; a sender still writing
	// (the receiver died) gets a broken pipe.
	_ = in.Close()
	_ = out.Close()
	type ended struct {
		code   int
		stderr string
	}
	sendDone := make(chan ended, 1)
	go func() {
		c, e, _ := s.Wait()
		sendDone <- ended{c, e}
	}()
	res.RecvCode, res.RecvErr, _ = r.Wait()
	if res.RecvCode != 0 {
		// A receiver that failed leaves nothing to wait for on the other
		// side: stop the sender rather than hang on it.
		select {
		case e := <-sendDone:
			res.SendCode, res.SendErr = e.code, e.stderr
		case <-time.After(5 * time.Second):
			cancel()
			e := <-sendDone
			res.SendCode, res.SendErr = e.code, e.stderr
		}
	} else {
		e := <-sendDone
		res.SendCode, res.SendErr = e.code, e.stderr
	}
	if progress != nil {
		progress(res.Bytes)
	}
	return res, nil
}

// limiter keeps an average rate since start.
type limiter struct {
	rate  float64
	start time.Time
}

// wait sleeps until total bytes are within the rate; false when ctx was
// stopped meanwhile.
func (l *limiter) wait(ctx context.Context, total int64) bool {
	due := l.start.Add(time.Duration(float64(total) / l.rate * float64(time.Second)))
	d := time.Until(due)
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
