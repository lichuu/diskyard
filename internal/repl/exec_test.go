package repl

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"
)

// scripted is an Exec whose sender writes size bytes then exits with
// sendCode, and whose receiver reads up to readMax bytes then exits with
// recvCode. Both end when ctx is stopped, with -1.
type scripted struct {
	size     int
	sendCode int
	readMax  int
	recvCode int
	mu       sync.Mutex
	got      bytes.Buffer
}

type sproc struct {
	out  io.ReadCloser
	in   io.WriteCloser
	done chan struct{}
	code int
	errs string
}

func (p *sproc) Stdout() io.ReadCloser { return p.out }
func (p *sproc) Stdin() io.WriteCloser { return p.in }
func (p *sproc) Wait() (int, string, error) {
	<-p.done
	return p.code, p.errs, nil
}

func (s *scripted) Output(context.Context, Cmd, time.Duration) (Out, error) { return Out{}, nil }

func (s *scripted) Start(ctx context.Context, c Cmd, side Side) (Proc, error) {
	p := &sproc{done: make(chan struct{})}
	pr, pw := io.Pipe()
	if side == Sender {
		p.out = pr
		go func() {
			defer close(p.done)
			buf := bytes.Repeat([]byte{'x'}, 1024)
			for left := s.size; left > 0; left -= len(buf) {
				if ctx.Err() != nil {
					p.code = -1
					_ = pw.CloseWithError(ctx.Err())
					return
				}
				if _, err := pw.Write(buf[:min(len(buf), left)]); err != nil {
					p.code, p.errs = 1, "send: broken pipe"
					return
				}
			}
			_ = pw.Close()
			p.code = s.sendCode
			if s.sendCode != 0 {
				p.errs = "send: failed"
			}
		}()
		return p, nil
	}
	p.in = pw
	go func() {
		defer close(p.done)
		defer func() { _ = pr.Close() }()
		buf := make([]byte, 512)
		n := 0
		for s.readMax < 0 || n < s.readMax {
			k, err := pr.Read(buf)
			s.mu.Lock()
			s.got.Write(buf[:k])
			s.mu.Unlock()
			n += k
			if err != nil {
				break
			}
			if ctx.Err() != nil {
				p.code = -1
				return
			}
		}
		p.code = s.recvCode
		if s.recvCode != 0 {
			p.errs = "receive: refused"
		}
	}()
	return p, nil
}

func TestPipeBothOK(t *testing.T) {
	x := &scripted{size: 300 << 10, readMax: -1}
	var last int64
	res, err := Pipe(context.Background(), x, Cmd{}, Cmd{}, 0, func(n int64) { last = n })
	if err != nil || !res.OK() || res.Bytes != 300<<10 || last != res.Bytes || x.got.Len() != 300<<10 {
		t.Fatalf("%+v %v last %d got %d", res, err, last, x.got.Len())
	}
}

func TestPipeSenderFails(t *testing.T) {
	x := &scripted{size: 10 << 10, sendCode: 1, readMax: -1}
	res, err := Pipe(context.Background(), x, Cmd{}, Cmd{}, 0, nil)
	if err != nil || res.OK() || res.SendCode != 1 || res.RecvCode != 0 || res.SendErr != "send: failed" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestPipeReceiverFails(t *testing.T) {
	// The receiver gives up early: the sender must not hang, and both
	// statuses are kept.
	x := &scripted{size: 4 << 20, readMax: 4096, recvCode: 1}
	done := make(chan struct{})
	var res PipeResult
	go func() {
		res, _ = Pipe(context.Background(), x, Cmd{}, Cmd{}, 0, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the pipe hung on a sender whose receiver died")
	}
	if res.OK() || res.RecvCode != 1 || res.RecvErr != "receive: refused" || res.SendCode == 0 {
		t.Fatalf("%+v", res)
	}
}

func TestPipeStopMidStream(t *testing.T) {
	x := &scripted{size: 1 << 30, readMax: -1}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	done := make(chan PipeResult, 1)
	go func() {
		res, _ := Pipe(ctx, x, Cmd{}, Cmd{}, 0, nil)
		done <- res
	}()
	select {
	case res := <-done:
		if !res.Stopped || res.OK() || res.Bytes == 0 || res.Bytes >= 1<<30 {
			t.Fatalf("%+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stopped pipe did not end")
	}
}

func TestPipeRateLimit(t *testing.T) {
	x := &scripted{size: 40 << 10, readMax: -1}
	start := time.Now()
	res, err := Pipe(context.Background(), x, Cmd{}, Cmd{}, 20, nil)
	took := time.Since(start)
	if err != nil || !res.OK() {
		t.Fatalf("%+v %v", res, err)
	}
	// 40 KiB at 20 KiB a second: about two seconds, never much less.
	if took < 1800*time.Millisecond || took > 6*time.Second {
		t.Errorf("40 KiB at 20 KiB/s took %s", took)
	}
}
