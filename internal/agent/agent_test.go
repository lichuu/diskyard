package agent_test

import (
	"context"
	"os"
	"path/filepath"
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
