package clients

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"sort"
	"strconv"
	"strings"
)

const (
	nfsdDir    = "/proc/fs/nfsd"
	clientsDir = "/proc/fs/nfsd/clients"
	// An info file is a dozen short lines; anything past this is not one.
	maxInfoBytes = 64 << 10
)

// probeNFS lists NFSv4 clients from /proc/fs/nfsd/clients/<id>/info.
//
// The per-client "states" file is deliberately not read: it has one line per
// open, lock, delegation and layout the client holds, so its size has no
// bound, and it names the files, which this page does not need.
func probeNFS(fsys FS) ([]NFSClient, Source, []string) {
	src := Source{Name: "nfs"}
	list := []NFSClient{}
	var notes []string

	if _, err := fsys.ReadDir(nfsdDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			src.Error = "The NFS server is not loaded on this host, so no NFS clients can be connected."
		} else {
			src.Error = fmt.Sprintf("Could not read %s, so NFS clients cannot be listed: %v", nfsdDir, err)
		}
		return list, src, nil
	}
	ids, err := fsys.ReadDir(clientsDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			src.Error = "The NFS server's client list is not available (" + clientsDir + " is missing). Either the NFS server is not running or the kernel is older than 5.3, which cannot list clients."
		} else {
			src.Error = fmt.Sprintf("Could not read %s, so NFS clients cannot be listed: %v", clientsDir, err)
		}
		return list, src, nil
	}
	src.Available = true

	sort.Strings(ids)
	var failed []string
	read := 0
	for _, id := range ids {
		// The kernel names client directories by number; anything else is
		// not a client and is never turned into a path.
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			continue
		}
		if read == maxNFSClients {
			notes = append(notes, fmt.Sprintf("Only the first %d NFS clients are shown.", maxNFSClients))
			break
		}
		data, err := fsys.ReadFile(clientsDir+"/"+id+"/info", maxInfoBytes)
		if err != nil {
			// A client that went away between listing and reading is gone,
			// not a failure.
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			failed = append(failed, fmt.Sprintf("client %s: %v", id, err))
			continue
		}
		read++
		list = append(list, parseInfo(string(data)))
	}
	if len(failed) > 0 {
		shown := failed
		if len(shown) > 3 {
			shown = shown[:3]
		}
		src.Error = fmt.Sprintf("%d NFS client(s) could not be read, so the list may be incomplete: %s",
			len(failed), clean(strings.Join(shown, "; ")))
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Address != list[j].Address {
			return addrLess(list[i].Address, list[j].Address)
		}
		return list[i].Name < list[j].Name
	})
	return list, src, notes
}

// parseInfo reads one info file: "key: value" lines, where some values are
// double-quoted with bytes escaped. Unknown keys and malformed lines are
// skipped; a missing key leaves its field empty.
func parseInfo(text string) NFSClient {
	var c NFSClient
	for _, line := range strings.Split(text, "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.TrimSpace(key) {
		case "address":
			c.Address = nfsAddress(unquote(val))
		case "name":
			c.Name = clean(unquote(val))
		case "minor version":
			if n, err := strconv.Atoi(val); err == nil && n >= 0 && n < 100 {
				c.MinorVersion = &n
			}
		case "status":
			c.State = clean(val)
		}
	}
	return c
}

// nfsAddress strips the port from the kernel's %pISpc form:
// "192.0.2.7:812" or "[2001:db8::7]:812".
func nfsAddress(s string) string {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return clean(ap.Addr().Unmap().String())
	}
	if a := normalizeAddr(strings.Trim(s, "[]")); a != "" {
		return a
	}
	return clean(s)
}

// unquote undoes the kernel's seq_quote_mem: a value in double quotes where
// newer kernels write every non-printable byte, quote and backslash as \xNN,
// and older ones write \" and \\ for the last two. A value that is not quoted
// is returned as is; an unknown or cut-off escape is kept literally.
func unquote(s string) string {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s
	}
	s = s[1 : len(s)-1]
	var b []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 >= len(s) {
			b = append(b, c)
			continue
		}
		switch n := s[i+1]; {
		case n == '\\' || n == '"':
			b = append(b, n)
			i++
		case n == 'x' && i+3 < len(s) && isHex(s[i+2]) && isHex(s[i+3]):
			v, _ := strconv.ParseUint(s[i+2:i+4], 16, 8)
			b = append(b, byte(v))
			i += 3
		default:
			b = append(b, c)
		}
	}
	return string(b)
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}
