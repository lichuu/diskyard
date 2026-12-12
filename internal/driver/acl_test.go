package driver

import (
	"encoding/binary"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestPOSIXACLEncodeDecodeRoundTripAndOrdering(t *testing.T) {
	t.Parallel()
	in := aclList{userObj: 7, groupObj: 5, other: 0, mask: 7, hasMask: true, named: []aclNamed{
		{tag: aclTagGroup, id: 200, perm: 1},
		{tag: aclTagUser, id: 1003, perm: 4},
		{tag: aclTagUser, id: 1050, perm: 5},
		{tag: aclTagUser, id: 1001, perm: 2},
		{tag: aclTagGroup, id: 100, perm: 5},
	}}
	raw := encodeACL(in)
	if ver := binary.LittleEndian.Uint32(raw[0:4]); ver != posixACLVersion {
		t.Fatalf("header version = %d", ver)
	}
	type rawEntry struct {
		tag, perm uint16
		id        uint32
	}
	var got []rawEntry
	for off := 4; off+8 <= len(raw); off += 8 {
		got = append(got, rawEntry{binary.LittleEndian.Uint16(raw[off:]), binary.LittleEndian.Uint16(raw[off+2:]), binary.LittleEndian.Uint32(raw[off+4:])})
	}
	// The kernel's posix_acl_valid() order with ascending ids.
	want := []rawEntry{
		{aclTagUserObj, 7, aclUndefinedID},
		{aclTagUser, 2, 1001}, {aclTagUser, 4, 1003}, {aclTagUser, 5, 1050},
		{aclTagGroupObj, 5, aclUndefinedID},
		{aclTagGroup, 5, 100}, {aclTagGroup, 1, 200},
		{aclTagMask, 7, aclUndefinedID},
		{aclTagOther, 0, aclUndefinedID},
	}
	if len(got) != len(want) {
		t.Fatalf("entries = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	back, err := decodeACL(raw)
	if err != nil {
		t.Fatal(err)
	}
	sortNamed(in.named)
	if !back.equal(&in) {
		t.Fatalf("round trip changed the list: %+v", back)
	}
}

func TestPOSIXACLMinimalOmitsMask(t *testing.T) {
	t.Parallel()
	raw := encodeACL(aclList{userObj: 7, groupObj: 5, other: 5})
	if len(raw) != 4+3*8 {
		t.Fatalf("minimal encoded length = %d, want %d", len(raw), 4+3*8)
	}
}

// The mask read back is kept apart from the owning group: a folder at
// 0750 with bob:rwx reports group r-x and mask rwx, and re-saving that
// changes nothing.
func TestDesiredKeepsTheOwningGroupApartFromTheMask(t *testing.T) {
	t.Parallel()
	bob := []aclNamed{{tag: aclTagUser, id: 1002, perm: 7}}
	cur := permState{uid: 1000, gid: 100, mode: 0o750, access: &aclList{userObj: 7, groupObj: 5, other: 0, named: bob, mask: 7, hasMask: true}}
	mode := uint32(0o750)
	same := append([]aclNamed(nil), bob...)
	plan := permPlan{mode: &mode, named: &same}
	if next := plan.desired(cur, true); !next.equal(cur) {
		t.Fatalf("re-saving what was read changes the folder: %+v -> %+v", cur, next)
	}
	none := []aclNamed{}
	plan.named = &none
	next := plan.desired(cur, true)
	if next.access != nil || next.mode != 0o750 {
		t.Fatalf("removing bob must leave group r-x and no ACL, got mode %04o acl %+v", next.mode, next.access)
	}
	if next.diskMode() != 0o750 {
		t.Fatalf("disk mode = %04o, want 0750", next.diskMode())
	}
}

func TestDesiredNarrowedMaskIsKeptUntilSomethingItCoversChanges(t *testing.T) {
	t.Parallel()
	alice := []aclNamed{{tag: aclTagUser, id: 1001, perm: 7}}
	cur := permState{mode: 0o770, access: &aclList{userObj: 7, groupObj: 7, named: alice, mask: 5, hasMask: true}}
	mode := uint32(0o770)
	same := append([]aclNamed(nil), alice...)
	if next := (permPlan{mode: &mode, named: &same}).desired(cur, true); next.access.mask != 5 {
		t.Fatalf("unchanged entries must keep the narrowed mask, got %o", next.access.mask)
	}
	more := append(append([]aclNamed(nil), alice...), aclNamed{tag: aclTagUser, id: 1002, perm: 4})
	if next := (permPlan{mode: &mode, named: &more}).desired(cur, true); next.access.mask != 7 {
		t.Fatalf("a new entry recomputes the mask as setfacl does, got %o", next.access.mask)
	}
}

func TestDesiredOnFilesNeverAddsExecuteOrSetIDBits(t *testing.T) {
	t.Parallel()
	mode := uint32(0o2775)
	named := []aclNamed{{tag: aclTagUser, id: 1002, perm: 7}}
	plan := permPlan{mode: &mode, named: &named}
	photo := plan.desired(permState{mode: 0o644}, false)
	if photo.mode != 0o664 {
		t.Fatalf("a 0644 file under 2775 became %04o, want 0664", photo.mode)
	}
	if photo.access.named[0].perm != 6 || photo.access.mask != 6 {
		t.Fatalf("a named rwx entry on a file with no execute bit must be rw-, got %+v", photo.access)
	}
	script := plan.desired(permState{mode: 0o700}, false)
	if script.mode != 0o764 {
		t.Fatalf("an executable 0700 file under 2775 became %04o, want 0764 (x only where it was)", script.mode)
	}
	dir := plan.desired(permState{mode: 0o755}, true)
	if dir.mode != 0o2775 {
		t.Fatalf("a folder inside gets the folder mode, got %04o", dir.mode)
	}
	uid := uint32(1001)
	chowned := permPlan{uid: &uid}.desired(permState{uid: 1000, mode: 0o4755}, false)
	if chowned.mode != 0o755 {
		t.Fatalf("a set-user-ID file changing owner must lose the bit, got %04o", chowned.mode)
	}
}

func TestResolveNamedAcceptsOnlyExistingNumericIDs(t *testing.T) {
	t.Parallel()
	names := idNames{uidByName: map[string]int{"alice": 1001}, gidByName: map[string]int{"users": 100}}
	existing := &aclList{named: []aclNamed{{tag: aclTagUser, id: 1050, perm: 5}}}
	if _, err := names.resolveNamed([]domain.ACLEntry{{Kind: "user", Name: "1050", Perm: "r-x"}}, existing); err != nil {
		t.Fatalf("an entry the folder already has for a gone account must be kept: %v", err)
	}
	for _, tc := range []struct {
		entries []domain.ACLEntry
		want    string
	}{
		{[]domain.ACLEntry{{Kind: "user", Name: "ghost", Perm: "rx"}}, "unknown ACL user"},
		{[]domain.ACLEntry{{Kind: "group", Name: "ghostgrp", Perm: "rx"}}, "unknown ACL group"},
		{[]domain.ACLEntry{{Kind: "user", Name: "4242", Perm: "r"}}, "unknown ACL user"},
		{[]domain.ACLEntry{{Kind: "user", Name: "alice", Perm: "rwx"}, {Kind: "user", Name: "1001", Perm: "rx"}}, "unknown ACL user"},
		{[]domain.ACLEntry{{Kind: "group", Name: "users", Perm: "rx"}, {Kind: "group", Name: "users", Perm: "rwx"}}, "duplicate ACL entry"},
		{[]domain.ACLEntry{{Kind: "user", Name: "alice", Perm: "rwz"}}, "invalid permission"},
	} {
		if _, err := names.resolveNamed(tc.entries, existing); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: expected error containing %q, got %v", tc.entries, tc.want, err)
		}
	}
	if _, err := resolveID("owner", "1000", map[string]int{}, 1000); err != nil {
		t.Fatalf("an owner shown as a bare number (no passwd entry) must be accepted unchanged: %v", err)
	}
	if _, err := resolveID("owner", "1234", map[string]int{}, 1000); err == nil {
		t.Fatal("a typed number that is not the current owner must be refused")
	}
}

func TestDecodeACLRejectsMalformedBuffers(t *testing.T) {
	t.Parallel()
	if _, err := decodeACL([]byte{2, 0}); err == nil {
		t.Error("expected error for short buffer")
	}
	badVer := make([]byte, 4)
	binary.LittleEndian.PutUint32(badVer, 1)
	if _, err := decodeACL(badVer); err == nil {
		t.Error("expected error for unsupported version")
	}
	badLen := make([]byte, 7)
	binary.LittleEndian.PutUint32(badLen, 2)
	if _, err := decodeACL(badLen); err == nil {
		t.Error("expected error for misaligned length")
	}
	badTag := make([]byte, 12)
	binary.LittleEndian.PutUint32(badTag[0:4], 2)
	binary.LittleEndian.PutUint16(badTag[4:6], 0x99)
	if _, err := decodeACL(badTag); err == nil {
		t.Error("expected error for unknown tag")
	}
}
