package unraid

import (
	"slices"
	"strings"
	"testing"
)

func TestReadBasic(t *testing.T) {
	cfg, err := Read("testdata/basic")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerName != "library" {
		t.Errorf("ServerName = %q, want library", cfg.ServerName)
	}

	// Share users are the passwd accounts with UID >= 1000; root, daemon
	// and lowman are system accounts.
	wantUsers := []User{
		{Name: "ann", UID: 1000, HasSMBPassword: true},
		{Name: "kim", UID: 1002, HasSMBPassword: false}, // no smbpasswd line
		{Name: "sam", UID: 1001, HasSMBPassword: true},
		{Name: "ted", UID: 1003, HasSMBPassword: false}, // invalid hash
	}
	if !slices.Equal(cfg.Users, wantUsers) {
		t.Errorf("users = %+v, want %+v", cfg.Users, wantUsers)
	}

	// Shares are sorted by name and every setting is typed.
	names := make([]string, 0, len(cfg.Shares))
	byName := map[string]Share{}
	for _, s := range cfg.Shares {
		names = append(names, s.Name)
		byName[s.Name] = s
	}
	wantNames := []string{"archive", "crlf", "films", "odd", "papers", "secret"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("shares = %v, want %v", names, wantNames)
	}

	archive := byName["archive"]
	if archive.SMBExport != ExportedHidden || archive.SMBSecurity != SecuritySecure || archive.UseCache != CacheOnly || archive.CachePool != "cold" {
		t.Errorf("archive = %+v", archive)
	}
	if !slices.Equal(archive.SMBWriteList, []string{"ann"}) {
		t.Errorf("archive write list = %v", archive.SMBWriteList)
	}

	papers := byName["papers"]
	if papers.SMBExport != Exported || papers.SMBSecurity != SecurityPrivate || papers.NFSExport != Exported || papers.NFSSecurity != NFSPrivate || papers.NFSFsid != 7 {
		t.Errorf("papers = %+v", papers)
	}
	if !slices.Equal(papers.SMBReadList, []string{"sam"}) || !slices.Equal(papers.SMBWriteList, []string{"ann"}) {
		t.Errorf("papers lists = %v / %v", papers.SMBReadList, papers.SMBWriteList)
	}
	if len(papers.NFSHosts) != 2 || papers.NFSHosts[0].Host != "192.0.2.10" || !slices.Equal(papers.NFSHosts[0].Opts, []string{"rw", "sec=sys", "async", "no_root_squash"}) {
		t.Errorf("papers NFS hosts = %+v", papers.NFSHosts)
	}
	if papers.UseCache != CacheYes || papers.Comment != "Scanned papers" {
		t.Errorf("papers cache/comment = %q %q", papers.UseCache, papers.Comment)
	}
	if papers.File == "" || !strings.HasSuffix(papers.File, "papers.cfg") {
		t.Errorf("papers file = %q", papers.File)
	}

	// CRLF, unquoted values and unknown keys are all tolerated.
	crlf := byName["crlf"]
	if crlf.SMBExport != Exported || crlf.SMBSecurity != SecurityPublic || crlf.Comment != "Odd file" {
		t.Errorf("crlf = %+v", crlf)
	}

	// The odd share keeps its unknown security value; Read does not judge.
	if byName["odd"].SMBSecurity != Security("guests") {
		t.Errorf("odd security = %q", byName["odd"].SMBSecurity)
	}
	if byName["secret"].SMBExport != NotExported || byName["secret"].NFSExport != NotExported {
		t.Errorf("secret exports = %q / %q", byName["secret"].SMBExport, byName["secret"].NFSExport)
	}
	if byName["films"].SMBExport != Exported || byName["films"].NFSExport != NotExported {
		t.Errorf("films exports = %q / %q", byName["films"].SMBExport, byName["films"].NFSExport)
	}

	// Notes cover the invalid hash and the password for an unknown account.
	if !slices.ContainsFunc(cfg.Notes, func(n string) bool { return strings.Contains(n, "ted") && strings.Contains(n, "32 hex") }) {
		t.Errorf("notes missing ted's hash note: %v", cfg.Notes)
	}
	if !slices.ContainsFunc(cfg.Notes, func(n string) bool { return strings.Contains(n, "ghost") }) {
		t.Errorf("notes missing ghost note: %v", cfg.Notes)
	}
}

func TestReadEmptyFolder(t *testing.T) {
	cfg, err := Read("testdata/empty")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Shares) != 0 || len(cfg.Users) != 0 || len(cfg.Notes) != 0 {
		t.Errorf("empty folder read = %+v, want nothing", cfg)
	}
}

func TestReadMissingFolder(t *testing.T) {
	_, err := Read("testdata/no-such-folder")
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing folder: err = %v, want a clear error", err)
	}
}

func TestParseSMBPasswd(t *testing.T) {
	text := "root:0:AAAA:BBBB:[U          ]:LCT-00000000:\r\n" +
		"\n" +
		"# a comment\n" +
		"junk-without-colons\n" +
		"short:1:2\n" +
		"ann:1000:CCCC:DDDD::LCT-0:\n"
	got := ParseSMBPasswd(text)
	if len(got) != 2 {
		t.Fatalf("entries = %+v, want 2", got)
	}
	root, ann := got[0], got[1]
	if root.Name != "root" || root.UID != 0 || root.LMHash != "AAAA" || root.NTHash != "BBBB" || root.Flags != "[U          ]" {
		t.Errorf("root entry = %+v", root)
	}
	if ann.Name != "ann" || ann.UID != 1000 || ann.NTHash != "DDDD" || ann.Flags != "" {
		t.Errorf("ann entry = %+v", ann)
	}
}
