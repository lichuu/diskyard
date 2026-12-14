package driver

// The stable pool a placement directory sits on: the one identity every
// folder on a pool shares, however many filesystems or devices the pool is
// built from. Folder placement budgets hang on it, so two folders on one pool
// fold into one budget and folders on two pools never do.

import (
	"context"

	"diskyard/internal/domain"
)

// PlacementPoolID names the stable pool a directory sits on, read-only: the
// pool's own id where the filesystem belongs to a pool (a Btrfs filesystem, a
// ZFS pool, an md array, an LVM volume group), and the filesystem's UUID where
// a single filesystem is the whole pool. It returns "" when the machine cannot
// place the directory — not there, not readable, or on storage it cannot name
// — which the caller reads as "this tier proposes no budget".
func (h *LinuxHost) PlacementPoolID(ctx context.Context, dirPath string) (string, error) {
	obs, err := observeAssignment(ctx, dirPath, linuxIdentityEnv())
	if err != nil {
		return "", err
	}
	if obs.Problem != "" || !obs.Found {
		return "", nil
	}
	return placementPoolIdentity(obs.ApprovedAssignment), nil
}

// PlacementPoolID is the demo machine's answer: the pool the directory's demo
// mount belongs to, by the same stable ids the demo machine gives it.
func (m *MockHost) PlacementPoolID(_ context.Context, dirPath string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obs, err := m.storageEnv().observePlacementDir(dirPath)
	if err != nil {
		return "", err
	}
	if obs.Problem != "" || !obs.Found {
		return "", nil
	}
	return placementPoolIdentity(obs.ApprovedAssignment), nil
}

// placementPoolIdentity folds what the machine named under a directory into
// one pool id: the pool's own id when the filesystem belongs to a pool, else
// the filesystem's UUID, else "" when neither can be named.
func placementPoolIdentity(a domain.ApprovedAssignment) string {
	if a.PoolID != "" {
		return a.PoolID
	}
	return a.FSUUID
}
