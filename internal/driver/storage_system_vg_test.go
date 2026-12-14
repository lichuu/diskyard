package driver

import (
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// The volume group a machine runs from (on a Proxmox host, the one that also
// holds every guest's disk) is never destroyed or grown, whichever of its
// volumes the plan would reach first.
func TestSystemVolumeGroupIsLeftAlone(t *testing.T) {
	for _, mount := range []string{"/", "/var", "[SWAP]"} {
		env := newFakeEnv()
		env.disks["/dev/pve/vm-100-disk-0"] = blockDev{Name: "pve-vm--100--disk--0", Path: "/dev/pve/vm-100-disk-0", Type: "lvm", Size: 32 << 30}
		env.disks["/dev/pve/root"] = blockDev{Name: "pve-root", Path: "/dev/pve/root", Type: "lvm", Size: 96 << 30, Mountpoints: []string{mount}}
		env.vgs["pve"] = vgInfo{PVs: []string{"/dev/nvme0n1p3"}, LVs: []lvInfo{
			{Name: "vm-100-disk-0", Path: "/dev/pve/vm-100-disk-0"},
			{Name: "root", Path: "/dev/pve/root"},
		}}
		for _, req := range []domain.StorageOpRequest{
			{Action: "destroy_pool", Kind: "lvm", Pool: "pve"},
			{Action: "add_disk", Kind: "lvm", Pool: "pve", Devices: []string{"/dev/sdb"}},
		} {
			p, err := plan(t, env, req)
			if err == nil || !strings.Contains(err.Error(), "holds the running system") {
				t.Errorf("%s with %s on it: got %v and %d steps, want a refusal", req.Action, mount, err, len(p.Steps))
			}
		}
	}
}
