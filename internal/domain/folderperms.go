package domain

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var (
	folderModeRe = regexp.MustCompile(`^[0-7]{3,4}$`)
	aclPermRe    = regexp.MustCompile(`^(r|-)?(w|-)?(x|-)?$`)
	numericIDRe  = regexp.MustCompile(`^[0-9]{1,10}$`)
)

// maxACLEntries bounds the named entries of one list.
const maxACLEntries = 64

// Validate checks a folder permission change on its own, before anything on
// the host is looked at.
func (r *SetFolderPermsRequest) Validate() error {
	if err := ValidateAbsPath(r.Path); err != nil {
		return fmt.Errorf("folder: %w", err)
	}
	for _, seg := range strings.Split(filepath.Clean(r.Path), "/") {
		if seg == ".zfs" || seg == ".snapshots" {
			return errors.New("a folder inside a snapshot can't be changed")
		}
	}
	for _, f := range [][2]string{{"owner", r.Owner}, {"group", r.Group}} {
		if f[1] != "" && !UserNameRe.MatchString(f[1]) && !numericIDRe.MatchString(f[1]) {
			return fmt.Errorf("invalid %s %q", f[0], f[1])
		}
	}
	if r.Mode != "" {
		m, err := ParseFolderMode(r.Mode)
		if err != nil {
			return err
		}
		if m&0o4000 != 0 {
			return errors.New("diskyard never sets the set-user-ID bit (4000); drop it from the mode")
		}
	}
	if r.Mask != "" {
		if _, err := ParseACLPerm(r.Mask); err != nil {
			return fmt.Errorf("invalid mask: %w", err)
		}
	}
	for _, list := range []struct {
		name    string
		entries []ACLEntry
	}{{"ACL", r.ACL}, {"default ACL", r.DefaultACL}} {
		if len(list.entries) > maxACLEntries {
			return fmt.Errorf("the %s takes at most %d named entries", list.name, maxACLEntries)
		}
		seen := map[string]bool{}
		for _, e := range list.entries {
			if e.Kind != "user" && e.Kind != "group" {
				return fmt.Errorf("invalid %s entry kind %q (want user or group)", list.name, e.Kind)
			}
			if !UserNameRe.MatchString(e.Name) && !numericIDRe.MatchString(e.Name) {
				return fmt.Errorf("invalid %s %s name %q", list.name, e.Kind, e.Name)
			}
			if _, err := ParseACLPerm(e.Perm); err != nil {
				return fmt.Errorf("%s entry %s:%s: %w", list.name, e.Kind, e.Name, err)
			}
			key := e.Kind + ":" + e.Name
			if seen[key] {
				return fmt.Errorf("the %s names %s twice", list.name, key)
			}
			seen[key] = true
		}
	}
	return nil
}

// ParseFolderMode reads an octal mode such as "2775" or "755".
func ParseFolderMode(s string) (uint32, error) {
	if !folderModeRe.MatchString(s) {
		return 0, fmt.Errorf("invalid mode %q: three or four octal digits, such as 2775", s)
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid mode %q", s)
	}
	return uint32(v), nil
}

// ParseACLPerm reads "rwx", "r-x", "rx", "r--", "---" and the like.
func ParseACLPerm(s string) (uint16, error) {
	var p uint16
	if s == "" {
		return 0, errors.New("empty permission")
	}
	for _, r := range s {
		switch r {
		case 'r':
			if p&4 != 0 {
				return 0, fmt.Errorf("invalid permission %q", s)
			}
			p |= 4
		case 'w':
			if p&2 != 0 {
				return 0, fmt.Errorf("invalid permission %q", s)
			}
			p |= 2
		case 'x':
			if p&1 != 0 {
				return 0, fmt.Errorf("invalid permission %q", s)
			}
			p |= 1
		case '-':
		default:
			return 0, fmt.Errorf("invalid permission %q (use r, w, x and -)", s)
		}
	}
	if len(s) > 3 {
		return 0, fmt.Errorf("invalid permission %q", s)
	}
	return p, nil
}

// FormatACLPerm writes a permission as "rwx", "r-x"….
func FormatACLPerm(p uint16) string {
	b := []byte("---")
	if p&4 != 0 {
		b[0] = 'r'
	}
	if p&2 != 0 {
		b[1] = 'w'
	}
	if p&1 != 0 {
		b[2] = 'x'
	}
	return string(b)
}

// FolderOwnership is a folder's owner, group and mode bits.
type FolderOwnership struct {
	UID, GID int
	Mode     uint32
}

// CheckFolderPermsSafety refuses owner, group and mode combinations that
// hand control to root or to everyone. cur is the folder as it is, next as
// the request leaves it; a combination already on disk is not refused again
// unless the change is recursive and would spread it. ownerGiven and
// groupGiven say whether the request sets the owner and group, which a
// recursive change then gives to everything inside.
func CheckFolderPermsSafety(cur, next FolderOwnership, ownerGiven, groupGiven, recursive bool) error {
	if next.Mode&0o4000 != 0 && (recursive || cur.Mode&0o4000 == 0) {
		return errors.New("diskyard never sets the set-user-ID bit (4000)")
	}
	if ownerGiven && next.UID == 0 && (recursive || cur.UID != 0) {
		return errors.New("diskyard never gives folders to root (uid 0); choose a user")
	}
	if groupGiven && next.GID == 0 && (recursive || cur.GID != 0) {
		return errors.New("diskyard never gives folders to the root group (gid 0); choose a group")
	}
	unchanged := !recursive && cur == next
	if next.UID == 0 && next.Mode&0o002 != 0 && !unchanged {
		return errors.New("a folder owned by root can't be writable by everyone; choose an owner or drop the write bit for others")
	}
	if next.GID == 0 && next.Mode&0o2000 != 0 && !unchanged {
		return errors.New("set-group-ID on a folder of the root group would give new files to root's group; choose a group")
	}
	return nil
}
