package model

// Replication targets: where a share's snapshots are sent (see DESIGN.md,
// "Replication to another server"). A target's host, user, dataset and path
// reach two command lines: ssh's own argument list on this server, where
// no shell is involved, and the command ssh hands the far server's shell,
// where every part is single-quoted by ShellQuote. The rules here are the
// first defence for both; the quoting is the second.

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	// sshUserRe is a far server's account name: what useradd accepts by
	// default on Debian, so nothing that looks like an option or needs
	// quoting.
	sshUserRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	// dnsNameRe is a host name: labels of letters, digits and dashes, not
	// starting or ending with a dash, joined by dots.
	dnsNameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*\.?$`)
	// zfsComponentRe is one component of a ZFS dataset name, by ZFS's own
	// rules (zfs(8), "Naming"): letters, digits and _ - : . and space.
	zfsComponentRe = regexp.MustCompile(`^[A-Za-z0-9_\-:. ]+$`)
)

// ZFS limits a dataset's whole name to 255 bytes (ZFS_MAX_DATASET_NAME_LEN
// is 256 with the final NUL).
const maxZFSName = 255

// zfsReservedPools are the names zpool refuses for a pool because they are
// vdev types.
var zfsReservedPools = map[string]bool{"mirror": true, "raidz": true, "raidz1": true, "raidz2": true, "raidz3": true,
	"draid": true, "spare": true, "log": true, "cache": true, "special": true, "dedup": true}

// ValidateReplHost checks a far server's address: a DNS name or an IP
// literal (IPv4 or IPv6, without brackets). Nothing starting with a dash
// (ssh would read it as an option), no white space or control characters.
func ValidateReplHost(h string) error {
	switch {
	case h == "":
		return errors.New("the server's address is required")
	case len(h) > 253:
		return errors.New("the server's address is longer than 253 characters")
	case strings.HasPrefix(h, "-"):
		return fmt.Errorf("the server's address %q starts with a dash", h)
	case !utf8.ValidString(h) || hasControl(h) || strings.ContainsAny(h, " \t"):
		return errors.New("the server's address may not contain spaces or control characters")
	}
	if ip := net.ParseIP(h); ip != nil {
		if strings.Contains(h, "%") {
			return fmt.Errorf("the server's address %q has a zone; give an address without one", h)
		}
		return nil
	}
	if !dnsNameRe.MatchString(h) {
		return fmt.Errorf("the server's address %q is not a host name or an IP address", h)
	}
	return nil
}

// ValidateSSHUser checks the account on the far server.
func ValidateSSHUser(u string) error {
	if u == "" {
		return errors.New("the account on the far server is required")
	}
	if !sshUserRe.MatchString(u) {
		return fmt.Errorf("the account %q must be lower-case letters, digits, _ and -, starting with a letter or _, at most 32 characters", u)
	}
	return nil
}

// ValidatePort checks an SSH port; 0 means 22.
func ValidatePort(p int) error {
	if p < 0 || p > 65535 {
		return fmt.Errorf("the port must be 1 to 65535, got %d", p)
	}
	return nil
}

// ValidateZFSDataset checks a dataset name by ZFS's own rules: a pool name
// that starts with a letter and is not a vdev type, then one or more
// components of letters, digits, _ - : . and space, joined by /, at most 255
// bytes. It must have a parent (a pool's root dataset is never a target),
// and no component may be . or .. or start or end with a space. A name
// can never start with a dash, since the pool's starts with a letter.
func ValidateZFSDataset(name string) error {
	switch {
	case name == "":
		return errors.New("the dataset is required")
	case len(name) > maxZFSName:
		return fmt.Errorf("the dataset name is longer than %d bytes", maxZFSName)
	case !utf8.ValidString(name) || hasControl(name):
		return errors.New("the dataset name may not contain control characters")
	case strings.ContainsAny(name, "@#%"):
		return fmt.Errorf("the dataset name %q names a snapshot or bookmark (@, #) or has a %%; give the dataset itself", name)
	}
	parts := strings.Split(name, "/")
	if len(parts) < 2 {
		return fmt.Errorf("the dataset %q is a pool's own root; give a dataset inside it, such as %s/copies", name, name)
	}
	pool := parts[0]
	if pool == "" || !(pool[0] >= 'A' && pool[0] <= 'Z' || pool[0] >= 'a' && pool[0] <= 'z') {
		return fmt.Errorf("the pool name in %q must start with a letter", name)
	}
	if zfsReservedPools[strings.ToLower(pool)] || len(pool) >= 2 && pool[0] == 'c' && pool[1] >= '0' && pool[1] <= '9' {
		return fmt.Errorf("%q is not a pool name ZFS allows", pool)
	}
	for _, c := range parts {
		switch {
		case c == "":
			return fmt.Errorf("the dataset name %q has an empty part (// or a / at an end)", name)
		case c == "." || c == "..":
			return fmt.Errorf("the dataset name %q has a part that is . or ..", name)
		case c != strings.TrimSpace(c):
			return fmt.Errorf("a part of the dataset name %q starts or ends with a space", name)
		case !zfsComponentRe.MatchString(c):
			return fmt.Errorf("the dataset name %q may hold only letters, digits, _ - : . and space in each part", name)
		}
	}
	return nil
}

// ValidateBtrfsTarget checks the folder a Btrfs copy is received into: an
// absolute path in its simplest form, not /, without control characters.
// Spaces and other characters are allowed: the path is quoted for the far
// shell and passed as one argument here.
func ValidateBtrfsTarget(p string) error {
	switch {
	case p == "":
		return errors.New("the folder is required")
	case len(p) > maxPathLen:
		return fmt.Errorf("the folder is longer than %d bytes", maxPathLen)
	case !strings.HasPrefix(p, "/"):
		return errors.New("the folder must be an absolute path (start with /)")
	case !utf8.ValidString(p) || hasControl(p):
		return errors.New("the folder may not contain control characters")
	case filepath.Clean(p) != p:
		return fmt.Errorf("the folder is not in its simplest form; use %s", filepath.Clean(p))
	case p == "/":
		return errors.New("the folder cannot be the filesystem root")
	}
	return nil
}

// ShellQuote quotes s for a POSIX shell as one word: inside single quotes
// nothing is special, and a single quote itself is closed, escaped and
// reopened (quote, backslash, quote, quote). Validation keeps control characters out before this.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ShellJoin quotes every word and joins them with spaces: the one command
// string ssh hands to the far server's shell.
func ShellJoin(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = ShellQuote(a)
	}
	return strings.Join(q, " ")
}
