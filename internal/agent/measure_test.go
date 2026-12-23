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

// A measurement crosses the socket with its unknowns, and a repository
// outside the agent's own folders is refused.
func TestMeasureRepositoryThroughTheAgent(t *testing.T) {
	root := t.TempDir()
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &agent.Server{Host: driver.NewMock(), AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true}, Policy: agent.Policy{ShareRoots: []string{root}}}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	t.Cleanup(func() { cancel(); <-errCh })
	waitSocket(t, sock)
	cli := agent.NewClient(sock)

	size, err := cli.MeasureRepository(ctx, "s3:https://s3.example.com/b/nas", domain.RepoCredentials{}, "rustic")
	if err != nil || size.CurrentBytes != 136_400_000_000 || size.OldBytes == nil || *size.OldBytes != 15_000_000_000 || size.Method != domain.RepoMeasuredS3Versions {
		t.Errorf("%+v, %v", size, err)
	}
	if size, err := cli.MeasureRepository(ctx, "rest:https://h/nas", domain.RepoCredentials{}, ""); err != nil || size.OldBytes != nil {
		t.Errorf("unknown old versions became known: %+v, %v", size, err)
	}
	if _, err := cli.MeasureRepository(ctx, "/etc", domain.RepoCredentials{}, ""); err == nil || !strings.Contains(err.Error(), "shareRoots") {
		t.Errorf("a folder outside the share roots: %v", err)
	}
	if _, err := cli.MeasureRepository(ctx, "b2:bucket", domain.RepoCredentials{Env: map[string]string{"LD_PRELOAD": "x"}}, ""); err == nil {
		t.Error("took a variable that is no credential")
	}
}
