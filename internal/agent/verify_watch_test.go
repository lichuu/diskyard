package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// backupSpyHost records what reaches the privileged host after the agent's
// policy check.
type backupSpyHost struct {
	*driver.MockHost
	mu      sync.Mutex
	verify  []string
	watch   []string
	lastPW  string
	lastMax int
	engine  string
}

func (h *backupSpyHost) VerifyBackup(ctx context.Context, repo string, creds domain.RepoCredentials, engine, subset string, random bool, maxMB int, logOut io.Writer) (string, error) {
	h.mu.Lock()
	h.verify = append(h.verify, repo)
	h.lastPW, h.lastMax, h.engine = creds.Password, maxMB, engine
	h.mu.Unlock()
	return h.MockHost.VerifyBackup(ctx, repo, creds, engine, subset, random, maxMB, logOut)
}

func (h *backupSpyHost) WatchExternalBackup(ctx context.Context, tool, repo string, creds domain.RepoCredentials, namespace, engine string) (string, error) {
	h.mu.Lock()
	h.watch = append(h.watch, tool+" "+repo)
	h.lastPW = creds.Password
	h.mu.Unlock()
	return h.MockHost.WatchExternalBackup(ctx, tool, repo, creds, namespace, engine)
}

func (h *backupSpyHost) snapshot() (verify, watch []string, pw string, maxMB int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.verify...), append([]string(nil), h.watch...), h.lastPW, h.lastMax
}

func startBackupAgent(t *testing.T, host *backupSpyHost, roots []string) *Client {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &Server{
		Host:        host,
		AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true},
		Policy:      Policy{ShareRoots: roots},
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	t.Cleanup(func() { cancel(); <-errCh })
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket %s did not appear", sock)
		}
		time.Sleep(15 * time.Millisecond)
	}
	return NewClient(sock)
}

func TestVerifyAndWatchOverPeerCredSocket(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "backups"), 0o700); err != nil {
		t.Fatal(err)
	}
	spy := &backupSpyHost{MockHost: driver.NewMock()}
	cli := startBackupAgent(t, spy, []string{root})
	ctx := context.Background()
	repo := filepath.Join(root, "backups", "restic")

	var logBuf bytes.Buffer
	sum, err := cli.VerifyBackup(ctx, repo, domain.RepoCredentials{Password: "pw-1"}, "", "5%", true, 25, &logBuf)
	if err != nil || !strings.HasPrefix(sum, "Verified repo integrity + test-restored ") {
		t.Fatalf("verify over socket: %q, %v", sum, err)
	}
	if !strings.Contains(logBuf.String(), "no errors were found") {
		t.Fatalf("agent log not relayed to caller: %q", logBuf.String())
	}
	if _, _, pw, maxMB := spy.snapshot(); pw != "pw-1" || maxMB != 25 {
		t.Fatalf("host got password=%q maxMB=%d", pw, maxMB)
	}
	// The engine crosses the socket; restic stays the default.
	if spy.engine != "" {
		t.Fatalf("host got engine %q", spy.engine)
	}
	if _, err := cli.VerifyBackup(ctx, repo, domain.RepoCredentials{Password: "pw-1"}, "rustic", "", false, 0, nil); err != nil || spy.engine != "rustic" {
		t.Fatalf("verify with rustic: engine %q, %v", spy.engine, err)
	}
	if _, err := cli.VerifyBackup(ctx, repo, domain.RepoCredentials{Password: "pw-1"}, "borg", "", false, 0, nil); err == nil {
		t.Fatal("an unknown engine was accepted")
	}

	for _, tool := range []string{"restic", "borg", "kopia", "pbs"} {
		repo := filepath.Join(root, "backups", tool)
		if tool == "pbs" {
			repo = "backup@pbs@pbs.local:8007:nas"
		}
		out, err := cli.WatchExternalBackup(ctx, tool, repo, domain.RepoCredentials{Password: "pw-2"}, "", "")
		if err != nil || !json.Valid([]byte(out)) {
			t.Fatalf("watch %s over socket: %q, %v", tool, out, err)
		}
	}
	if _, watch, pw, _ := spy.snapshot(); len(watch) != 4 || pw != "pw-2" {
		t.Fatalf("host watch calls = %q (password %q)", watch, pw)
	}
}

func TestVerifyAndWatchRejectLocalReposOutsideShareRoots(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink("/etc", filepath.Join(root, "etc-link")); err != nil {
		t.Fatal(err)
	}
	spy := &backupSpyHost{MockHost: driver.NewMock()}
	cli := startBackupAgent(t, spy, []string{root})
	ctx := context.Background()

	verifyDenied := []string{
		"/etc",
		"/root/.ssh",
		"local:/etc",
		"local:relative/repo",
		"relative/repo",
		"repo",
		root + "/../etc",
		filepath.Join(root, "etc-link"),
		"rclone::local:/etc",
		"rclone:/etc",
		"rclone:local:/etc",
	}
	for _, repo := range verifyDenied {
		if _, err := cli.VerifyBackup(ctx, repo, domain.RepoCredentials{Password: "pw"}, "", "", true, 0, nil); err == nil {
			t.Fatalf("verify of %q must be rejected", repo)
		}
	}
	watchDenied := map[string][]string{
		"restic": {"/etc", "local:/root", "srv/backups"},
		"borg":   {"/etc/shadow", "file:///root/borg", "../borg"},
		"kopia":  {"/etc/shadow", "/root/.config/kopia/repository.config", "kopia.config"},
		"pbs":    {"/etc/shadow"},
		"tar":    {root + "/x"},
	}
	for tool, repos := range watchDenied {
		for _, repo := range repos {
			if _, err := cli.WatchExternalBackup(ctx, tool, repo, domain.RepoCredentials{Password: "pw"}, "", ""); err == nil {
				t.Fatalf("watch %s of %q must be rejected", tool, repo)
			}
		}
	}
	if verify, watch, _, _ := spy.snapshot(); len(verify) != 0 || len(watch) != 0 {
		t.Fatalf("rejected requests reached the host: verify=%q watch=%q", verify, watch)
	}
}

func TestCheckBackupRepoPolicyAllowsRemoteRepos(t *testing.T) {
	s := &Server{Policy: Policy{ShareRoots: []string{"/srv", "/mnt"}}}
	allowed := map[string][]string{
		"restic": {
			"/srv/backups/restic", "local:/mnt/usb/restic",
			"s3:s3.amazonaws.com/bucket", "b2:bucket:path", "azure:container:/", "gs:bucket:/",
			"swift:container:/", "rest:https://user:pw@backup.local:8000/nas", "sftp:user@host:/srv/restic",
			"rclone:offsite:bucket/restic",
		},
		"borg":  {"/srv/borg", "file:///mnt/borg", "ssh://user@host:22/./repo", "user@host:repo", "backup.example.com:/data/borg"},
		"kopia": {"default", "/srv/kopia/repository.config"},
		"pbs":   {"nas", "backup@pbs@pbs.local:8007:nas", "root@pam@[fd00::1]:store"},
	}
	for tool, repos := range allowed {
		for _, repo := range repos {
			if err := s.checkBackupRepoPolicy(tool, repo); err != nil {
				t.Errorf("%s %q should be allowed: %v", tool, repo, err)
			}
		}
	}
	denied := map[string][]string{
		"restic": {"", "-o=x", "/srv\n/x", "/etc", "local:/etc", "foo:bar", "/srvx/repo",
			// Rustic's own address forms, and rclone reaching this machine.
			"opendal:fs", "opendal:fs:/etc", "opendal:sftp", "rclone:/etc", "rclone:local:/etc", "rclone:LOCAL:/etc", "rclone::local:/etc", "rclone::sftp,host=x:/etc", "rclone:nas,type=local:/etc"},
		"borg":  {"/etc", "file:///etc", "./repo"},
		"kopia": {"/etc/kopia.config", "relative.config"},
		"pbs":   {"host:/etc"},
	}
	for tool, repos := range denied {
		for _, repo := range repos {
			if err := s.checkBackupRepoPolicy(tool, repo); err == nil {
				t.Errorf("%s %q should be denied", tool, repo)
			}
		}
	}
}

func TestBackupPolicyHidesRefusedLogins(t *testing.T) {
	s := &Server{Policy: Policy{ShareRoots: []string{"/srv"}}}
	for _, repo := range []string{"s4:https://user:password@host/r", "local:/etc/https://user:password@host/r", "rclone:/https://user:password@host/r"} {
		if err := s.checkBackupRepoPolicy("restic", repo); err == nil || strings.Contains(err.Error(), "password") {
			t.Errorf("refusal of %q: %v", repo, err)
		}
	}
}
