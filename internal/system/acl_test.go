package system

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

// entry builds one 8-byte list entry.
func entry(tag uint16, perm uint16, id uint32) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint16(b, tag)
	binary.LittleEndian.PutUint16(b[2:], perm)
	binary.LittleEndian.PutUint32(b[4:], id)
	return b
}

func rawACL(entries ...[]byte) []byte {
	out := []byte{2, 0, 0, 0}
	for _, e := range entries {
		out = append(out, e...)
	}
	return out
}

// What setfacl -m u:1001:rw-,g:1100:r-x writes on a folder of mode 0750,
// as getfacl shows it: user::rwx user:1001:rw- group::r-x group:1100:r-x
// mask::rwx other::---.
var sampleRaw = rawACL(
	entry(aclUserObj, 7, aclUndefinedID),
	entry(aclUser, 6, 1001),
	entry(aclGroupObj, 5, aclUndefinedID),
	entry(aclGroup, 5, 1100),
	entry(aclMask, 7, aclUndefinedID),
	entry(aclOther, 0, aclUndefinedID),
)

func TestACLEncodeMatchesTheKernelFormat(t *testing.T) {
	a := ACL{Owner: 7, Group: 5, Other: 0, Users: []ACLID{{1001, 6}}, Groups: []ACLID{{1100, 5}}}
	a.CalcMask()
	if !a.HasMask || a.Mask != 7 {
		t.Fatalf("mask %v %d", a.HasMask, a.Mask)
	}
	got, err := a.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, sampleRaw) {
		t.Errorf("encoded\n%x\nwant\n%x", got, sampleRaw)
	}
	back, err := DecodeACL(got)
	if err != nil {
		t.Fatal(err)
	}
	if back.Owner != 7 || back.Group != 5 || back.Other != 0 || back.Mask != 7 || len(back.Users) != 1 || back.Users[0] != (ACLID{1001, 6}) || back.Groups[0] != (ACLID{1100, 5}) {
		t.Errorf("decoded %+v", back)
	}
	if back.modeBits() != 0o770 {
		t.Errorf("mode bits %o: with a mask the group bits are the mask", back.modeBits())
	}
}

func TestACLEncodeSortsNamedEntries(t *testing.T) {
	a := ACL{Owner: 7, Group: 5, Users: []ACLID{{1003, 4}, {1001, 6}}, Groups: []ACLID{{1200, 4}, {1100, 5}}}
	a.CalcMask()
	got, err := a.Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := rawACL(
		entry(aclUserObj, 7, aclUndefinedID), entry(aclUser, 6, 1001), entry(aclUser, 4, 1003),
		entry(aclGroupObj, 5, aclUndefinedID), entry(aclGroup, 5, 1100), entry(aclGroup, 4, 1200),
		entry(aclMask, 7, aclUndefinedID), entry(aclOther, 0, aclUndefinedID))
	if !bytes.Equal(got, want) {
		t.Errorf("encoded\n%x\nwant\n%x", got, want)
	}
}

func TestACLMinimalHasNoMask(t *testing.T) {
	a := aclFromMode(0o2750)
	a.CalcMask()
	if a.Extended() || a.HasMask {
		t.Errorf("%+v", a)
	}
	got, err := a.Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := rawACL(entry(aclUserObj, 7, aclUndefinedID), entry(aclGroupObj, 5, aclUndefinedID), entry(aclOther, 0, aclUndefinedID))
	if !bytes.Equal(got, want) {
		t.Errorf("%x", got)
	}
	// Taking the last named entry away drops the mask again.
	b := ACL{Owner: 7, Group: 5, Users: []ACLID{{1001, 7}}}
	b.CalcMask()
	b.Users = nil
	b.CalcMask()
	if b.HasMask {
		t.Error("mask kept with nothing named")
	}
}

func TestACLRefusesInvalidLists(t *testing.T) {
	for name, a := range map[string]ACL{
		"named without a mask": {Owner: 7, Users: []ACLID{{1001, 7}}},
		"user twice":           {Owner: 7, HasMask: true, Mask: 7, Users: []ACLID{{1001, 7}, {1001, 5}}},
		"group twice":          {Owner: 7, HasMask: true, Mask: 7, Groups: []ACLID{{100, 7}, {100, 5}}},
		"bad bits":             {Owner: 9},
		"undefined id":         {HasMask: true, Users: []ACLID{{aclUndefinedID, 7}}},
	} {
		if _, err := a.Encode(); err == nil {
			t.Errorf("%s: encoded", name)
		}
	}
}

func TestDecodeACLRefusals(t *testing.T) {
	u := entry(aclUserObj, 7, aclUndefinedID)
	g := entry(aclGroupObj, 5, aclUndefinedID)
	o := entry(aclOther, 0, aclUndefinedID)
	for name, tt := range map[string]struct {
		raw  []byte
		want string
	}{
		"short":          {[]byte{2, 0, 0}, "not 4 plus"},
		"cut entry":      {append(rawACL(u, g, o), 1, 2), "not 4 plus"},
		"version 1":      {append([]byte{1, 0, 0, 0}, append(append(u, g...), o...)...), "version 1"},
		"unknown tag":    {rawACL(u, g, entry(0x40, 0, 0), o), "unknown tag"},
		"bad permission": {rawACL(u, g, entry(aclOther, 8, aclUndefinedID)), "permission 8"},
		"out of order":   {rawACL(g, u, o), "out of order"},
		"owner twice":    {rawACL(u, u, g, o), "twice"},
		"no other":       {rawACL(u, g), "no other"},
		"no owner":       {rawACL(g, o), "no owner"},
		"no group":       {rawACL(u, o), "no owning group"},
		"no mask":        {rawACL(u, entry(aclUser, 7, 1001), g, o), "needs a mask"},
	} {
		if _, err := DecodeACL(tt.raw); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want %q", name, err, tt.want)
		}
	}
	if _, err := DecodeACL(rawACL(u, g, o)); err != nil {
		t.Errorf("minimal: %v", err)
	}
}

// The kernel takes named entries in any order and an id twice (its check
// uses the first that matches); Decode reads such a list, sorted, keeping
// the first of a pair.
func TestDecodeACLTakesWhatTheKernelTakes(t *testing.T) {
	u := entry(aclUserObj, 7, aclUndefinedID)
	g := entry(aclGroupObj, 5, aclUndefinedID)
	o := entry(aclOther, 0, aclUndefinedID)
	m := entry(aclMask, 7, aclUndefinedID)
	a, err := DecodeACL(rawACL(u, entry(aclUser, 7, 1002), entry(aclUser, 5, 1001), entry(aclUser, 4, 1002),
		g, entry(aclGroup, 4, 300), entry(aclGroup, 6, 200), entry(aclGroup, 7, 300), m, o))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Users) != 2 || a.Users[0] != (ACLID{1001, 5}) || a.Users[1] != (ACLID{1002, 7}) {
		t.Errorf("users %+v", a.Users)
	}
	if len(a.Groups) != 2 || a.Groups[0] != (ACLID{200, 6}) || a.Groups[1] != (ACLID{300, 4}) {
		t.Errorf("groups %+v", a.Groups)
	}
	if _, err := a.Encode(); err != nil {
		t.Errorf("written back: %v", err)
	}
}

// The access check of acl(5), case by case.
func TestACLAllows(t *testing.T) {
	// Owner 1000 rwx, alice (1001) rw- but the mask is r-x, group 100 r-x,
	// group family (1100) rwx, other ---.
	a := ACL{Owner: 7, Group: 5, Other: 0, HasMask: true, Mask: 5, Users: []ACLID{{1001, 6}}, Groups: []ACLID{{1100, 7}}}
	who := func(uid uint32, gids ...uint32) aclWho {
		w := aclWho{uid: uid, gids: map[uint32]bool{}}
		for _, g := range gids {
			w.gids[g] = true
		}
		return w
	}
	for name, tt := range map[string]struct {
		w    aclWho
		need uint8
		want bool
	}{
		"owner writes":                   {who(1000), permW | permX, true},
		"owner is not limited by mask":   {who(1000, 1100), permW, true},
		"alice is cut to read by mask":   {who(1001), permR, true},
		"alice cannot write (mask)":      {who(1001), permW, false},
		"alice cannot enter (her entry)": {who(1001), permX, false},
		"a named user ignores groups":    {who(1001, 1100), permX, false},
		"group member reads":             {who(1005, 100), permR | permX, true},
		"family masked to r-x":           {who(1006, 1100), permW, false},
		"family reads":                   {who(1006, 1100), permR | permX, true},
		"a matching group denies":        {who(1007, 100), permW, false},
		"everyone else nothing":          {who(1008), permR, false},
	} {
		if got := a.Allows(1000, 100, tt.w, tt.need); got != tt.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	// Without a mask, entries give what they say; other applies to the rest.
	b := ACL{Owner: 7, Group: 0, Other: 5}
	if !b.Allows(1, 2, who(3), permR|permX) || b.Allows(1, 2, who(3, 2), permR) {
		t.Error("other or owning group without a mask")
	}
}

func TestACLWithMode(t *testing.T) {
	a := ACL{Owner: 7, Group: 5, HasMask: true, Mask: 7, Users: []ACLID{{1001, 7}}}
	b := a.withMode(0o750)
	if b.Owner != 7 || b.Mask != 5 || b.Group != 5 || b.Other != 0 {
		t.Errorf("%+v: chmod goes to the mask when there is one", b)
	}
	c := aclFromMode(0o755).withMode(0o700)
	if c.Group != 0 || c.Other != 0 {
		t.Errorf("%+v", c)
	}
}
