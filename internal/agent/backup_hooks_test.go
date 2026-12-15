package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/agent"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

func startAgent(t *testing.T, mock *driver.MockHost, policyPath string, policy agent.Policy) *agent.Client {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &agent.Server{Host: mock, AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true}, Policy: policy, PolicyPath: policyPath}
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, sock, -1); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	waitSocket(t, sock)
	return agent.NewClient(sock)
}

// Commands before and after a backup and LVM snapshots run as root: a
// compromised web service must not be able to turn them on, so the agent
// runs them only when its own root-owned policy file says so, read again at
// each use.
func TestAgentRunsBackupHooksAndLVMSnapshotsOnlyWhenItsPolicyAllows(t *testing.T) {
	ctx := context.Background()
	policy := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(policy, []byte(`{"shareRoots":["/srv"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	mock := driver.NewMock()
	mock.AddThinVolume("vg0/vm-101")
	cli := startAgent(t, mock, policy, agent.Policy{ShareRoots: []string{"/srv"}})
	hooks := domain.BackupHooksRequest{JobID: "j1", JobName: "nightly", Commands: [][]string{{"/usr/bin/true"}}}
	srcs := []domain.LVMSnapshotSource{{Volume: "vg0/vm-101"}}

	if err := cli.RunBackupHooks(ctx, hooks, nil); err == nil || !strings.Contains(err.Error(), "allowBackupHooks") {
		t.Fatalf("commands must be refused by default, got %v", err)
	}
	if _, err := cli.MountLVMSnapshots(ctx, "j1", srcs, nil); err == nil || !strings.Contains(err.Error(), "allowLVMSnapshots") {
		t.Fatalf("LVM snapshots must be refused by default, got %v", err)
	}
	if len(mock.BackupHooksRan()) != 0 || len(mock.LVMSnapshots()) != 0 {
		t.Fatal("a refused request reached the host")
	}
	// A backup may not read the default snapshot folder, outside shareRoots.
	dir := domain.LVMSnapshotMountDir("j1", srcs[0])
	if _, err := cli.RunResticBackup(ctx, domain.ResticBackupRequest{JobID: "j1", Repo: "/srv/repo", Paths: []string{dir}}, nil); err == nil {
		t.Fatal("a backup of a folder outside shareRoots that the agent did not mount must be refused")
	}

	// Root turns both on in the policy file; no restart is needed.
	if err := os.WriteFile(policy, []byte(`{"shareRoots":["/srv"],"allowBackupHooks":true,"allowLVMSnapshots":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cli.RunBackupHooks(ctx, hooks, nil); err != nil {
		t.Fatalf("allowed commands: %v", err)
	}
	dirs, err := cli.MountLVMSnapshots(ctx, "j1", srcs, nil)
	if err != nil || len(dirs) != 1 || dirs[0] != dir {
		t.Fatalf("mount: %v %v", dirs, err)
	}
	if _, err := cli.RunResticBackup(ctx, domain.ResticBackupRequest{JobID: "j1", Repo: "/srv/repo", Paths: []string{"/srv/media", dir}}, nil); err != nil {
		t.Fatalf("the backup may read the snapshot the agent mounted: %v", err)
	}
	if err := cli.ReleaseLVMSnapshots(ctx, "j1", srcs, nil); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := cli.RunResticBackup(ctx, domain.ResticBackupRequest{JobID: "j1", Repo: "/srv/repo", Paths: []string{dir}}, nil); err == nil {
		t.Fatal("a released snapshot folder must no longer be readable")
	}

	// Turned off again: no restart needed, and cleanup still works.
	if err := os.WriteFile(policy, []byte(`{"shareRoots":["/srv"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cli.RunBackupHooks(ctx, hooks, nil); err == nil {
		t.Fatal("commands must be refused once the policy turns them off")
	}
	if err := cli.ReleaseLVMSnapshots(ctx, "j1", srcs, nil); err != nil {
		t.Fatalf("cleanup must work whatever the policy: %v", err)
	}
}
