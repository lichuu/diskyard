package model

import (
	"errors"
	"fmt"
)

// Folder permissions (DESIGN.md, "Folder permissions"): what a change to a
// folder's owner, group, mode and POSIX access lists may say. A change is a
// set of edits; an empty field leaves that part as it is, so the same change
// can be applied to a folder and, one at a time, to everything inside it.

// What someone may do, in the three words the page offers.
const (
	CanReadWrite = "rw"
	CanRead      = "r"
	CanNothing   = "none"
)

// Kinds of access-list entry.
const (
	PermUser  = "user"
	PermGroup = "group"
)

// MaxPermEntries bounds the entries one change may grant or revoke, in each
// of its four lists.
const MaxPermEntries = 64

// PermEntry gives one named user or group a level in an access list.
type PermEntry struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Can  string `json:"can"`
}

// PermRef names one user or group to take out of an access list. Name may
// also be the number an entry is shown by when its account or group is gone
// (only to take it out; nothing is ever given to a number).
type PermRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// PermChange is one change to a folder's permissions.
type PermChange struct {
	// Owner and Group are account and group names that must exist on the
	// host; "" leaves them. root can never be given.
	Owner string `json:"owner,omitempty"`
	Group string `json:"group,omitempty"`
	// OwnerCan, GroupCan and OthersCan are rw, r or none; "" leaves them.
	OwnerCan  string `json:"ownerCan,omitempty"`
	GroupCan  string `json:"groupCan,omitempty"`
	OthersCan string `json:"othersCan,omitempty"`
	// NewFilesTakeGroup sets or clears the set-group-ID bit on folders;
	// nil leaves it.
	NewFilesTakeGroup *bool `json:"newFilesTakeGroup,omitempty"`
	// Grant and Revoke edit the folder's own access list; DefaultGrant and
	// DefaultRevoke the list new files and folders inside inherit.
	Grant         []PermEntry `json:"grant,omitempty"`
	Revoke        []PermRef   `json:"revoke,omitempty"`
	DefaultGrant  []PermEntry `json:"defaultGrant,omitempty"`
	DefaultRevoke []PermRef   `json:"defaultRevoke,omitempty"`
}

// Empty reports whether the change changes nothing.
func (c PermChange) Empty() bool {
	return c.Owner == "" && c.Group == "" && c.OwnerCan == "" && c.GroupCan == "" && c.OthersCan == "" &&
		c.NewFilesTakeGroup == nil && len(c.Grant) == 0 && len(c.Revoke) == 0 &&
		len(c.DefaultGrant) == 0 && len(c.DefaultRevoke) == 0
}

// CanWords is what each level is called on the page and in messages.
var CanWords = map[string]string{CanReadWrite: "read and write", CanRead: "read only", CanNothing: "nothing"}

func validCan(can string, empty bool) bool {
	if can == "" {
		return empty
	}
	_, ok := CanWords[can]
	return ok
}

// validatePermName checks one user or group name. root is refused: the
// page may show it but never give it anything.
func validatePermName(kind, name string) error {
	if kind != PermUser && kind != PermGroup {
		return fmt.Errorf("kind %q is not user or group", kind)
	}
	if !UserNameRe.MatchString(name) {
		return fmt.Errorf("%s name %q is not a valid name", kind, name)
	}
	if name == "root" {
		return fmt.Errorf("diskyard does not give root anything in a folder's permissions; root can always open every folder, and a change for root belongs in a terminal")
	}
	return nil
}

func validateEntries(what string, grant []PermEntry, revoke []PermRef) error {
	if len(grant) > MaxPermEntries || len(revoke) > MaxPermEntries {
		return fmt.Errorf("a change may name at most %d entries in each list", MaxPermEntries)
	}
	seen := map[string]bool{}
	for _, e := range grant {
		if err := validatePermName(e.Kind, e.Name); err != nil {
			return err
		}
		if !validCan(e.Can, false) {
			return fmt.Errorf("%s %s: %q is not rw, r or none", e.Kind, e.Name, e.Can)
		}
		key := e.Kind + ":" + e.Name
		if seen[key] {
			return fmt.Errorf("%s %s is named twice in %s", e.Kind, e.Name, what)
		}
		seen[key] = true
	}
	for _, r := range revoke {
		if IsPermID(r.Name) {
			if r.Kind != PermUser && r.Kind != PermGroup {
				return fmt.Errorf("kind %q is not user or group", r.Kind)
			}
		} else if err := validatePermName(r.Kind, r.Name); err != nil {
			return err
		}
		key := r.Kind + ":" + r.Name
		if seen[key] {
			return fmt.Errorf("%s %s is both given access and taken out of %s", r.Kind, r.Name, what)
		}
		seen[key] = true
	}
	return nil
}

// IsPermID reports whether name is a uid or gid as an access list shows an
// entry whose account or group is gone: digits only, below 2^32 - 1.
func IsPermID(name string) bool {
	if name == "" || len(name) > 10 {
		return false
	}
	var n uint64
	for _, c := range name {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + uint64(c-'0')
	}
	return n < 0xffffffff && (name == "0" || name[0] != '0')
}

// Validate checks a change before any name is looked up or anything is
// written.
func (c PermChange) Validate() error {
	if c.Empty() {
		return errors.New("the change changes nothing")
	}
	if c.Owner != "" {
		if err := validatePermName(PermUser, c.Owner); err != nil {
			return fmt.Errorf("owner: %w", err)
		}
	}
	if c.Group != "" {
		if err := validatePermName(PermGroup, c.Group); err != nil {
			return fmt.Errorf("group: %w", err)
		}
	}
	for _, w := range [][2]string{{"the owner", c.OwnerCan}, {"the group", c.GroupCan}, {"everyone else", c.OthersCan}} {
		if !validCan(w[1], true) {
			return fmt.Errorf("what %s may do, %q, is not rw, r or none", w[0], w[1])
		}
	}
	if err := validateEntries("the access list", c.Grant, c.Revoke); err != nil {
		return err
	}
	return validateEntries("the list for new files and folders", c.DefaultGrant, c.DefaultRevoke)
}
