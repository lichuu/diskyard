package system

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
)

// POSIX access lists, as Linux keeps them in the system.posix_acl_access
// and system.posix_acl_default extended attributes (include/uapi/linux/
// posix_acl_xattr.h): a little-endian u32 version, 2, then one 8-byte entry
// per line: u16 tag, u16 permission (r 4, w 2, x 1), u32 id. The id is the
// uid or gid of a named entry and 0xffffffff for the others. The kernel
// refuses a list that is not in tag order or lacks one of the owner,
// owning-group and other entries, or the mask once anything is named
// (posix_acl_valid). It does not require the named entries to be sorted by
// id, and does not refuse an id named twice: its access check takes the
// first entry that matches. Encode writes them sorted and each id once, as
// setfacl does; Decode reads any list the kernel accepts, sorting the named
// entries and keeping the first of an id named twice.

const (
	aclXattrAccess  = "system.posix_acl_access"
	aclXattrDefault = "system.posix_acl_default"
	aclVersion      = 2
	aclUndefinedID  = 0xffffffff
)

// Entry tags.
const (
	aclUserObj  = 0x01
	aclUser     = 0x02
	aclGroupObj = 0x04
	aclGroup    = 0x08
	aclMask     = 0x10
	aclOther    = 0x20
)

// Permission bits.
const (
	permR = 4
	permW = 2
	permX = 1
)

// ACLID is one named entry: a uid or gid and what it may do.
type ACLID struct {
	ID   uint32
	Perm uint8
}

// ACL is a whole access list. Owner, Group and Other are the owner's, the
// owning group's and everyone else's entries; Users and Groups the named
// ones. Mask limits Group, Users and Groups (acl(5)); HasMask says the list
// has one, which it must when anything is named. A list with nothing named
// and no mask is minimal: it says no more than the mode does.
type ACL struct {
	Owner, Group, Other uint8
	Mask                uint8
	HasMask             bool
	Users, Groups       []ACLID
}

// Extended reports whether the list holds more than the mode can say.
func (a ACL) Extended() bool { return a.HasMask || len(a.Users) > 0 || len(a.Groups) > 0 }

// CalcMask sets the mask to the union of everything it limits, as setfacl
// does after a change unless told not to, and drops it when nothing is
// named.
func (a *ACL) CalcMask() {
	if len(a.Users) == 0 && len(a.Groups) == 0 {
		a.Mask, a.HasMask = 0, false
		return
	}
	m := a.Group
	for _, e := range a.Users {
		m |= e.Perm
	}
	for _, e := range a.Groups {
		m |= e.Perm
	}
	a.Mask, a.HasMask = m, true
}

// effective is what an entry limited by the mask gives.
func (a ACL) effective(perm uint8) uint8 {
	if a.HasMask {
		return perm & a.Mask
	}
	return perm
}

// Validate refuses what the kernel would refuse.
func (a ACL) Validate() error {
	for _, p := range []uint8{a.Owner, a.Group, a.Other, a.Mask} {
		if p > 7 {
			return errors.New("a permission is not a combination of read, write and enter")
		}
	}
	if (len(a.Users) > 0 || len(a.Groups) > 0) && !a.HasMask {
		return errors.New("an access list that names users or groups needs a mask entry")
	}
	for _, l := range []struct {
		what string
		ids  []ACLID
	}{{"user", a.Users}, {"group", a.Groups}} {
		seen := map[uint32]bool{}
		for _, e := range l.ids {
			switch {
			case e.Perm > 7:
				return fmt.Errorf("%s %d has a permission that is not a combination of read, write and enter", l.what, e.ID)
			case e.ID == aclUndefinedID:
				return fmt.Errorf("a named %s entry has no id", l.what)
			case seen[e.ID]:
				return fmt.Errorf("%s %d is in the access list twice", l.what, e.ID)
			}
			seen[e.ID] = true
		}
	}
	return nil
}

func sortedIDs(in []ACLID) []ACLID {
	out := append([]ACLID(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Encode writes the list in the kernel's format, entries in the order the
// kernel requires. A list that fails Validate is refused.
func (a ACL) Encode() ([]byte, error) {
	if err := a.Validate(); err != nil {
		return nil, err
	}
	type ent struct {
		tag  uint16
		perm uint8
		id   uint32
	}
	ents := []ent{{aclUserObj, a.Owner, aclUndefinedID}}
	for _, e := range sortedIDs(a.Users) {
		ents = append(ents, ent{aclUser, e.Perm, e.ID})
	}
	ents = append(ents, ent{aclGroupObj, a.Group, aclUndefinedID})
	for _, e := range sortedIDs(a.Groups) {
		ents = append(ents, ent{aclGroup, e.Perm, e.ID})
	}
	if a.HasMask {
		ents = append(ents, ent{aclMask, a.Mask, aclUndefinedID})
	}
	ents = append(ents, ent{aclOther, a.Other, aclUndefinedID})
	out := make([]byte, 4+8*len(ents))
	binary.LittleEndian.PutUint32(out, aclVersion)
	for i, e := range ents {
		b := out[4+8*i:]
		binary.LittleEndian.PutUint16(b, e.tag)
		binary.LittleEndian.PutUint16(b[2:], uint16(e.perm))
		binary.LittleEndian.PutUint32(b[4:], e.id)
	}
	return out, nil
}

// DecodeACL reads a list in the kernel's format. It refuses a wrong length
// or version, an unknown tag or permission, tags out of order, a missing
// owner, owning-group or other entry, and a missing mask when anything is
// named. Named entries come back sorted by id; of an id named twice the
// first is kept, the one the kernel's access check uses.
func DecodeACL(b []byte) (ACL, error) {
	var a ACL
	if len(b) < 4 || (len(b)-4)%8 != 0 {
		return a, fmt.Errorf("an access list of %d bytes is not 4 plus a multiple of 8", len(b))
	}
	if v := binary.LittleEndian.Uint32(b); v != aclVersion {
		return a, fmt.Errorf("access list version %d is not 2", v)
	}
	var seen uint16
	var last uint16
	for i := 4; i < len(b); i += 8 {
		tag := binary.LittleEndian.Uint16(b[i:])
		perm16 := binary.LittleEndian.Uint16(b[i+2:])
		id := binary.LittleEndian.Uint32(b[i+4:])
		if perm16 > 7 {
			return a, fmt.Errorf("an access list entry has permission %d", perm16)
		}
		perm := uint8(perm16)
		if tag < last {
			return a, errors.New("the access list's entries are out of order")
		}
		single := tag != aclUser && tag != aclGroup
		if single && seen&tag != 0 {
			return a, fmt.Errorf("the access list has entry %#x twice", tag)
		}
		seen |= tag
		last = tag
		switch tag {
		case aclUserObj:
			a.Owner = perm
		case aclGroupObj:
			a.Group = perm
		case aclOther:
			a.Other = perm
		case aclMask:
			a.Mask, a.HasMask = perm, true
		case aclUser:
			a.Users = addFirst(a.Users, id, perm)
		case aclGroup:
			a.Groups = addFirst(a.Groups, id, perm)
		default:
			return a, fmt.Errorf("an access list entry has the unknown tag %#x", tag)
		}
	}
	for _, need := range []struct {
		tag  uint16
		what string
	}{{aclUserObj, "owner"}, {aclGroupObj, "owning group"}, {aclOther, "other"}} {
		if seen&need.tag == 0 {
			return a, fmt.Errorf("the access list has no %s entry", need.what)
		}
	}
	a.Users, a.Groups = sortedIDs(a.Users), sortedIDs(a.Groups)
	if err := a.Validate(); err != nil {
		return a, err
	}
	return a, nil
}

// addFirst adds a named entry unless its id is there already.
func addFirst(list []ACLID, id uint32, perm uint8) []ACLID {
	for _, e := range list {
		if e.ID == id {
			return list
		}
	}
	return append(list, ACLID{id, perm})
}

// aclFromMode is the minimal list a mode stands for.
func aclFromMode(mode uint32) ACL {
	return ACL{Owner: uint8(mode >> 6 & 7), Group: uint8(mode >> 3 & 7), Other: uint8(mode & 7)}
}

// modeBits is the rwxrwxrwx part of the mode the list gives: with a mask,
// the group bits are the mask (acl(5)).
func (a ACL) modeBits() uint32 {
	g := a.Group
	if a.HasMask {
		g = a.Mask
	}
	return uint32(a.Owner)<<6 | uint32(g)<<3 | uint32(a.Other)
}

// withMode is the list after chmod to mode, as the kernel does it
// (posix_acl_chmod): owner and other from the mode, and the group bits go
// to the mask when there is one, else to the owning group.
func (a ACL) withMode(mode uint32) ACL {
	a.Owner, a.Other = uint8(mode>>6&7), uint8(mode&7)
	if a.HasMask {
		a.Mask = uint8(mode >> 3 & 7)
	} else {
		a.Group = uint8(mode >> 3 & 7)
	}
	return a
}

// Who is asking, for Allows: a uid and every group it is in.
type aclWho struct {
	uid  uint32
	gids map[uint32]bool
}

// Allows is the kernel's check (acl(5), "Access check algorithm") for the
// file's owner uid and group gid: whether who may do all of need.
func (a ACL) Allows(owner, group uint32, who aclWho, need uint8) bool {
	if who.uid == owner {
		return a.Owner&need == need
	}
	for _, e := range a.Users {
		if e.ID == who.uid {
			return a.effective(e.Perm)&need == need
		}
	}
	matched := false
	if who.gids[group] {
		matched = true
		if a.effective(a.Group)&need == need {
			return true
		}
	}
	for _, e := range a.Groups {
		if who.gids[e.ID] {
			matched = true
			if a.effective(e.Perm)&need == need {
				return true
			}
		}
	}
	if matched {
		return false
	}
	return a.Other&need == need
}
