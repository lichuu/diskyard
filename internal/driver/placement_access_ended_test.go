package driver

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// As a child of TestAccessProcessWithoutItsFirstThread: hold a file and end
// the first thread, on which init runs, while another goes on.
func init() {
	held := os.Getenv("DISKYARD_TEST_HOLD")
	if held == "" {
		return
	}
	f, err := os.Open(held)
	if err != nil {
		panic(err)
	}
	ready := make(chan struct{})
	go func() {
		close(ready)
		time.Sleep(2 * time.Minute)
		_ = f.Close()
		os.Exit(0)
	}()
	<-ready
	_, _, _ = syscall.RawSyscall(syscall.SYS_EXIT, 0, 0, 0)
}

func TestAccessProcessWithoutItsFirstThread(t *testing.T) {
	target := t.TempDir()
	f := filepath.Join(target, "held.bin")
	writeFiles(t, f)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "DISKYARD_TEST_HOLD="+f, "GOMAXPROCS=4")
	mustOK(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	pid := strconv.Itoa(cmd.Process.Pid)
	for i := 0; ; i++ {
		stat, _ := os.ReadFile("/proc/" + pid + "/stat")
		if strings.Contains(string(stat), ") Z ") {
			break
		}
		if i == 1000 {
			t.Fatalf("its first thread goes on: %s", stat)
		}
		time.Sleep(10 * time.Millisecond)
	}
	r := NewAccessObserver().Check(t, target)
	if item := requireItem(t, r.Processes, "process_open", f); item.PID != cmd.Process.Pid {
		t.Fatalf("want pid %s, got %+v", pid, item)
	}
	mustOK(t, cmd.Process.Kill())
	for i := 0; i < 500; i++ { // all threads end, and nobody has reaped it
		if threads, _ := os.ReadDir("/proc/" + pid + "/task"); len(threads) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	r = NewAccessObserver().Check(t, target)
	if len(findItem(r.Processes.Items, "process_open")) != 0 || strings.Contains(r.Processes.Reason+r.Mounts.Reason, "pid "+pid) {
		t.Fatalf("a process that has ended holds nothing: %+v %+v", r.Processes, r.Mounts)
	}
}

// Programs end all the time while the check runs. For a moment the kernel has
// no mounts to show for one; that is no reason to refuse a move.
func TestAccessWhileProgramsEnd(t *testing.T) {
	stop, done := make(chan struct{}), make(chan struct{}, 4)
	for range cap(done) {
		go func() {
			defer func() { done <- struct{}{} }()
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.Command("true").Run()
				}
			}
		}()
	}
	target, o := t.TempDir(), NewAccessObserver()
	for start := time.Now(); time.Since(start) < 2*time.Second; {
		if r := o.Check(t, target); strings.Contains(r.Mounts.Reason, "invalid argument") {
			t.Errorf("a program that ended is in the way: %s", r.Mounts.Reason)
			break
		}
	}
	close(stop)
	for range cap(done) {
		<-done
	}
}
