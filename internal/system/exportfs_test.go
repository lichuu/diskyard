package system

import (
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

func TestReadExportfs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		res     Result
		dups    []exportDuplicate
		problem string // a substring; "" means no problem
	}{
		{"success", Result{Stderr: "exportfs: anything at all\n"}, nil, ""},
		{"duplicate only", Result{Stderr: debianDuplicate, Code: 1}, []exportDuplicate{{"127.0.0.1", "/srv/handmade"}}, ""},
		{"incompatible duplicate", Result{Code: 1, Stderr: "exportfs: incompatible duplicated export entries:\n" +
			"exportfs: \t192.0.2.0/24:/srv/a b (0x425) [IGNORED]\nexportfs: \t192.0.2.0/24:/srv/a b (0x421)\n"},
			[]exportDuplicate{{"192.0.2.0/24", "/srv/a b"}}, ""},
		{"IPv6 network", Result{Code: 1, Stderr: "exportfs: duplicated export entries:\nexportfs: \t2001:db8::/32:/srv/x\nexportfs: \t2001:db8::/32:/srv/x\n"},
			[]exportDuplicate{{"2001:db8::/32", "/srv/x"}}, ""},
		{"two duplicates and a warning", Result{Code: 1, Stderr: debianDuplicate +
			"exportfs: No host name given with /srv/y (rw), suggest *(rw) to avoid warning\n" +
			"exportfs: duplicated export entries:\nexportfs: \t*:/srv/y\nexportfs: \t*:/srv/y\n"},
			[]exportDuplicate{{"127.0.0.1", "/srv/handmade"}, {"*", "/srv/y"}}, ""},
		{"Ubuntu's subtree note beside a duplicate", Result{Code: 1, Stderr: "exportfs: /etc/exports [1]: Neither 'subtree_check' or 'no_subtree_check' specified for export \"127.0.0.1:/srv/handmade\".\n" +
			"  Assuming default behaviour ('no_subtree_check').\n  NOTE: this default has changed since nfs-utils version 1.0.x\n\n" + debianDuplicate},
			[]exportDuplicate{{"127.0.0.1", "/srv/handmade"}}, ""},
		{"duplicate beside a bad option", Result{Code: 1, Stderr: debianDuplicate + "exportfs: /etc/exports.d/diskyard.exports:2: unknown keyword \"bogus\"\n\n"},
			[]exportDuplicate{{"127.0.0.1", "/srv/handmade"}}, "unknown keyword"},
		{"duplicate beside a real error", Result{Code: 1, Stderr: debianDuplicate + "exportfs: Failed to stat /srv/gone: No such file or directory\n"},
			[]exportDuplicate{{"127.0.0.1", "/srv/handmade"}}, "exportfs: Failed to stat /srv/gone"},
		{"real error only", Result{Code: 1, Stderr: "exportfs: /etc/exports:3: unknown keyword \"bogus\"\n"}, nil, "unknown keyword"},
		{"a warning is no reason to exit 1", Result{Code: 1, Stderr: "exportfs: Failed to resolve nohost\n"}, nil, "Failed to resolve nohost"},
		{"exit 1 and silence", Result{Code: 1}, nil, "exportfs exited with status 1"},
		{"header without its entries", Result{Code: 1, Stderr: "exportfs: duplicated export entries:\nexportfs: something else\n"}, nil, "duplicated export entries:"},
	} {
		dups, problem := readExportfs(tc.res)
		if !reflect.DeepEqual(dups, tc.dups) {
			t.Errorf("%s: duplicates %q, want %q", tc.name, dups, tc.dups)
		}
		if (tc.problem == "") != (problem == "") || !strings.Contains(problem, tc.problem) {
			t.Errorf("%s: problem %q, want %q", tc.name, problem, tc.problem)
		}
		if tc.name == "duplicate beside a real error" && strings.Contains(problem, "duplicated") {
			t.Errorf("%s: the problem repeats the duplicate: %q", tc.name, problem)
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

// A real rejection still rolls back, and the rollback's reload, which sees
// the same hand-written duplicate in the old file, is not a second failure.
func TestApplyRejectionBesideDuplicateRollsBack(t *testing.T) {
	s, r, dir := newSys(t)
	const oldNFS = "# old exports\n/srv/handmade 127.0.0.1(rw)\n"
	writeFile(t, s.Cfg.NFSExports, oldNFS)
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		switch {
		case tool == "exportfs" && n == 1:
			return Result{Code: 1, Stderr: debianDuplicate + "exportfs: Failed to stat /srv/gone: No such file or directory\n"}, true
		case tool == "exportfs":
			return Result{Code: 1, Stderr: debianDuplicate}, true
		}
		return Result{}, false
	}}
	_, err := s.Apply(ctx, bothState(dir))
	if err == nil || !strings.Contains(err.Error(), "the NFS server rejected the exports: exportfs: Failed to stat /srv/gone") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "putting the host back also failed") {
		t.Fatalf("the rollback's duplicate was taken for a failure: %v", err)
	}
	if readFile(t, s.Cfg.NFSExports) != oldNFS {
		t.Fatal("old exports not put back")
	}
	if calledTool(r, "smbcontrol") != 0 {
		t.Fatal("Samba reloaded although the change was rolled back")
	}
}
