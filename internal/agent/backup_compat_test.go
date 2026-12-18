package agent_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"diskyard/internal/agent"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// olderAgentHost answers a backup as an agent from before there was a
// choice of program: with a summary alone.
type olderAgentHost struct{ *driver.MockHost }

func (olderAgentHost) RunResticBackup(context.Context, domain.ResticBackupRequest, io.Writer) (domain.ResticBackupResult, error) {
	return domain.ResticBackupResult{Summary: "Backed up 1 path(s)"}, nil
}

func TestClientReadsABackupOfAnOlderAgent(t *testing.T) {
	root := t.TempDir()
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &agent.Server{Host: olderAgentHost{driver.NewMock()}, AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true}, Policy: agent.Policy{ShareRoots: []string{root}}}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	t.Cleanup(func() { cancel(); <-errCh })
	waitSocket(t, sock)
	cli := agent.NewClient(sock)
	req := domain.ResticBackupRequest{JobID: "j", Repo: filepath.Join(root, "repo"), Paths: []string{root}}
	for _, c := range []struct {
		keep, skip, pruned bool
	}{{true, false, true}, {true, true, false}, {false, false, false}} {
		req.KeepDaily, req.SkipPrune = 0, c.skip
		if c.keep {
			req.KeepDaily = 7
		}
		res, err := cli.RunResticBackup(context.Background(), req, io.Discard)
		if err != nil || res.Engine != domain.BackupEngineRestic || res.Pruned != c.pruned || res.PruneChecked {
			t.Errorf("%+v: %+v, %v", c, res, err)
		}
	}
	// It cannot have made a backup with Rustic.
	req.Engine = domain.BackupEngineRustic
	if _, err := cli.RunResticBackup(context.Background(), req, io.Discard); err == nil {
		t.Error("a backup with restic was taken for one with Rustic")
	}
}
