package demo

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/system"
)

// The demo's hand-written shares, for the import: two sections a person
// wrote in smb.conf before diskyard (projects maps cleanly; photos-old runs
// a program before connecting, which diskyard never writes, and loads a vfs
// module diskyard does not offer) and one line of /etc/exports for the
// projects folder.

// handSamba is the stand-in smb.conf: the stub, the two sections, and the
// include line of the generated file last, as setup adds it.
func handSamba(include string) string {
	return system.DevSambaStub + `
# Written by hand before diskyard; "diskyard import" can take these over.
[projects]
	path = /mnt/projects
	comment = Shared projects
	valid users = alice bob
	write list = alice
	read only = yes
	veto files = /.DS_Store/Thumbs.db/
	hosts allow = 192.0.2.0/24

[photos-old]
	path = /mnt/photos
	guest ok = yes
	vfs objects = fruit streams_xattr
	fruit:metadata = stream
	root preexec = /usr/local/sbin/wake-disks

include = ` + include + "\n"
}

// handTestparm is what testparm -s prints for handSamba without its
// include line: canonical names, values as Samba spells them, defaults
// left out.
const handTestparm = `# Global parameters
[global]
	workgroup = WORKGROUP


[projects]
	comment = Shared projects
	hosts allow = 192.0.2.0/24
	path = /mnt/projects
	valid users = alice bob
	veto files = /.DS_Store/Thumbs.db/
	write list = alice


[photos-old]
	fruit:metadata = stream
	guest ok = Yes
	path = /mnt/photos
	root preexec = /usr/local/sbin/wake-disks
	vfs objects = fruit streams_xattr
`

const handExports = `# /etc/exports: the access control list for filesystems which may be exported
#		to NFS clients.  See exports(5).
/mnt/projects	192.0.2.0/24(rw,sync,no_subtree_check,root_squash)
`

// auditLines are the documents share's audit log: user, address,
// operation, path inside the share and how long ago. Samba writes the
// paths absolute and makes a folder under a temporary name first, so the
// demo journal does too and the folder made reads as one line.
var auditLines = []struct {
	user, addr, op, path string
	ago                  time.Duration
}{
	{"alice", "192.0.2.21", "mkdirat", "Taxes/.::TMPNAME:D:4021%1:demo", 3 * time.Hour},
	{"alice", "192.0.2.21", "renameat", "Taxes/.::TMPNAME:D:4021%1:demo|Taxes/2026", 3 * time.Hour},
	{"alice", "192.0.2.21", "renameat", "Scan 0412.pdf|Taxes/2026/Receipts.pdf", 3*time.Hour - 2*time.Minute},
	{"bob", "192.0.2.34", "unlinkat", "Old/insurance-2019.pdf", 95 * time.Minute},
	{"alice", "192.0.2.21", "unlinkat", "Taxes/2026/draft.txt", 40 * time.Minute},
}

// writeHandWritten writes the stand-in smb.conf, testparm's answer, the
// stand-in /etc/exports and the journal's audit lines.
func writeHandWritten(sys *system.System, now time.Time) error {
	if err := system.WriteAtomic(sys.HostPath(sys.Cfg.SambaMain), []byte(handSamba(sys.Cfg.SambaInclude)), 0o644); err != nil {
		return err
	}
	if err := system.WriteAtomic(sys.HostPath(sys.ExportsMain()), []byte(handExports), 0o644); err != nil {
		return err
	}
	fake := filepath.Join(sys.Root, "fake")
	if err := system.WriteAtomic(filepath.Join(fake, "testparm-smb.conf.txt"), []byte(handTestparm), 0o644); err != nil {
		return err
	}
	docs := filepath.Join(sys.Cfg.ShareRoots[0], "documents")
	var b strings.Builder
	for _, l := range auditLines {
		path := docs + "/" + strings.ReplaceAll(l.path, "|", "|"+docs+"/")
		line, err := json.Marshal(map[string]string{
			"__REALTIME_TIMESTAMP": fmt.Sprint(now.Add(-l.ago).UnixMicro()),
			"MESSAGE":              fmt.Sprintf("%s|%s|documents|%s|ok|%s", l.user, l.addr, l.op, path),
		})
		if err != nil {
			return err
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	return system.WriteAtomic(filepath.Join(fake, "journal-smbd_audit.json"), []byte(b.String()), 0o644)
}
