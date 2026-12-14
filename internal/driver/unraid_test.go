package driver

import (
	"testing"
	"time"

	"diskyard/internal/unraid"
)

// Samba reads a last-change time of zero as a password that was never set
// and refuses the login with NT_STATUS_PASSWORD_MUST_CHANGE (seen with a
// real smbclient login on the test VM), so the staged line carries the time
// of the import.
func TestSMBPasswdLineCarriesTheChangeTime(t *testing.T) {
	entry := unraid.SMBPasswdEntry{
		LMHash: "XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX",
		NTHash: "8846F7EAEE8FB117AD06BDD830B7586C",
		Flags:  "[U          ]",
	}
	got := smbpasswdLine("ann", 1000, entry, time.Unix(0x6760A1B2, 0))
	want := "ann:1000:XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX:8846F7EAEE8FB117AD06BDD830B7586C:[U          ]:LCT-6760A1B2:\n"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}
