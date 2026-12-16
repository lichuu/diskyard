package domain

import "testing"

// The agent builds a root-owned file's path from a remote mount's ID.
func TestRemoteMountIDIsNotAPath(t *testing.T) {
	m := RemoteMount{Name: "nas", Protocol: "smb", Source: "//nas/media", Mountpoint: "/mnt/nas"}
	for _, id := range []string{"", "../../../etc/x", "a/b", "a,uid=0", ".", "-x", "a b", "a\n"} {
		m.ID = id
		if m.Validate() == nil {
			t.Errorf("ID %q was accepted", id)
		}
	}
	for _, id := range []string{"rm-archive", "0f3a9c1122334455", "m_1"} {
		m.ID = id
		if err := m.Validate(); err != nil {
			t.Errorf("ID %q: %v", id, err)
		}
	}
}

func TestSambaHostsTakeAddressesOnly(t *testing.T) {
	for _, h := range []string{"ALL", "LOCAL", "FAIL", "laptop", "nas.example.com", "*", "fe80::1%eth0"} {
		if validateSambaHosts("hosts allow", []string{h}) == nil {
			t.Errorf("%q was accepted", h)
		}
	}
	if err := validateSambaHosts("hosts allow", []string{"192.0.2.0/24", "EXCEPT", "192.0.2.7", "2001:db8::/32"}); err != nil {
		t.Error(err)
	}
}
