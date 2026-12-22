package unraid

import (
	"os"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/render"
)

func byName(imp domain.UnraidImport) map[string]domain.ImportableShare {
	out := map[string]domain.ImportableShare{}
	for _, s := range imp.Shares {
		out[s.Share.Name] = s
	}
	return out
}

func TestMapBasic(t *testing.T) {
	cfg, err := Read("testdata/basic")
	if err != nil {
		t.Fatal(err)
	}
	imp := Map(cfg, "")
	shares := byName(imp)

	films := shares["films"]
	if films.Unsupported != "" || films.Share.Path != "/mnt/user/films" || !films.Share.SMB.Enabled || !films.Share.SMB.Browseable || films.Share.SMB.Access != domain.AccessPublic || films.Share.NFS.Enabled {
		t.Errorf("films = %+v", films)
	}
	if len(films.Warnings) != 0 || len(films.Restrictions) != 0 {
		t.Errorf("films warnings = %v, restrictions = %v", films.Warnings, films.Restrictions)
	}

	papers := shares["papers"]
	if papers.Unsupported != "" || papers.Share.Path != "/mnt/user/papers" {
		t.Errorf("papers = %+v", papers)
	}
	if papers.Share.SMB.Access != domain.AccessPrivate || len(papers.Share.SMB.Users) != 2 || papers.Share.SMB.Users["ann"] != domain.PermRW || papers.Share.SMB.Users["sam"] != domain.PermRO {
		t.Errorf("papers users = %+v", papers.Share.SMB.Users)
	}
	if !papers.Share.NFS.Enabled || papers.Share.NFS.FSID != 7 || len(papers.Share.NFS.Clients) != 2 {
		t.Fatalf("papers NFS = %+v", papers.Share.NFS)
	}
	c10, c24 := papers.Share.NFS.Clients[0], papers.Share.NFS.Clients[1]
	if c10.Host != "192.0.2.10" || c10.ReadOnly || !c10.Async || c10.Squash != domain.SquashNone {
		t.Errorf("papers client 192.0.2.10 = %+v", c10)
	}
	if c24.Host != "192.0.2.0/24" || !c24.ReadOnly || c24.Squash != domain.SquashRoot {
		t.Errorf("papers client 192.0.2.0/24 = %+v", c24)
	}
	if !slices.Contains(papers.Warnings, "insecure is dropped: 192.0.2.0/24 must now connect from a privileged port") {
		t.Errorf("papers warnings = %v", papers.Warnings)
	}
	if !slices.Contains(papers.Warnings, "Unraid kept new files on fast storage first; set up a folder rule under Storage > Folders for this share") {
		t.Errorf("papers warnings = %v", papers.Warnings)
	}
	if papers.Share.Comment != "Scanned papers" {
		t.Errorf("papers comment = %q", papers.Share.Comment)
	}

	archive := shares["archive"]
	if archive.Share.Path != "/mnt/cold/archive" || !archive.Share.SMB.Enabled || archive.Share.SMB.Browseable || archive.Share.SMB.Access != domain.AccessSecure || archive.Share.SMB.Users["ann"] != domain.PermRW || archive.Unsupported != "" {
		t.Errorf("archive = %+v", archive)
	}

	crlf := shares["crlf"]
	if crlf.Unsupported != "" || crlf.Share.Path != "/mnt/user/crlf" || crlf.Share.SMB.Access != domain.AccessPublic || crlf.Share.Comment != "Odd file" {
		t.Errorf("crlf = %+v", crlf)
	}

	if shares["odd"].Unsupported == "" || !strings.Contains(shares["odd"].Unsupported, "guests") {
		t.Errorf("odd unsupported = %q", shares["odd"].Unsupported)
	}
	if shares["secret"].Unsupported == "" || !strings.Contains(shares["secret"].Unsupported, "neither over SMB nor NFS") {
		t.Errorf("secret unsupported = %q", shares["secret"].Unsupported)
	}

	wantUsers := []domain.UnraidUser{
		{Name: "ann", UID: 1000, HasPassword: true},
		{Name: "kim", UID: 1002},
		{Name: "sam", UID: 1001, HasPassword: true},
		{Name: "ted", UID: 1003},
	}
	if !slices.Equal(imp.Users, wantUsers) {
		t.Errorf("users = %+v, want %+v", imp.Users, wantUsers)
	}
}

func TestMapRoot(t *testing.T) {
	cfg, err := Read("testdata/basic")
	if err != nil {
		t.Fatal(err)
	}
	// A trailing slash must not leak into the share paths.
	shares := byName(Map(cfg, "/srv/data/"))
	if shares["films"].Share.Path != "/srv/data/films" || shares["papers"].Share.Path != "/srv/data/papers" {
		t.Errorf("rooted paths = %q / %q", shares["films"].Share.Path, shares["papers"].Share.Path)
	}
	// A share that lived only on the fast pool stays where its files are.
	if shares["archive"].Share.Path != "/mnt/cold/archive" {
		t.Errorf("archive path = %q, want /mnt/cold/archive", shares["archive"].Share.Path)
	}
}

func TestMapEdgeCases(t *testing.T) {
	cases := []struct {
		name  string
		share Share
		check func(t *testing.T, imp domain.ImportableShare)
	}{
		{
			name:  "secure with an empty write list is read-only",
			share: Share{Name: "s", SMBExport: Exported, SMBSecurity: SecuritySecure},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if imp.Share.SMB.Access != domain.AccessReadOnly || len(imp.Warnings) != 0 || imp.Unsupported != "" {
					t.Errorf("got %+v", imp)
				}
			},
		},
		{
			name:  "private with no lists names no one",
			share: Share{Name: "s", SMBExport: Exported, SMBSecurity: SecurityPrivate},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !strings.Contains(imp.Unsupported, "names anyone") {
					t.Errorf("unsupported = %q", imp.Unsupported)
				}
			},
		},
		{
			name:  "the write list wins over the read list",
			share: Share{Name: "s", SMBExport: Exported, SMBSecurity: SecurityPrivate, SMBReadList: []string{"sam", "ann"}, SMBWriteList: []string{"ann"}},
			check: func(t *testing.T, imp domain.ImportableShare) {
				users := imp.Share.SMB.Users
				if len(users) != 2 || users["ann"] != domain.PermRW || users["sam"] != domain.PermRO {
					t.Errorf("users = %+v", users)
				}
			},
		},
		{
			name:  "an unknown share user is named",
			share: Share{Name: "s", SMBExport: Exported, SMBSecurity: SecuritySecure, SMBWriteList: []string{"zed"}},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !slices.ContainsFunc(imp.Warnings, func(w string) bool { return strings.Contains(w, "zed is not one of the config folder's share users") }) {
					t.Errorf("warnings = %v", imp.Warnings)
				}
			},
		},
		{
			name:  "Time Machine needs a private share",
			share: Share{Name: "s", SMBExport: Exported, SMBSecurity: SecurityPrivate, SMBWriteList: []string{"ann"}, TimeMachine: true},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !imp.Share.SMB.TimeMachine || len(imp.Warnings) != 0 {
					t.Errorf("got %+v", imp)
				}
			},
		},
		{
			name:  "Time Machine on a public share is left off",
			share: Share{Name: "s", SMBExport: Exported, SMBSecurity: SecurityPublic, TimeMachine: true},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if imp.Share.SMB.TimeMachine || !slices.Contains(imp.Warnings, "Time Machine is left off: diskyard allows it only on shares limited to listed users") {
					t.Errorf("got %+v", imp)
				}
			},
		},
		{
			name:  "Time Machine without SMB",
			share: Share{Name: "s", SMBExport: NotExported, SMBSecurity: SecurityPublic, NFSExport: Exported, NFSSecurity: NFSPublic, TimeMachine: true},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !slices.ContainsFunc(imp.Warnings, func(w string) bool { return strings.Contains(w, "Time Machine is not carried over") }) {
					t.Errorf("warnings = %v", imp.Warnings)
				}
			},
		},
		{
			name:  "a comment diskyard rejects is left out",
			share: Share{Name: "s", Comment: "bad\ncomment", SMBExport: Exported, SMBSecurity: SecurityPublic},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if imp.Share.Comment != "" || !slices.ContainsFunc(imp.Warnings, func(w string) bool { return strings.Contains(w, "it was left out") }) {
					t.Errorf("got %+v", imp)
				}
			},
		},
		{
			name:  "unknown settings are named, not guessed",
			share: Share{Name: "s", SMBExport: "E", SMBSecurity: SecurityPublic, NFSExport: "x", UseCache: "sometimes"},
			check: func(t *testing.T, imp domain.ImportableShare) {
				for _, want := range []string{`shareExport "E"`, `shareExportNFS "x"`, `shareUseCache "sometimes"`} {
					if !slices.ContainsFunc(imp.Warnings, func(w string) bool { return strings.Contains(w, want) }) {
						t.Errorf("warnings missing %q: %v", want, imp.Warnings)
					}
				}
			},
		},
		{
			// Unraid: *(sec=sys,rw,insecure,anongid=100,anonuid=99,all_squash).
			name:  "NFS public exports to everyone as 99:100",
			share: Share{Name: "s", SMBExport: NotExported, SMBSecurity: SecurityPublic, NFSExport: Exported, NFSSecurity: NFSPublic},
			check: func(t *testing.T, imp domain.ImportableShare) {
				clients := imp.Share.NFS.Clients
				if len(clients) != 1 || clients[0].Host != "*" || clients[0].ReadOnly || clients[0].Squash != domain.SquashAll ||
					clients[0].AnonUID == nil || *clients[0].AnonUID != 99 || clients[0].AnonGID == nil || *clients[0].AnonGID != 100 {
					t.Errorf("clients = %+v", clients)
				}
				if imp.Unsupported != "" {
					t.Errorf("unsupported: %s", imp.Unsupported)
				}
			},
		},
		{
			// Unraid: *(sec=sys,ro,insecure,anongid=100,anonuid=99,all_squash).
			name:  "NFS secure exports read-only to everyone as 99:100",
			share: Share{Name: "s", SMBExport: NotExported, SMBSecurity: SecurityPublic, NFSExport: Exported, NFSSecurity: NFSSecure},
			check: func(t *testing.T, imp domain.ImportableShare) {
				clients := imp.Share.NFS.Clients
				if imp.Unsupported != "" || len(clients) != 1 || !clients[0].ReadOnly || clients[0].Squash != domain.SquashAll ||
					clients[0].AnonUID == nil || *clients[0].AnonUID != 99 || clients[0].AnonGID == nil || *clients[0].AnonGID != 100 {
					t.Errorf("unsupported %q, clients = %+v", imp.Unsupported, clients)
				}
			},
		},
		{
			name:  "NFS private with no usable clients",
			share: Share{Name: "s", SMBExport: NotExported, SMBSecurity: SecurityPublic, NFSExport: Exported, NFSSecurity: NFSPrivate, NFSHosts: []NFSClient{{Host: "not a host", Opts: []string{"rw"}}}},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !strings.Contains(imp.Unsupported, "names no clients") {
					t.Errorf("unsupported = %q", imp.Unsupported)
				}
				if !slices.ContainsFunc(imp.Warnings, func(w string) bool { return strings.Contains(w, "not a host") }) {
					t.Errorf("warnings = %v", imp.Warnings)
				}
			},
		},
		{
			name:  "Kerberos and impossible anon ids are restrictions",
			share: Share{Name: "s", SMBExport: NotExported, SMBSecurity: SecurityPublic, NFSExport: Exported, NFSSecurity: NFSPrivate, NFSHosts: []NFSClient{{Host: "192.0.2.5", Opts: []string{"rw", "sec=krb5", "all_squash", "anonuid=-1"}}}},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !slices.ContainsFunc(imp.Restrictions, func(r string) bool { return strings.Contains(r, "sec=krb5") }) || !slices.ContainsFunc(imp.Restrictions, func(r string) bool { return strings.Contains(r, "anonuid=-1") }) {
					t.Errorf("restrictions = %v", imp.Restrictions)
				}
				clients := imp.Share.NFS.Clients
				if len(clients) != 1 || clients[0].Squash != domain.SquashAll || clients[0].AnonUID != nil {
					t.Errorf("clients = %+v", clients)
				}
			},
		},
		{
			name:  "unheard-of NFS options are named",
			share: Share{Name: "s", SMBExport: NotExported, SMBSecurity: SecurityPublic, NFSExport: Exported, NFSSecurity: NFSPrivate, NFSHosts: []NFSClient{{Host: "192.0.2.5", Opts: []string{"rw", "mfs"}}}},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !slices.ContainsFunc(imp.Warnings, func(w string) bool { return strings.Contains(w, "option mfs for 192.0.2.5 is not carried over") }) {
					t.Errorf("warnings = %v", imp.Warnings)
				}
			},
		},
		{
			name:  "mountpoint exports the folder underneath",
			share: Share{Name: "s", SMBExport: NotExported, SMBSecurity: SecurityPublic, NFSExport: Exported, NFSSecurity: NFSPrivate, NFSHosts: []NFSClient{{Host: "192.0.2.5", Opts: []string{"rw", "mountpoint"}}}},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !slices.ContainsFunc(imp.Restrictions, func(r string) bool { return strings.Contains(r, "mountpoint") }) {
					t.Errorf("restrictions = %v", imp.Restrictions)
				}
			},
		},
		{
			name:  "cache-only with no pool",
			share: Share{Name: "s", SMBExport: Exported, SMBSecurity: SecurityPublic, UseCache: CacheOnly},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !strings.Contains(imp.Unsupported, "does not name the pool") {
					t.Errorf("unsupported = %q", imp.Unsupported)
				}
			},
		},
		{
			name:  "cache-only on its pool warns of nothing",
			share: Share{Name: "s", SMBExport: Exported, SMBSecurity: SecurityPublic, UseCache: CacheOnly, CachePool: "cold"},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if imp.Unsupported != "" {
					t.Errorf("unsupported = %q", imp.Unsupported)
				}
				if imp.Share.Path != "/mnt/cold/s" {
					t.Errorf("path = %q", imp.Share.Path)
				}
				if len(imp.Warnings) != 0 {
					t.Errorf("warnings = %v", imp.Warnings)
				}
			},
		},
		{
			name:  "a name diskyard cannot use",
			share: Share{Name: "Bad Name", SMBExport: Exported, SMBSecurity: SecurityPublic},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !strings.Contains(imp.Unsupported, "characters diskyard cannot use") {
					t.Errorf("unsupported = %q", imp.Unsupported)
				}
			},
		},
		{
			name:  "exported over neither",
			share: Share{Name: "s", SMBExport: NotExported, SMBSecurity: SecurityPublic},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !strings.Contains(imp.Unsupported, "neither over SMB nor NFS") {
					t.Errorf("unsupported = %q", imp.Unsupported)
				}
			},
		},
		{
			name:  "cache yes asks for a folder rule",
			share: Share{Name: "s", SMBExport: Exported, SMBSecurity: SecurityPublic, UseCache: CacheYes},
			check: func(t *testing.T, imp domain.ImportableShare) {
				if !slices.Contains(imp.Warnings, "Unraid kept new files on fast storage first; set up a folder rule under Storage > Folders for this share") {
					t.Errorf("warnings = %v", imp.Warnings)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			imp := Map(Config{Shares: []Share{tc.share}, Users: []User{{Name: "ann"}, {Name: "sam"}}}, "").Shares[0]
			tc.check(t, imp)
		})
	}
}

func TestCheckFolders(t *testing.T) {
	shares := []domain.ImportableShare{
		{Share: domain.Share{Name: "films", Path: "/mnt/user/films"}},
		{Share: domain.Share{Name: "papers", Path: "/mnt/user/papers"}},
		{Share: domain.Share{Name: "secret", Path: "/mnt/user/secret"}, Unsupported: "already unsupported"},
	}
	CheckFolders(shares, func(p string) error {
		if p == "/mnt/user/papers" {
			return os.ErrNotExist
		}
		return nil
	})
	if shares[0].Unsupported != "" {
		t.Errorf("films unsupported = %q", shares[0].Unsupported)
	}
	if !strings.Contains(shares[1].Unsupported, "/mnt/user/papers") || !strings.Contains(shares[1].Unsupported, "does not exist yet") {
		t.Errorf("papers unsupported = %q", shares[1].Unsupported)
	}
	if shares[2].Unsupported != "already unsupported" {
		t.Errorf("secret unsupported = %q", shares[2].Unsupported)
	}
}

// The exports an imported share gets keep what Unraid gave each client:
// public and secure shares map every client to 99:100, and a private
// share's own rules keep their own squashing.
func TestMappedNFSExportOptions(t *testing.T) {
	cfg := Config{Shares: []Share{
		{Name: "pub", SMBExport: NotExported, SMBSecurity: SecurityPublic, NFSExport: Exported, NFSSecurity: NFSPublic},
		{Name: "ro", SMBExport: NotExported, SMBSecurity: SecurityPublic, NFSExport: Exported, NFSSecurity: NFSSecure},
		{Name: "priv", SMBExport: NotExported, SMBSecurity: SecurityPublic, NFSExport: Exported, NFSSecurity: NFSPrivate, NFSHosts: []NFSClient{
			{Host: "192.0.2.10", Opts: []string{"rw", "sec=sys", "no_root_squash"}},
			{Host: "192.0.2.0/24", Opts: []string{"rw", "all_squash", "anonuid=99", "anongid=100"}},
		}},
	}}
	var shares []domain.Share
	for _, imp := range Map(cfg, "/mnt/user").Shares {
		if imp.Unsupported != "" {
			t.Fatalf("%s: %s", imp.Share.Name, imp.Unsupported)
		}
		shares = append(shares, imp.Share)
	}
	got := render.Exports(shares)
	for _, want := range []string{
		"/mnt/user/pub *(rw,sync,no_subtree_check,all_squash,anonuid=99,anongid=100)",
		"/mnt/user/ro *(ro,sync,no_subtree_check,all_squash,anonuid=99,anongid=100)",
		"/mnt/user/priv 192.0.2.10(rw,sync,no_subtree_check,no_root_squash) 192.0.2.0/24(rw,sync,no_subtree_check,all_squash,anonuid=99,anongid=100)",
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("exports missing %q:\n%s", want, got)
		}
	}
}

func TestMapNFSOnlyDoesNotRequireSMBPermissions(t *testing.T) {
	for _, security := range []Security{"", SecurityPrivate, "unknown"} {
		s := Share{Name: "archive", SMBExport: NotExported, SMBSecurity: security,
			NFSExport: Exported, NFSSecurity: NFSSecure}
		imp := Map(Config{Shares: []Share{s}}, "").Shares[0]
		if imp.Unsupported != "" || imp.Share.SMB.Enabled || !imp.Share.NFS.Enabled ||
			len(imp.Share.NFS.Clients) != 1 || !imp.Share.NFS.Clients[0].ReadOnly {
			t.Errorf("NFS-only with shareSecurity %q: %+v", security, imp)
		}
		s.SMBExport = Exported
		if imp := Map(Config{Shares: []Share{s}}, "").Shares[0]; imp.Unsupported == "" {
			t.Errorf("SMB export accepted without usable permissions: %+v", imp)
		}
	}
}

func TestMapCacheOnlyRequiresOnePoolName(t *testing.T) {
	for _, pool := range []string{".", "..", "fast/nested", "/fast", "fast/../other"} {
		s := Share{Name: "archive", SMBExport: Exported, SMBSecurity: SecurityPublic,
			UseCache: CacheOnly, CachePool: pool}
		imp := Map(Config{Shares: []Share{s}}, "").Shares[0]
		if imp.Unsupported == "" || imp.Share.Path != "" {
			t.Errorf("cache pool %q mapped to %+v", pool, imp)
		}
	}
}
