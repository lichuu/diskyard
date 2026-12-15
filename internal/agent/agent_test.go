package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/agent"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

func TestUnixSocketPeerCredEnforcement(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Authorized UID (current test process UID) succeeds
	srv := &agent.Server{
		Host:        driver.NewMock(),
		AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true},
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	waitSocket(t, sock)

	cli := agent.NewClient(sock)
	st, err := cli.Status(ctx, domain.DefaultConfig(), nil)
	if err != nil || st.Hostname == "" {
		t.Fatalf("authorized RPC failed: %+v err=%v", st, err)
	}
	cancel()
	<-errCh

	// 2. Disallowed UID (impossible UID 999999 only) is rejected via SO_PEERCRED
	sock2 := filepath.Join(t.TempDir(), "agent2.sock")
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	srv2 := &agent.Server{
		Host:        driver.NewMock(),
		AllowedUIDs: map[uint32]bool{999999: true},
	}
	go func() { _ = srv2.Serve(ctx2, sock2, -1) }()
	waitSocket(t, sock2)

	cli2 := agent.NewClient(sock2)
	if _, err := cli2.Status(ctx2, domain.DefaultConfig(), nil); err == nil {
		t.Fatal("expected SO_PEERCRED rejection for unauthorized UID")
	}
}

type policySpyHost struct {
	*driver.MockHost
	lastCfg   domain.SystemConfig
	lastRoots []string
}

func (p *policySpyHost) ApplyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	p.lastCfg = cfg
	return p.MockHost.ApplyShares(ctx, cfg, shares)
}

func (p *policySpyHost) CreateFolder(ctx context.Context, roots []string, path, owner, group, mode string) error {
	p.lastRoots = append([]string(nil), roots...)
	return p.MockHost.CreateFolder(ctx, roots, path, owner, group, mode)
}

func TestAgentEnforcesRootOwnedPolicyOverCallerParams(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "policy.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	spy := &policySpyHost{MockHost: driver.NewMock()}
	srv := &agent.Server{
		Host:        spy,
		AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true},
		Policy: agent.Policy{
			ShareRoots:   []string{"/srv", "/mnt"},
			SambaMain:    "/etc/samba/smb.conf",
			SambaInclude: "/etc/samba/diskyard.conf",
			NFSExports:   "/etc/exports.d/diskyard.exports",
		},
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	waitSocket(t, sock)
	defer func() { cancel(); <-errCh }()

	cli := agent.NewClient(sock)

	// 1. Compromised web process tries to redirect SambaInclude to /etc/cron.d/pwn and widen ShareRoots to "/"
	maliciousCfg := domain.SystemConfig{
		ShareRoots:   []string{"/"},
		SambaMain:    "/etc/shadow",
		SambaInclude: "/etc/cron.d/pwn",
		NFSExports:   "/etc/sudoers.d/pwn",
	}
	if _, err := cli.ApplyShares(ctx, maliciousCfg, nil); err != nil {
		t.Fatalf("ApplyShares: %v", err)
	}
	if spy.lastCfg.SambaInclude != "/etc/samba/diskyard.conf" || spy.lastCfg.NFSExports != "/etc/exports.d/diskyard.exports" {
		t.Fatalf("agent failed to override caller paths: got %+v", spy.lastCfg)
	}
	if len(spy.lastCfg.ShareRoots) != 2 || spy.lastCfg.ShareRoots[0] != "/srv" {
		t.Fatalf("agent failed to override caller ShareRoots: got %+v", spy.lastCfg.ShareRoots)
	}

	// 2. Compromised web process tries to create/chmod folder outside policy roots
	if err := cli.CreateFolder(ctx, []string{"/"}, "/etc/pwn", "root", "root", "0777"); err == nil {
		t.Fatal("expected CreateFolder outside policy roots to fail")
	}
	// Inside them, the driver still gets the policy's roots, not the caller's.
	_ = cli.CreateFolder(ctx, []string{"/"}, "/srv/new", "root", "root", "0777")
	if len(spy.lastRoots) != 2 || spy.lastRoots[0] != "/srv" {
		t.Fatalf("agent failed to enforce roots on CreateFolder: %+v", spy.lastRoots)
	}

	// 3. Compromised web process tries to mount remote share over /etc/cron.d
	err := cli.MountRemote(ctx, domain.RemoteMount{
		ID: "m1", Name: "evil", Protocol: "nfs", Source: "10.0.0.1:/x", Mountpoint: "/etc/cron.d",
	}, "")
	if err == nil {
		t.Fatal("expected MountRemote outside policy shareRoots to be rejected")
	}

	// 4. Compromised web process tries to restore backup into /etc/cron.d or back up /etc/shadow
	if _, err := cli.RestoreBackup(ctx, domain.BackupRestoreRequest{
		Repo: "/srv/backups/repo", SnapshotID: "latest", TargetDir: "/etc/cron.d",
	}, domain.RepoCredentials{Password: "pw"}, nil); err == nil {
		t.Fatal("expected RestoreBackup outside policy roots to be rejected")
	}
	if _, err := cli.RunResticBackup(ctx, domain.ResticBackupRequest{JobID: "j1", Repo: "/srv/backups/repo", Creds: domain.RepoCredentials{Password: "pw"}, Paths: []string{"/etc/shadow"}, KeepDaily: 1}, nil); err == nil {
		t.Fatal("expected RunResticBackup on /etc/shadow to be rejected")
	}

	// 5. The source check answers inside the share roots only, and carries
	// the host's answer and the mirror mode across the socket.
	if _, err := cli.InspectSource(ctx, "/etc/ssh"); err == nil {
		t.Fatal("expected InspectSource outside policy roots to be rejected")
	}
	spy.SetSourceState("/srv/media", domain.SourceState{Exists: true, IsDir: true, Empty: true, MountPoint: "/", Problem: "not mounted"})
	if st, err := cli.InspectSource(ctx, "/srv/media"); err != nil || !st.Empty || st.MountPoint != "/" || st.Problem != "not mounted" || st.Path != "/srv/media" {
		t.Fatalf("InspectSource over the socket: %+v %v", st, err)
	}
	var log strings.Builder
	if _, err := cli.RunCloudMirror(ctx, domain.CloudMirrorRequest{SrcPath: "/srv/media", RemoteName: "b2-offsite", DestPath: "m", Mode: domain.MirrorModeSync, MaxDelete: 3}, &log); err != nil || !strings.Contains(log.String(), "rclone sync") {
		t.Fatalf("mirror mode lost over the socket: %v %s", err, log.String())
	}

	// 6. The placement pool read answers inside the policy roots only, and
	// carries the host's stable pool id across the socket.
	if _, err := cli.PlacementPoolID(ctx, "/etc/shadow"); err == nil {
		t.Fatal("expected PlacementPoolID outside policy roots to be rejected")
	}
	if id, err := cli.PlacementPoolID(ctx, "/mnt/disk1/x"); err != nil || id == "" {
		t.Fatalf("PlacementPoolID over the socket: %q %v", id, err)
	}
}

func waitSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("socket %s did not appear", path)
}
