package system

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"diskyard/internal/render"
)

// debianDuplicate is what exportfs (nfs-utils 2.8.3, Debian 13; the same in
// 2.6.4 on Ubuntu 24.04 and 3.2.1 on Arch) wrote, with exit status 1 and the
// exports loaded, for a line in /etc/exports and the same client and folder
// in diskyard's file. The other messages below are copied from those
// versions too.
const debianDuplicate = "exportfs: duplicated export entries:\nexportfs: \t127.0.0.1:/srv/handmade\nexportfs: \t127.0.0.1:/srv/handmade\n"

// The messages below are what "exportfs -ra" wrote, with exit status 1, in
// Debian 13 (nfs-utils 2.8.3), Ubuntu 24.04 (2.6.4) and Arch (3.2.1)
// containers alike, for one bad line in /etc/exports or in diskyard's file.
const (
	ownExports     = "/etc/exports.d/diskyard.exports"
	exportsMissing = "exportfs: Failed to stat /srv/gone: No such file or directory\n"
	exportsKeyword = "exportfs: /etc/exports:1: unknown keyword \"bogus\"\n\n"
	exportsAnonuid = "exportfs: /etc/exports: 1: bad anonuid \"anonuid=abc\"\n\n"
	exportsSyntax  = "exportfs: /etc/exports:1: syntax error: bad option list\n"
	exportsNotDir  = "exportfs: /srv/afile is not a directory. Remote access will fail\n"
	exportsPrefix  = "exportfs: Invalid prefix `33' for 192.0.2.0/33\nexportfs: Invalid prefix `33' for 192.0.2.0/33\n"
	exportsFlavor  = "exportfs: unknown flavor bogus\n\n"
	exportsOurs    = "exportfs: /etc/exports.d/diskyard.exports:2: unknown keyword \"bogus\"\n\nexportfs: Failed to stat /srv/gone3: No such file or directory\n"
)

func TestReadExportfs(t *testing.T) {
	own := map[string]bool{"/srv/handmade": true, "/srv/gone3": true, "/srv/a b": true}
	type verdict struct {
		dups    []exportDuplicate
		ours    []string
		foreign []exportsNote
		other   []string
	}
	for _, tc := range []struct {
		name string
		res  Result
		want verdict
	}{
		{"success", Result{Stderr: "exportfs: anything at all\n"}, verdict{}},
		{"duplicate only", Result{Stderr: debianDuplicate, Code: 1}, verdict{dups: []exportDuplicate{{"127.0.0.1", "/srv/handmade"}}}},
		{"incompatible duplicate", Result{Code: 1, Stderr: "exportfs: incompatible duplicated export entries:\n" +
			"exportfs: \t192.0.2.0/24:/srv/a b (0x425) [IGNORED]\nexportfs: \t192.0.2.0/24:/srv/a b (0x421)\n"},
			verdict{dups: []exportDuplicate{{"192.0.2.0/24", "/srv/a b"}}}},
		{"IPv6 network", Result{Code: 1, Stderr: "exportfs: duplicated export entries:\nexportfs: \t2001:db8::/32:/srv/x\nexportfs: \t2001:db8::/32:/srv/x\n"},
			verdict{dups: []exportDuplicate{{"2001:db8::/32", "/srv/x"}}}},
		{"two duplicates and a warning", Result{Code: 1, Stderr: debianDuplicate +
			"exportfs: No host name given with /srv/y (rw), suggest *(rw) to avoid warning\n" +
			"exportfs: duplicated export entries:\nexportfs: \t*:/srv/y\nexportfs: \t*:/srv/y\n"},
			verdict{dups: []exportDuplicate{{"127.0.0.1", "/srv/handmade"}, {"*", "/srv/y"}}}},
		{"Ubuntu's subtree note beside a duplicate", Result{Code: 1, Stderr: "exportfs: /etc/exports [1]: Neither 'subtree_check' or 'no_subtree_check' specified for export \"127.0.0.1:/srv/handmade\".\n" +
			"  Assuming default behaviour ('no_subtree_check').\n  NOTE: this default has changed since nfs-utils version 1.0.x\n\n" + debianDuplicate},
			verdict{dups: []exportDuplicate{{"127.0.0.1", "/srv/handmade"}}}},
		{"a bad option in diskyard's file", Result{Code: 1, Stderr: debianDuplicate + exportsOurs},
			verdict{dups: []exportDuplicate{{"127.0.0.1", "/srv/handmade"}}, ours: []string{
				"exportfs: /etc/exports.d/diskyard.exports:2: unknown keyword \"bogus\"", "exportfs: Failed to stat /srv/gone3: No such file or directory"}}},
		{"a folder only a person exports is missing", Result{Code: 1, Stderr: debianDuplicate + exportsMissing},
			verdict{dups: []exportDuplicate{{"127.0.0.1", "/srv/handmade"}}, foreign: []exportsNote{{msg: "exportfs: Failed to stat /srv/gone: No such file or directory", path: "/srv/gone"}}}},
		{"a folder diskyard exports is missing", Result{Code: 1, Stderr: "exportfs: Failed to stat /srv/a b: No such file or directory\n"},
			verdict{ours: []string{"exportfs: Failed to stat /srv/a b: No such file or directory"}}},
		{"unknown keyword in /etc/exports", Result{Code: 1, Stderr: exportsKeyword},
			verdict{foreign: []exportsNote{{msg: "exportfs: /etc/exports:1: unknown keyword \"bogus\"", file: "/etc/exports", line: 1}}}},
		{"bad anonuid in /etc/exports", Result{Code: 1, Stderr: exportsAnonuid},
			verdict{foreign: []exportsNote{{msg: "exportfs: /etc/exports: 1: bad anonuid \"anonuid=abc\"", file: "/etc/exports", line: 1}}}},
		{"syntax error in /etc/exports", Result{Code: 1, Stderr: exportsSyntax},
			verdict{foreign: []exportsNote{{msg: "exportfs: /etc/exports:1: syntax error: bad option list", file: "/etc/exports", line: 1}}}},
		{"a file, not a folder", Result{Code: 1, Stderr: exportsNotDir},
			verdict{foreign: []exportsNote{{msg: "exportfs: /srv/afile is not a directory. Remote access will fail", path: "/srv/afile"}}}},
		{"names nothing, said twice", Result{Code: 1, Stderr: exportsPrefix}, verdict{other: []string{"exportfs: Invalid prefix `33' for 192.0.2.0/33"}}},
		{"unknown flavor", Result{Code: 1, Stderr: exportsFlavor}, verdict{other: []string{"exportfs: unknown flavor bogus"}}},
		{"a warning is no reason to exit 1", Result{Code: 1, Stderr: "exportfs: Failed to resolve nohost\n"}, verdict{other: []string{"exportfs: Failed to resolve nohost"}}},
		{"exit 1 and silence", Result{Code: 1}, verdict{other: []string{"exportfs exited with status 1"}}},
		{"header without its entries", Result{Code: 1, Stderr: "exportfs: duplicated export entries:\nexportfs: something else\n"},
			verdict{other: []string{"exportfs: duplicated export entries:", "exportfs: something else"}}},
	} {
		v := readExportfs(tc.res, ownExports, own)
		got := verdict{v.dups, v.ours, v.foreign, v.other}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.name, got, tc.want)
		}
		if refused := v.refusal() != nil; refused != (len(tc.want.ours)+len(tc.want.other) > 0) {
			t.Errorf("%s: refusal %v", tc.name, v.refusal())
		}
	}
}

// An import leaves the hand-written line in place: exportfs reports the
// duplicate and exits 1, but loads the exports, so the change stands.
func TestApplyDuplicateOfHandWrittenExportIsNoRejection(t *testing.T) {
	s, r, dir := newSys(t)
	st := bothState(dir)
	path := st.Shares[0].Path
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" {
			return Result{Code: 1, Stderr: "exportfs: duplicated export entries:\nexportfs: \t*:" + path + "\nexportfs: \t*:" + path + "\n"}, true
		}
		return Result{}, false
	}}
	warnings, err := s.Apply(ctx, st)
	if err != nil {
		t.Fatalf("a duplicate of a hand-written line failed the change: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("a duplicate of a folder diskyard exports is for status, not a warning on every save: %q", warnings)
	}
	if got := readFile(t, s.Cfg.NFSExports); got != render.NFS(st) {
		t.Fatalf("exports file not written:\n%s", got)
	}
	if readFile(t, s.Cfg.SambaInclude) != render.Samba(st) {
		t.Fatal("the Samba file was not moved into place")
	}
}

// A duplicate only hand-written lines make is said once per save, since no
// status covers it.
func TestApplyHandWrittenDuplicateIsAWarning(t *testing.T) {
	s, r, dir := newSys(t)
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" {
			return Result{Code: 1, Stderr: "exportfs: duplicated export entries:\nexportfs: \t192.0.2.7:/srv/other\nexportfs: \t192.0.2.7:/srv/other\n"}, true
		}
		return Result{}, false
	}}
	warnings, err := s.Apply(ctx, bothState(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "/srv/other is exported to 192.0.2.7 twice") {
		t.Fatalf("warnings %q", warnings)
	}
}

// A folder diskyard exports that is gone still rolls back, and the rollback's reload, which sees
// the same hand-written duplicate in the old file, is not a second failure.
func TestApplyRejectionBesideDuplicateRollsBack(t *testing.T) {
	s, r, dir := newSys(t)
	const oldNFS = "# old exports\n/srv/handmade 127.0.0.1(rw)\n"
	writeFile(t, s.Cfg.NFSExports, oldNFS)
	gone := bothState(dir).Shares[0].Path
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		switch {
		case tool == "exportfs" && n == 1:
			return Result{Code: 1, Stderr: debianDuplicate + "exportfs: Failed to stat " + gone + ": No such file or directory\n"}, true
		case tool == "exportfs":
			return Result{Code: 1, Stderr: debianDuplicate}, true
		}
		return Result{}, false
	}}
	_, err := s.Apply(ctx, bothState(dir))
	if err == nil || !strings.Contains(err.Error(), "the NFS server rejected the exports: exportfs: Failed to stat "+gone) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "restoring the previous state also failed") {
		t.Fatalf("the rollback's duplicate was taken for a failure: %v", err)
	}
	if readFile(t, s.Cfg.NFSExports) != oldNFS {
		t.Fatal("old exports not put back")
	}
	if calledTool(r, "smbcontrol") != 0 {
		t.Fatal("Samba reloaded although the change was rolled back")
	}
}

// A line a person wrote for a folder that no longer exists makes exportfs
// exit 1 on every reload; diskyard's change goes ahead, the save warns, and
// status names the file and line until the folder is back.
func TestApplyHandWrittenMissingFolderIsAWarning(t *testing.T) {
	s, r, dir := newSys(t)
	gone := filepath.Join(dir, "srv/gone")
	writeFile(t, s.ExportsMain(), "# by hand\n"+gone+" 192.0.2.0/24(rw,no_subtree_check)\n")
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" {
			return Result{Code: 1, Stderr: "exportfs: Failed to stat " + gone + ": No such file or directory\n"}, true
		}
		return Result{}, false
	}}
	st := bothState(dir)
	warnings, err := s.Apply(ctx, st)
	if err != nil {
		t.Fatalf("a hand-written line failed the change: %v", err)
	}
	if readFile(t, s.Cfg.NFSExports) != render.NFS(st) {
		t.Fatal("exports file not written")
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "line 2 of "+s.ExportsMain()) || !strings.Contains(warnings[0], "Failed to stat "+gone) {
		t.Fatalf("warnings %q", warnings)
	}
	if n := s.Runner.(*hookRunner).counts["exportfs"]; n != 1 {
		t.Fatalf("exportfs ran %d times, want 1", n)
	}
	ps := s.Status(ctx, st).ExportsProblems
	if len(ps) != 1 || ps[0].File != s.ExportsMain() || ps[0].Line != 2 || !strings.Contains(ps[0].Message, gone+", which does not exist") {
		t.Fatalf("status %+v", ps)
	}
	if err := os.MkdirAll(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	if ps := s.Status(ctx, st).ExportsProblems; len(ps) != 0 {
		t.Fatalf("the folder is back, yet status says %+v", ps)
	}
}

// A bad option in a file a person wrote is a warning, and status keeps
// exportfs's word for it until that file changes.
func TestApplyHandWrittenBadOptionIsRecorded(t *testing.T) {
	s, r, dir := newSys(t)
	writeFile(t, s.ExportsMain(), "/srv/x 192.0.2.0/24(rw,bogus)\n")
	msg := "exportfs: " + s.ExportsMain() + ":1: unknown keyword \"bogus\"\n\n"
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" {
			return Result{Code: 1, Stderr: msg}, true
		}
		return Result{}, false
	}}
	st := bothState(dir)
	warnings, err := s.Apply(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "exportfs refuses line 1 of "+s.ExportsMain()) {
		t.Fatalf("warnings %q", warnings)
	}
	// /srv/x does not exist either: that is found by status itself.
	ps := s.Status(ctx, st).ExportsProblems
	if len(ps) != 1 || ps[0].Key() != "files:exports:"+s.ExportsMain()+":1" || !strings.Contains(ps[0].Problem, "unknown keyword") || !strings.Contains(ps[0].Problem, "/srv/x does not exist") {
		t.Fatalf("status %+v", ps)
	}
	writeFile(t, s.ExportsMain(), "# fixed\n")
	if ps := s.Status(ctx, st).ExportsProblems; len(ps) != 0 {
		t.Fatalf("the file was changed, yet status says %+v", ps)
	}
	// The next clean reload clears the record.
	writeFile(t, s.ExportsMain(), "/srv/x 192.0.2.0/24(rw,bogus)\n")
	s.Runner = r
	if _, err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	for _, p := range s.Status(ctx, st).ExportsProblems {
		if strings.Contains(p.Problem, "unknown keyword") {
			t.Fatalf("a clean reload left the record: %+v", p)
		}
	}
}

// A message that names no file is weighed against exportfs's verdict on the
// old file: there before, the change goes ahead with a warning.
func TestApplyUnattributedProblemFromBefore(t *testing.T) {
	s, r, dir := newSys(t)
	const oldNFS = "# old exports\n"
	writeFile(t, s.Cfg.NFSExports, oldNFS)
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" {
			return Result{Code: 1, Stderr: exportsPrefix}, true
		}
		return Result{}, false
	}}
	st := bothState(dir)
	warnings, err := s.Apply(ctx, st)
	if err != nil {
		t.Fatalf("a problem from before failed the change: %v", err)
	}
	if readFile(t, s.Cfg.NFSExports) != render.NFS(st) {
		t.Fatal("exports file not written")
	}
	if n := s.Runner.(*hookRunner).counts["exportfs"]; n != 3 {
		t.Fatalf("exportfs ran %d times, want 3 (the change, the old file, the change again)", n)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "names no file (Invalid prefix `33' for 192.0.2.0/33)") {
		t.Fatalf("warnings %q", warnings)
	}
	ps := s.Status(ctx, st).ExportsProblems
	if len(ps) != 1 || ps[0].File != "" || ps[0].Problem != "Invalid prefix `33' for 192.0.2.0/33" {
		t.Fatalf("status %+v", ps)
	}
}

// A folder on mergerfs with no fsid: the person's to fix, said in words.
func TestApplyExportNeedsFSID(t *testing.T) {
	s, r, dir := newSys(t)
	writeFile(t, s.Cfg.NFSExports, "# old exports\n")
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" && n == 1 {
			return Result{Code: 1, Stderr: "exportfs: /mnt/pool/media requires fsid= for NFS export\n"}, true
		}
		return Result{}, false
	}}
	_, err := s.Apply(ctx, bothState(dir))
	var in *InputError
	if !errors.As(err, &in) || !strings.Contains(in.Msg, "Set one under Filesystem id.") {
		t.Fatalf("got %v", err)
	}
	if readFile(t, s.Cfg.NFSExports) != "# old exports\n" {
		t.Fatal("the old exports file was not put back")
	}
}

// One the old file does not give is the change's own: refused, and the old
// file stays back.
func TestApplyUnattributedProblemFromTheChange(t *testing.T) {
	s, r, dir := newSys(t)
	const oldNFS = "# old exports\n"
	writeFile(t, s.Cfg.NFSExports, oldNFS)
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" && n == 1 {
			return Result{Code: 1, Stderr: exportsFlavor}, true
		}
		return Result{}, false
	}}
	_, err := s.Apply(ctx, bothState(dir))
	if err == nil || !strings.Contains(err.Error(), "the NFS server rejected the exports: exportfs: unknown flavor bogus") || strings.Contains(err.Error(), "restoring the previous state") {
		t.Fatalf("got %v", err)
	}
	if readFile(t, s.Cfg.NFSExports) != oldNFS {
		t.Fatal("old exports not put back")
	}
	if n := s.Runner.(*hookRunner).counts["exportfs"]; n != 2 {
		t.Fatalf("exportfs ran %d times, want 2", n)
	}
	if calledTool(r, "smbcontrol") != 0 {
		t.Fatal("Samba reloaded although the change was rolled back")
	}
}
