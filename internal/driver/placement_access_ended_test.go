package driver

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

// withoutFirstThread starts a program that holds f open and whose first thread has ended.
func withoutFirstThread(t *testing.T, f string) (cmd *exec.Cmd, pid string) {
	t.Helper()
	cmd = exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "DISKYARD_TEST_HOLD="+f, "GOMAXPROCS=4")
	mustOK(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	pid = strconv.Itoa(cmd.Process.Pid)
	for i := 0; ; i++ {
		stat, _ := os.ReadFile("/proc/" + pid + "/stat")
		if strings.Contains(string(stat), ") Z ") {
			return cmd, pid
		}
		if i == 1000 {
			t.Fatalf("its first thread goes on: %s", stat)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAccessProcessWithoutItsFirstThread(t *testing.T) {
	target := t.TempDir()
	f := filepath.Join(target, "held.bin")
	writeFiles(t, f)
	cmd, pid := withoutFirstThread(t, f)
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

func TestBusyFilesOfAProcessWithoutItsFirstThread(t *testing.T) {
	f := filepath.Join(t.TempDir(), "held.bin")
	writeFiles(t, f)
	_, pid := withoutFirstThread(t, f)
	busy, err := busyPlacementFiles(t.Context(), []string{"/proc/" + pid + "/fd"}, nil)
	mustOK(t, err)
	var st unix.Stat_t
	mustOK(t, unix.Stat(f, &st))
	if busy[fileKey{uint64(st.Dev), st.Ino}] != "open" {
		t.Fatalf("%s is held open and was not seen: %v", f, busy)
	}
}

// On many kernels only root may list the files of a first thread that has
// ended. That matters no more than an empty list; for a program that goes on
// it does.
func TestBusyFilesWithAnUnreadableFirstThread(t *testing.T) {
	const running, exiting, zombie = "S 1 7 7 0 -1 4194304", "R 1 7 7 0 -1 4194308", "Z 1 7 7 0 -1 4194308"
	for name, tc := range map[string]struct {
		first           string
		empty           bool // the list can be read and has nothing
		wantErr, wantIt bool
	}{
		"ended, unreadable":        {first: zombie, wantIt: true},
		"ended, empty":             {first: zombie, empty: true, wantIt: true},
		"about to end, unreadable": {first: exiting, wantIt: true},
		"about to end, empty":      {first: exiting, empty: true, wantIt: true},
		"goes on, unreadable":      {first: running, wantErr: true},
		"goes on, empty":           {first: running, empty: true},
	} {
		t.Run(name, func(t *testing.T) {
			if !tc.empty && os.Geteuid() == 0 {
				t.Skip("root may read everything")
			}
			held := filepath.Join(t.TempDir(), "held.bin")
			writeFiles(t, held)
			proc := filepath.Join(t.TempDir(), "7")
			for thread, state := range map[string]string{"": tc.first, "task/7": tc.first, "task/8": running} {
				dir := filepath.Join(proc, thread)
				fd := filepath.Join(dir, "fd")
				mustOK(t, os.MkdirAll(fd, 0o755))
				mustOK(t, os.WriteFile(dir+"/stat", []byte("7 (a (b) Z c) "+state+" 0 0\n"), 0o644))
				if thread == "task/8" {
					mustOK(t, os.Symlink(held, fd+"/3"))
				} else if !tc.empty {
					mustOK(t, os.Chmod(fd, 0))
					t.Cleanup(func() { _ = os.Chmod(fd, 0o755) })
				}
			}
			busy, err := busyPlacementFiles(t.Context(), []string{proc + "/fd"}, nil)
			if (err != nil) != tc.wantErr || (len(busy) == 1) != tc.wantIt {
				t.Fatalf("got %v, %v", busy, err)
			}
		})
	}
}

// What was there when it was listed can be gone when it is read: a program that ended (the
// kernel says "no such process" for a moment) and a loop device that was detached.
func TestBusyFilesWhileThingsGoAway(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	mustOK(t, cmd.Start())
	dir, err := unix.Open("/proc/"+strconv.Itoa(cmd.Process.Pid), unix.O_PATH, 0)
	mustOK(t, err)
	defer unix.Close(dir)
	mustOK(t, cmd.Process.Kill())
	_ = cmd.Wait()
	fds := "/proc/self/fd/" + strconv.Itoa(dir) + "/fd"
	if _, err := os.ReadDir(fds); !errors.Is(err, unix.ESRCH) {
		t.Fatalf("this kernel answers otherwise: %v", err)
	}
	if busy, err := busyPlacementFiles(t.Context(), []string{fds}, []string{t.TempDir() + "/backing_file"}); err != nil || len(busy) != 0 {
		t.Fatalf("want nothing held and no error, got %v, %v", busy, err)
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
