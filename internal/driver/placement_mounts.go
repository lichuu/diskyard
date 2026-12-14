package driver

import (
	"context"
	"os"
)

// PlacementMountTable is the machine's mount table, the text of
// /proc/mounts. The placement findings compare saved rules against what the
// machine actually mounts, so they need the raw reading, not a summary.
func (h *LinuxHost) PlacementMountTable(context.Context) (string, error) {
	b, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// PlacementMountTable is the demo machine's mount table: what its pools
// mount, the same reading activation planning uses.
func (m *MockHost) PlacementMountTable(_ context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.storageEnv().placementMountTable(), nil
}
