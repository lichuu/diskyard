// Package clients answers "who is connected to my shares right now?". It only
// reads: one fixed smbstatus command for SMB and the kernel's NFSv4 client
// list under /proc/fs/nfsd for NFS. Nothing here closes a connection or
// changes anything on the host.
package clients

import (
	"context"
	"net/netip"
	"strings"
	"unicode/utf8"

	"diskyard/internal/system"
)

// Report is everything Probe found. Every list is an empty array, never null.
//
// A source that could not be read says so in Sources; its list is then empty
// because nothing is known, not because nobody is connected. The page must
// show the source's error next to an empty list.
type Report struct {
	SMB     []SMBSession `json:"smb"`
	NFS     []NFSClient  `json:"nfs"`
	Sources []Source     `json:"sources"`
	Notes   []string     `json:"notes"`
}

// SMBSession is one authenticated (or authenticating) SMB session.
type SMBSession struct {
	// User is the account Samba maps the session to. A guest or anonymous
	// session shows the guest account (usually "nobody"); "" means the
	// session has not finished signing in.
	User string `json:"user"`
	// Address is the client's IP address without the port. An IPv4 address
	// that reached an IPv6 socket is shown as plain IPv4.
	Address string `json:"address"`
	// ClientName is the name the client gave (SMB1 NetBIOS name), "" when it
	// gave none or gave only its address.
	ClientName string `json:"clientName"`
	// Protocol is Samba's dialect name, such as SMB3_11 or NT1.
	Protocol string `json:"protocol"`
	// Encrypted is true when the whole session is encrypted, or when every
	// share it uses is. Signed is the same for signing.
	Encrypted bool `json:"encrypted"`
	Signed    bool `json:"signed"`
	// Shares are the shares the session has connected, IPC$ left out,
	// sorted by name.
	Shares []SMBShare `json:"shares"`
	// OpenFiles is how many distinct files this session's server process
	// has open for this session's user.
	OpenFiles int `json:"openFiles"`
}

// SMBShare is one connected share.
type SMBShare struct {
	Name string `json:"name"`
	// Since is when the share was connected, RFC 3339; "" when Samba gave
	// a time that could not be read.
	Since string `json:"since"`
}

// NFSClient is one NFS version 4 client known to the kernel's NFS server.
type NFSClient struct {
	// Address is the client's IP address without the port.
	Address string `json:"address"`
	// Name is the client's own identifier, such as "Linux NFSv4.2 host".
	Name string `json:"name"`
	// MinorVersion is 0, 1 or 2 for NFS 4.0, 4.1 or 4.2; null when the
	// kernel did not say.
	MinorVersion *int `json:"minorVersion"`
	// State is the kernel's word for the client: "confirmed",
	// "unconfirmed", "courtesy" or "expirable"; "" on kernels that do not
	// print one.
	State string `json:"state"`
}

// Source says whether one source of connections could be read.
//
// Available is true when the list for this source is what the host reports.
// Error is a plain sentence: when Available is false it says why there is
// nothing to show (which can be a plain fact, such as "Samba is not
// running"); when Available is true it says that some entries could not be
// read and the list may be incomplete.
type Source struct {
	Name      string `json:"name"` // "smb" or "nfs"
	Available bool   `json:"available"`
	Error     string `json:"error"`
}

// Caps on what one probe takes in.
const (
	maxSessions   = 1024
	maxNFSClients = 1024
	maxSMBOutput  = 8 << 20
)

// NoteNFSv4Only is always in Report.Notes.
const NoteNFSv4Only = "Only NFS version 4 clients are shown. NFS version 3 clients cannot be listed reliably."

// NoteNFSOpenFiles is always in Report.Notes.
const NoteNFSOpenFiles = "Open files are counted for SMB only, not for NFS clients."

// Probe reads every source. It never fails as a whole: each source reports
// its own failure in Sources.
func Probe(ctx context.Context, r system.Runner, fs FS) Report {
	rep := Report{
		SMB:     []SMBSession{},
		NFS:     []NFSClient{},
		Sources: []Source{},
		Notes:   []string{NoteNFSv4Only, NoteNFSOpenFiles},
	}
	smb, src, notes := probeSMB(ctx, r)
	rep.SMB = smb
	rep.Sources = append(rep.Sources, src)
	rep.Notes = append(rep.Notes, notes...)

	nfs, src, notes := probeNFS(fs)
	rep.NFS = nfs
	rep.Sources = append(rep.Sources, src)
	rep.Notes = append(rep.Notes, notes...)
	return rep
}

// maxText is the longest string taken from tool or kernel output, in bytes.
const maxText = 256

// clean makes a value from tool or kernel output safe to show: invalid UTF-8
// and control characters become U+FFFD, and it is cut to maxText bytes on a
// character boundary.
func clean(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == utf8.RuneError || r < 0x20 || (r >= 0x7f && r < 0xa0) {
			r = utf8.RuneError
		}
		if b.Len()+utf8.RuneLen(r) > maxText {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// normalizeAddr returns s as a readable IP address, unmapping IPv4-in-IPv6,
// or "" when s is not an IP address. An IPv6 zone can be any text, so the
// result is cleaned like any other value.
func normalizeAddr(s string) string {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return ""
	}
	return clean(a.Unmap().String())
}

// addrLess orders addresses numerically (IPv4 before IPv6), and anything
// that is not an address after them as text.
func addrLess(a, b string) bool {
	x, errA := netip.ParseAddr(a)
	y, errB := netip.ParseAddr(b)
	switch {
	case errA == nil && errB == nil:
		return x.Less(y)
	case errA == nil:
		return true
	case errB == nil:
		return false
	}
	return a < b
}
