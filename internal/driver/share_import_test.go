package driver

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

var updateGolden = flag.Bool("update", false, "rewrite golden files")

// fixtureSources reads an import fixture: dir holds files at the paths the
// host would read them from (dir/etc/samba/smb.conf, dir/etc/exports, ...).
func fixtureSources(t *testing.T, dir string, users []string) importSources {
	t.Helper()
	root, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	read := func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(root, p)) }
	glob := func(pattern string) ([]string, error) {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		for i, m := range matches {
			matches[i] = strings.TrimPrefix(m, root)
		}
		return matches, err
	}
	cfg := domain.SystemConfig{
		SambaMain:    "/etc/samba/smb.conf",
		SambaInclude: "/etc/samba/diskyard.conf",
		NFSExports:   "/etc/exports.d/diskyard.exports",
	}
	return readImportSources(cfg, read, glob, users)
}

func importByName(list []domain.ImportableShare) map[string]domain.ImportableShare {
	out := map[string]domain.ImportableShare{}
	for _, imp := range list {
		out[imp.Share.Name] = imp
	}
	return out
}

func joined(imp domain.ImportableShare) string {
	return strings.Join(append(append([]string{imp.Unsupported}, imp.Restrictions...), imp.Warnings...), "\n")
}

// The whole mapping of a real-world smb.conf (with includes, [homes],
// [printers], %U paths and continuation lines) and exports files is pinned in
// a golden file: fixtures in, expected shares and warnings out.
func TestImportHomeNASFixtureGolden(t *testing.T) {
	dir := "testdata/import/home-nas"
	got := buildImportableShares(fixtureSources(t, dir, []string{"alice", "bob", "carol", "dave", "erin"}), []domain.Share{{Name: "Existing", Path: "/srv/existing"}})
	raw, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	golden := filepath.Join(dir, "expected.json")
	if *updateGolden {
		if err := os.WriteFile(golden, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden (run with -update to create it): %v", err)
	}
	if string(want) != string(raw) {
		t.Fatalf("import of %s differs from %s (run with -update after checking the change):\n%s", dir, golden, raw)
	}
}

// The security properties of that mapping, stated one by one so that a
// golden update cannot quietly accept a share more open than the original.
func TestImportNeverWidensAccess(t *testing.T) {
	got := importByName(buildImportableShares(fixtureSources(t, "testdata/import/home-nas", []string{"alice", "bob", "carol", "dave", "erin"}), nil))

	// Diskyard's own include and exports file are never offered back.
	if _, ok := got["managed"]; ok {
		t.Error("diskyard's own include file was read as hand-written")
	}
	// [homes], [printers] and per-user paths cannot be imported.
	for _, name := range []string{"homes", "printers", "peruser"} {
		if got[name].Unsupported == "" {
			t.Errorf("%s: want unsupported, got %+v", name, got[name])
		}
	}
	// @staff is a group: never a user named "staff"; the lost group is a
	// restriction needing acknowledgement.
	staff := got["staff"]
	if _, ok := staff.Share.SMB.Users["staff"]; ok {
		t.Errorf("group @staff became a user: %v", staff.Share.SMB.Users)
	}
	if staff.Share.SMB.Access != domain.AccessPrivate || staff.Share.SMB.Users["alice"] != domain.PermRO {
		t.Errorf("staff SMB = %+v", staff.Share.SMB)
	}
	if len(staff.Restrictions) == 0 || !strings.Contains(joined(staff), "@staff") {
		t.Errorf("staff must report the group as a restriction: %q", joined(staff))
	}
	if staff.Share.SMB.ForceGroup != "staff" || staff.Share.SMB.CreateMask != "0660" || staff.Share.SMB.DirectoryMask != "0770" {
		t.Errorf("force group and masks not carried over: %+v", staff.Share.SMB)
	}
	// hosts allow, invalid users and veto files are restrictions.
	if !strings.Contains(strings.Join(got["scans"].Restrictions, "\n"), "hosts allow") ||
		!strings.Contains(strings.Join(got["scans"].Restrictions, "\n"), "invalid users") {
		t.Errorf("scans restrictions = %v", got["scans"].Restrictions)
	}
	if !strings.Contains(strings.Join(got["media"].Restrictions, "\n"), "veto files") {
		t.Errorf("media restrictions = %v", got["media"].Restrictions)
	}
	// A share switched off stays a restriction (importing turns it on).
	if !strings.Contains(strings.Join(got["photos"].Restrictions, "\n"), "available = no") {
		t.Errorf("photos restrictions = %v", got["photos"].Restrictions)
	}
	// Read-only guest share with a writer is secure, never public; it keeps
	// browseable = no and the continuation-line comment.
	media := got["media"]
	if media.Share.SMB.Access != domain.AccessSecure || media.Share.SMB.Users["alice"] != domain.PermRW || media.Share.SMB.Browseable {
		t.Errorf("media SMB = %+v", media.Share.SMB)
	}
	if !strings.HasPrefix(media.Share.Comment, "Films and") || !strings.HasSuffix(media.Share.Comment, "music") {
		t.Errorf("media comment = %q", media.Share.Comment)
	}
	// Recycle bin and Time Machine carried over.
	if !got["public"].Share.SMB.RecycleBin || got["public"].Share.SMB.Access != domain.AccessPublic {
		t.Errorf("public SMB = %+v", got["public"].Share.SMB)
	}
	tm := got["timemachine"].Share.SMB
	if !tm.TimeMachine || tm.TimeMachineMaxGB != 1024 || tm.Users["carol"] != domain.PermRW {
		t.Errorf("timemachine SMB = %+v", tm)
	}
	// "Any signed-in user" lists today's accounts; read list keeps dave
	// read-only... unless he is in the write list too (smb.conf(5)).
	team := got["team"]
	if team.Share.SMB.Access != domain.AccessPrivate || len(team.Share.SMB.Users) != 5 || team.Share.SMB.Users["dave"] != domain.PermRW {
		t.Errorf("team SMB = %+v", team.Share.SMB)
	}
	if team.Share.SMB.Extra["inherit permissions"] != "yes" {
		t.Errorf("inherit permissions not carried over as an extra: %v", team.Share.SMB.Extra)
	}

	// NFS: no options means read-only with root squash (exports(5)).
	plain := got["plain"].Share.NFS
	if len(plain.Clients) != 1 || !plain.Clients[0].ReadOnly || plain.Clients[0].Squash != domain.SquashRoot || plain.Clients[0].Async {
		t.Errorf("plain NFS = %+v", plain)
	}
	// -opts set the line's defaults; a client's own options win.
	def := got["defaults"].Share.NFS.Clients
	if len(def) != 2 || def[0].ReadOnly || !def[0].Async || !def[1].ReadOnly {
		t.Errorf("defaults NFS = %+v", def)
	}
	// Merged into the SMB share on the same folder, with continuation lines,
	// all_squash, anon ids and fsid.
	mn := got["media"].Share.NFS
	if !mn.Enabled || mn.FSID != 7 || len(mn.Clients) != 2 {
		t.Fatalf("media NFS = %+v", mn)
	}
	if c := mn.Clients[0]; c.ReadOnly || c.Squash != domain.SquashAll || c.AnonUID == nil || *c.AnonUID != 1000 || c.AnonGID == nil || *c.AnonGID != 100 {
		t.Errorf("media NFS client 0 = %+v", c)
	}
	if c := mn.Clients[1]; !c.ReadOnly || c.Squash != domain.SquashNone || !c.Async {
		t.Errorf("media NFS client 1 = %+v", c)
	}
	// Quoted path with a space.
	if ws := got["with-space"]; ws.Share.Path != "/srv/with space" || ws.Unsupported != "" {
		t.Errorf("quoted export path: %+v", ws)
	}
	// Kerberos and subtree_check are restrictions; a netgroup-like client
	// that cannot be represented loses access (a warning).
	if !strings.Contains(strings.Join(got["krb"].Restrictions, "\n"), "sec=krb5p") {
		t.Errorf("krb restrictions = %v", got["krb"].Restrictions)
	}
	if !strings.Contains(strings.Join(got["photos-nfs"].Restrictions, "\n"), "subtree_check") {
		t.Errorf("photos-nfs restrictions = %v", got["photos-nfs"].Restrictions)
	}
	// Every importable share says which hand-written lines to remove.
	if len(got["media"].RemoveFrom) != 2 {
		t.Errorf("media removeFrom = %v", got["media"].RemoveFrom)
	}
	// Problems with an include are shown on every share.
	if !strings.Contains(joined(got["public"]), "smb.conf.%m") {
		t.Errorf("unread include not reported: %q", joined(got["public"]))
	}
}

func TestImportRefusesAnyUserShareWithoutAccounts(t *testing.T) {
	lines := []smbLine{{File: "/etc/samba/smb.conf", Text: "[data]"}, {File: "/etc/samba/smb.conf", Text: "path = /srv/data"}, {File: "/etc/samba/smb.conf", Text: "read only = no"}}
	got := buildImportableShares(importSources{SMB: lines}, nil)
	if len(got) != 1 || got[0].Unsupported == "" {
		t.Fatalf("a share open to every signed-in user with no known account must not be importable: %+v", got)
	}
}

func TestImportSkipsAlreadyManagedShares(t *testing.T) {
	src := fixtureSources(t, "testdata/import/home-nas", []string{"alice"})
	got := importByName(buildImportableShares(src, []domain.Share{{Name: "media", Path: "/srv/media"}, {Name: "x", Path: "/srv/plain"}}))
	if _, ok := got["media"]; ok {
		t.Error("managed share offered again")
	}
	if _, ok := got["plain"]; ok {
		t.Error("export of a managed folder offered again")
	}
}
