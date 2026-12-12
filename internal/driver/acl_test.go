package driver

import (
	"encoding/binary"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestPOSIXACLEncodeDecodeRoundTripAndOrdering(t *testing.T) {
	t.Parallel()

	uidMap := map[string]int{"alice": 1001, "bob": 1002, "carol": 1003}
	gidMap := map[string]int{"users": 100, "media": 200}
	revUID := invertMap(uidMap)
	revGID := invertMap(gidMap)

	// Intentionally supply entries unsorted by tag and ID, and test mask union:
	// mode 02750 => owner=rwx(7), group=r-x(5), other=---(0)
	// carol=r--(4), alice=-w-(2), users=r-x(5), media=--x(1)
	// Expected MASK = group(5) | 4 | 2 | 5 | 1 = 7 (rwx)
	in := []domain.ACLEntry{
		{Kind: "group", Name: "media", Perm: "--x"},
		{Kind: "user", Name: "carol", Perm: "r--"},
		{Kind: "user", Name: "1050", Perm: "r-x"},
		{Kind: "user", Name: "alice", Perm: "-w-"},
		{Kind: "group", Name: "users", Perm: "r-x"},
	}

	raw, err := encodePOSIXACL(0o2750, in, uidMap, gidMap)
	if err != nil {
		t.Fatalf("encodePOSIXACL failed: %v", err)
	}

	// Expected 4 base/mask entries + 3 users + 2 groups = 9 entries => 4 + 9*8 = 76 bytes
	if len(raw) != 4+9*8 {
		t.Fatalf("encoded length = %d, want %d", len(raw), 4+9*8)
	}
	if ver := binary.LittleEndian.Uint32(raw[0:4]); ver != posixACLVersion {
		t.Fatalf("header version = %d, want %d", ver, posixACLVersion)
	}

	type rawEntry struct {
		tag  uint16
		perm uint16
		id   uint32
	}
	var gotRaw []rawEntry
	for off := 4; off+8 <= len(raw); off += 8 {
		gotRaw = append(gotRaw, rawEntry{
			tag:  binary.LittleEndian.Uint16(raw[off : off+2]),
			perm: binary.LittleEndian.Uint16(raw[off+2 : off+4]),
			id:   binary.LittleEndian.Uint32(raw[off+4 : off+8]),
		})
	}

	// Verify strict Linux kernel posix_acl_valid() tag order and ascending IDs.
	wantRaw := []rawEntry{
		{tag: aclTagUserObj, perm: 7, id: aclUndefinedID},
		{tag: aclTagUser, perm: 2, id: 1001}, // alice
		{tag: aclTagUser, perm: 4, id: 1003}, // carol
		{tag: aclTagUser, perm: 5, id: 1050}, // numeric uid 1050
		{tag: aclTagGroupObj, perm: 5, id: aclUndefinedID},
		{tag: aclTagGroup, perm: 5, id: 100}, // users
		{tag: aclTagGroup, perm: 1, id: 200}, // media
		{tag: aclTagMask, perm: 7, id: aclUndefinedID},
		{tag: aclTagOther, perm: 0, id: aclUndefinedID},
	}
	for i, w := range wantRaw {
		if gotRaw[i] != w {
			t.Errorf("entry[%d] = %+v, want %+v", i, gotRaw[i], w)
		}
	}

	// Decode back and verify named/numeric resolution and canonical rwx strings.
	decoded, err := decodePOSIXACL(raw, revUID, revGID)
	if err != nil {
		t.Fatalf("decodePOSIXACL failed: %v", err)
	}
	wantDecoded := []domain.ACLEntry{
		{Kind: "user", Name: "alice", Perm: "-w-"},
		{Kind: "user", Name: "carol", Perm: "r--"},
		{Kind: "user", Name: "1050", Perm: "r-x"},
		{Kind: "group", Name: "users", Perm: "r-x"},
		{Kind: "group", Name: "media", Perm: "--x"},
	}
	if len(decoded) != len(wantDecoded) {
		t.Fatalf("len(decoded) = %d, want %d: %+v", len(decoded), len(wantDecoded), decoded)
	}
	for i, w := range wantDecoded {
		if decoded[i] != w {
			t.Errorf("decoded[%d] = %+v, want %+v", i, decoded[i], w)
		}
	}
}

func TestPOSIXACLMinimalOmitsMask(t *testing.T) {
	t.Parallel()

	raw, err := encodePOSIXACL(0o0755, nil, nil, nil)
	if err != nil {
		t.Fatalf("encodePOSIXACL minimal failed: %v", err)
	}
	// Minimal ACL has exactly 3 entries: USER_OBJ, GROUP_OBJ, OTHER (no MASK).
	if len(raw) != 4+3*8 {
		t.Fatalf("minimal encoded length = %d, want %d", len(raw), 4+3*8)
	}
	tags := []uint16{
		binary.LittleEndian.Uint16(raw[4:6]),
		binary.LittleEndian.Uint16(raw[12:14]),
		binary.LittleEndian.Uint16(raw[20:22]),
	}
	if tags[0] != aclTagUserObj || tags[1] != aclTagGroupObj || tags[2] != aclTagOther {
		t.Errorf("unexpected minimal tags: %v", tags)
	}

	decoded, err := decodePOSIXACL(raw, nil, nil)
	if err != nil {
		t.Fatalf("decodePOSIXACL minimal failed: %v", err)
	}
	if len(decoded) != 0 {
		t.Errorf("expected 0 named entries in minimal ACL, got %+v", decoded)
	}
}

func TestPOSIXACLMaskUnionCalculation(t *testing.T) {
	t.Parallel()

	// mode 00700 => group=0, user alice=r--(4), group staff=--x(1) => mask must be r-x (5).
	raw, err := encodePOSIXACL(0o0700, []domain.ACLEntry{
		{Kind: "user", Name: "alice", Perm: "r"},
		{Kind: "group", Name: "staff", Perm: "x"},
	}, map[string]int{"alice": 1001}, map[string]int{"staff": 50})
	if err != nil {
		t.Fatalf("encodePOSIXACL failed: %v", err)
	}

	foundMask := false
	for off := 4; off+8 <= len(raw); off += 8 {
		tag := binary.LittleEndian.Uint16(raw[off : off+2])
		perm := binary.LittleEndian.Uint16(raw[off+2 : off+4])
		if tag == aclTagMask {
			foundMask = true
			if perm != 5 {
				t.Fatalf("mask perm = %d, want 5 (r-x)", perm)
			}
		}
	}
	if !foundMask {
		t.Fatal("expected ACL_MASK entry in extended ACL")
	}
}

func TestPOSIXACLValidationErrors(t *testing.T) {
	t.Parallel()

	uids := map[string]int{"alice": 1001}
	gids := map[string]int{"users": 100}

	encodeCases := []struct {
		name    string
		entries []domain.ACLEntry
		wantErr string
	}{
		{
			name:    "unknown user",
			entries: []domain.ACLEntry{{Kind: "user", Name: "ghost", Perm: "rx"}},
			wantErr: "unknown ACL user",
		},
		{
			name:    "unknown group",
			entries: []domain.ACLEntry{{Kind: "group", Name: "ghostgrp", Perm: "rx"}},
			wantErr: "unknown ACL group",
		},
		{
			name:    "negative numeric uid",
			entries: []domain.ACLEntry{{Kind: "user", Name: "-1", Perm: "r"}},
			wantErr: "unknown ACL user",
		},
		{
			name: "duplicate user via name and numeric id",
			entries: []domain.ACLEntry{
				{Kind: "user", Name: "alice", Perm: "rwx"},
				{Kind: "user", Name: "1001", Perm: "rx"},
			},
			wantErr: "duplicate ACL entry",
		},
		{
			name: "duplicate group",
			entries: []domain.ACLEntry{
				{Kind: "group", Name: "users", Perm: "rx"},
				{Kind: "group", Name: "users", Perm: "rwx"},
			},
			wantErr: "duplicate ACL entry",
		},
		{
			name:    "invalid kind",
			entries: []domain.ACLEntry{{Kind: "other", Name: "alice", Perm: "r"}},
			wantErr: "invalid ACL kind",
		},
		{
			name:    "invalid permission characters",
			entries: []domain.ACLEntry{{Kind: "user", Name: "alice", Perm: "rwz"}},
			wantErr: "invalid ACL permission",
		},
	}

	for _, tc := range encodeCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := encodePOSIXACL(0o0755, tc.entries, uids, gids)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	t.Run("decode rejects malformed buffers", func(t *testing.T) {
		if _, err := decodePOSIXACL([]byte{2, 0}, nil, nil); err == nil {
			t.Error("expected error for short buffer")
		}
		badVer := make([]byte, 4)
		binary.LittleEndian.PutUint32(badVer, 1)
		if _, err := decodePOSIXACL(badVer, nil, nil); err == nil {
			t.Error("expected error for unsupported version")
		}
		badLen := make([]byte, 7)
		binary.LittleEndian.PutUint32(badLen, 2)
		if _, err := decodePOSIXACL(badLen, nil, nil); err == nil {
			t.Error("expected error for misaligned length")
		}
		badTag := make([]byte, 12)
		binary.LittleEndian.PutUint32(badTag[0:4], 2)
		binary.LittleEndian.PutUint16(badTag[4:6], 0x99)
		if _, err := decodePOSIXACL(badTag, nil, nil); err == nil {
			t.Error("expected error for unknown tag")
		}
	})
}
