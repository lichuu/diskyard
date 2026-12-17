package agent_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/agent"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/lockfile"
)

// slowHost runs a long backup and restore: they print a line, then wait for
// release or for their context to end.
type slowHost struct {
	*driver.MockHost
	release  chan struct{}
	started  chan struct{}
	canceled chan struct{}
}

func (h *slowHost) slow(ctx context.Context, logOut io.Writer, what string) (string, error) {
	_, _ = io.WriteString(logOut, what+" 10% done\n")
	close(h.started)
	select {
	case <-ctx.Done():
		close(h.canceled)
		return "", ctx.Err()
	case <-h.release:
	}
	_, _ = io.WriteString(logOut, what+" 100% done\n")
	return what + " finished", nil
}

func (h *slowHost) RunResticBackup(ctx context.Context, _ domain.ResticBackupRequest, logOut io.Writer) (domain.ResticBackupResult, error) {
	sum, err := h.slow(ctx, logOut, "backup")
	return domain.ResticBackupResult{Summary: sum}, err
}

func (h *slowHost) RestoreBackup(ctx context.Context, _ domain.BackupRestoreRequest, _ domain.RepoCredentials, logOut io.Writer) (string, error) {
	return h.slow(ctx, logOut, "restore")
}

func startSlowAgent(t *testing.T) (*agent.Client, *slowHost, string) {
	t.Helper()
	root := t.TempDir()
	h := &slowHost{MockHost: driver.NewMock(), release: make(chan struct{}), started: make(chan struct{}), canceled: make(chan struct{})}
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &agent.Server{Host: h, AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true}, Policy: agent.Policy{ShareRoots: []string{root}}}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	t.Cleanup(func() { cancel(); <-errCh })
	waitSocket(t, sock)
	return agent.NewClient(sock), h, root
}

// lockedBuf is a log the test reads while the client writes it.
type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The web service's request for a backup goes away (it stopped, crashed or
// canceled the run): the agent stops the backup instead of letting it run
// on with nobody to record it, or to keep a second run of the job out.
func TestAgentStopsARunWhoseRequesterWentAway(t *testing.T) {
	cli, h, root := startSlowAgent(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := cli.RunResticBackup(ctx, domain.ResticBackupRequest{JobID: "job", Repo: filepath.Join(root, "repo"), Paths: []string{root}}, io.Discard)
		done <- err
	}()
	<-h.started
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a canceled call reported success")
	}
	select {
	case <-h.canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("the agent kept running the backup after its requester went away")
	}
}

// A run's output reaches the caller while the run is going, not only when
// it ends, for backups and restores alike.
func TestAgentStreamsRunOutputWhileItRuns(t *testing.T) {
	for _, what := range []string{"backup", "restore"} {
		t.Run(what, func(t *testing.T) {
			cli, h, root := startSlowAgent(t)
			var log lockedBuf
			type result struct {
				summary string
				err     error
			}
			done := make(chan result, 1)
			go func() {
				var r result
				if what == "backup" {
					res, err := cli.RunResticBackup(context.Background(), domain.ResticBackupRequest{JobID: "job", Repo: filepath.Join(root, "repo"), Paths: []string{root}}, &log)
					r.summary, r.err = res.Summary, err
				} else {
					r.summary, r.err = cli.RestoreBackup(context.Background(), domain.BackupRestoreRequest{Repo: filepath.Join(root, "repo"), SnapshotID: "a1b2c3d4", TargetDir: root}, domain.RepoCredentials{}, &log)
				}
				done <- r
			}()
			<-h.started
			deadline := time.Now().Add(3 * time.Second)
			for !strings.Contains(log.String(), "10% done") {
				if time.Now().After(deadline) {
					close(h.release)
					t.Fatalf("no output while the %s runs (got %q)", what, log.String())
				}
				time.Sleep(10 * time.Millisecond)
			}
			close(h.release)
			r := <-done
			if r.err != nil || r.summary != what+" finished" {
				t.Fatalf("result = %q, %v", r.summary, r.err)
			}
			if got := log.String(); got != what+" 10% done\n"+what+" 100% done\n" {
				t.Fatalf("log = %q", got)
			}
		})
	}
}

// A run that fails still returns its error, after its output.
func TestAgentStreamedRunReportsItsError(t *testing.T) {
	cli, _, root := startSlowAgent(t)
	var log lockedBuf
	_, err := cli.RunResticBackup(context.Background(), domain.ResticBackupRequest{JobID: "job", Repo: filepath.Join(root, "repo"), Paths: []string{"/etc"}}, &log)
	if err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("a refused backup = %v", err)
	}
}

// lingeringHost's backup takes a while to stop once asked, as restic does
// while it removes its lock.
type lingeringHost struct {
	*driver.MockHost
	mu      sync.Mutex
	active  int
	most    int
	started chan string
}

func (h *lingeringHost) RunResticBackup(ctx context.Context, req domain.ResticBackupRequest, _ io.Writer) (domain.ResticBackupResult, error) {
	h.mu.Lock()
	h.active++
	h.most = max(h.most, h.active)
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.active--
		h.mu.Unlock()
	}()
	h.started <- req.JobID
	if req.JobID == "first" {
		<-ctx.Done()
		time.Sleep(300 * time.Millisecond) // still stopping
		return domain.ResticBackupResult{}, ctx.Err()
	}
	return domain.ResticBackupResult{Summary: "second done"}, nil
}

// A run to a destination does not start while the previous run to it is
// still stopping, e.g. right after the web service restarted.
func TestAgentRunsToOneDestinationDoNotOverlap(t *testing.T) {
	root := t.TempDir()
	h := &lingeringHost{MockHost: driver.NewMock(), started: make(chan string, 2)}
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &agent.Server{Host: h, AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true}, Policy: agent.Policy{ShareRoots: []string{root}}}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	t.Cleanup(func() { cancel(); <-errCh })
	waitSocket(t, sock)
	cli := agent.NewClient(sock)

	firstCtx, stopFirst := context.WithCancel(context.Background())
	go func() {
		_, _ = cli.RunResticBackup(firstCtx, domain.ResticBackupRequest{JobID: "first", Repo: filepath.Join(root, "repo"), Paths: []string{root}}, io.Discard)
	}()
	<-h.started
	stopFirst()
	var log lockedBuf
	res, err := cli.RunResticBackup(context.Background(), domain.ResticBackupRequest{JobID: "second", Repo: "local:" + filepath.Join(root, "repo"), Paths: []string{root}}, &log)
	if err != nil || res.Summary != "second done" {
		t.Fatalf("second run = %q, %v", res.Summary, err)
	}
	h.mu.Lock()
	most := h.most
	h.mu.Unlock()
	if most != 1 {
		t.Fatalf("%d backups to one repository ran at once", most)
	}
}

func (h *lingeringHost) VerifyResticBackup(context.Context, string, domain.RepoCredentials, string, string, bool, int, io.Writer) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.most = max(h.most, h.active+1)
	return "checked", nil
}

// A repository check waits for the backup that is writing to it.
func TestAgentCheckWaitsForTheBackup(t *testing.T) {
	root := t.TempDir()
	h := &lingeringHost{MockHost: driver.NewMock(), started: make(chan string, 1)}
	cli := startAgentAt(t, h, root, filepath.Join(t.TempDir(), "agent.sock"))
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		_, _ = cli.RunResticBackup(ctx, domain.ResticBackupRequest{JobID: "first", Repo: root, Paths: []string{root}}, io.Discard)
	}()
	<-h.started
	stop()
	if sum, err := cli.VerifyResticBackup(context.Background(), root, domain.RepoCredentials{}, "", "", false, 0, io.Discard); err != nil || sum != "checked" {
		t.Fatalf("check = %q, %v", sum, err)
	}
	if h.most != 1 {
		t.Fatal("the check ran beside the backup")
	}
}

// A second agent on the same socket refuses to start and leaves the first
// one answering.
func TestAgentRefusesASecondCopy(t *testing.T) {
	root := t.TempDir()
	sock := filepath.Join(t.TempDir(), "agent.sock")
	cli := startAgentAt(t, driver.NewMock(), root, sock)
	second := &agent.Server{Host: driver.NewMock(), AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true}}
	if err := second.Serve(context.Background(), sock, -1); !errors.Is(err, lockfile.ErrHeld) {
		t.Fatalf("second agent = %v", err)
	}
	if _, err := cli.Status(context.Background(), domain.SystemConfig{}, nil); err != nil {
		t.Fatalf("the first agent stopped answering: %v", err)
	}
}

func startAgentAt(t *testing.T, h driver.Host, root, sock string) *agent.Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	srv := &agent.Server{Host: h, AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true}, Policy: agent.Policy{ShareRoots: []string{root}}}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	t.Cleanup(func() { cancel(); <-errCh })
	waitSocket(t, sock)
	return agent.NewClient(sock)
}
