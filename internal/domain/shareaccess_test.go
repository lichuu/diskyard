package domain_test

import (
	"encoding/json"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func nfsShare(name, path string, fsid int) domain.Share {
	return domain.Share{Name: name, Path: path, NFS: domain.NFSConfig{
		Enabled: true, FSID: fsid,
		Clients: []domain.NFSClient{{Host: "10.0.0.0/24", Squash: domain.SquashRoot}},
	}}
}

// exportfs keeps one entry per folder and nfsd tells exports apart by fsid, so
// two shares exporting one folder, or two exports with one fsid, would leave
// clients on the wrong export. V1 refused both.
func TestValidateSharesRefusesClashesBetweenShares(t *testing.T) {
	ok := []domain.Share{nfsShare("a", "/srv/a", 1), nfsShare("b", "/srv/b", 2), nfsShare("c", "/srv/a/sub", 0), nfsShare("d", "/srv/d", 0)}
	if err := domain.ValidateShares(ok); err != nil {
		t.Fatalf("distinct exports refused: %v", err)
	}
	for name, shares := range map[string][]domain.Share{
		"same folder twice": {nfsShare("a", "/srv/a", 0), nfsShare("b", "/srv/a", 0)},
		"same fsid":         {nfsShare("a", "/srv/a", 7), nfsShare("b", "/srv/b", 7)},
		"names differ only in case": {validSMBShare(), func() domain.Share {
			s := validSMBShare()
			s.Name = "MEDIA"
			s.Path = "/srv/other"
			return s
		}()},
	} {
		if err := domain.ValidateShares(shares); err == nil {
			t.Errorf("%s: expected a refusal", name)
		}
	}
	// SMB shares may share a folder (one read-only, one writable is common).
	smbA, smbB := validSMBShare(), validSMBShare()
	smbB.Name = "media-ro"
	if err := domain.ValidateShares([]domain.Share{smbA, smbB}); err != nil {
		t.Fatalf("two SMB shares of one folder refused: %v", err)
	}
}

func TestSMBAccessNarrowed(t *testing.T) {
	base := validSMBShare()
	base.SMB.Users = map[string]string{"alice": domain.PermRW, "bob": domain.PermRW}
	same := func(f func(*domain.Share)) domain.Share {
		s := base
		s.SMB.Users = map[string]string{"alice": domain.PermRW, "bob": domain.PermRW}
		f(&s)
		return s
	}
	narrowed := map[string]domain.Share{
		"user removed":       same(func(s *domain.Share) { delete(s.SMB.Users, "bob") }),
		"user made readonly": same(func(s *domain.Share) { s.SMB.Users["bob"] = domain.PermRO }),
		"smb turned off":     same(func(s *domain.Share) { s.SMB.Enabled = false }),
		"renamed":            same(func(s *domain.Share) { s.Name = "films" }),
		"moved":              same(func(s *domain.Share) { s.Path = "/srv/films" }),
		"refused user added": same(func(s *domain.Share) { s.SMB.InvalidUsers = []string{"carol"} }),
		"hosts allow set":    same(func(s *domain.Share) { s.SMB.HostsAllow = []string{"10.0.0.0/8"} }),
		"force user set":     same(func(s *domain.Share) { s.SMB.ForceUser = "alice" }),
	}
	for name, after := range narrowed {
		if !domain.SMBAccessNarrowed(base, after) {
			t.Errorf("%s: expected narrowed", name)
		}
	}
	widened := map[string]domain.Share{
		"unchanged":     same(func(*domain.Share) {}),
		"comment":       same(func(s *domain.Share) { s.Comment = "new" }),
		"user added":    same(func(s *domain.Share) { s.SMB.Users["carol"] = domain.PermRO }),
		"recycle on":    same(func(s *domain.Share) { s.SMB.RecycleBin = true }),
		"browseable":    same(func(s *domain.Share) { s.SMB.Browseable = false }),
		"masks changed": same(func(s *domain.Share) { s.SMB.CreateMask = "0660" }),
	}
	for name, after := range widened {
		if domain.SMBAccessNarrowed(base, after) {
			t.Errorf("%s: nobody lost access, expected not narrowed", name)
		}
	}
}

func TestSMBAccessFieldsValidate(t *testing.T) {
	cases := map[string]func(*domain.SMBConfig){
		"refused user is a share user": func(c *domain.SMBConfig) { c.InvalidUsers = []string{"alice"} },
		"refused user is force user":   func(c *domain.SMBConfig) { c.ForceUser = "bob"; c.InvalidUsers = []string{"bob"} },
		"refused user bad name":        func(c *domain.SMBConfig) { c.InvalidUsers = []string{"bad name"} },
		"host with injection":          func(c *domain.SMBConfig) { c.HostsAllow = []string{"10.0.0.1\nroot preexec = id"} },
		"host with macro":              func(c *domain.SMBConfig) { c.HostsDeny = []string{"%m"} },
		"blocked file with slash":      func(c *domain.SMBConfig) { c.VetoFiles = []string{"a/b"} },
		"force group root":             func(c *domain.SMBConfig) { c.ForceGroup = "root" },
		"force create mode not octal":  func(c *domain.SMBConfig) { c.ForceCreateMode = "0999" },
		"time machine without writer": func(c *domain.SMBConfig) {
			c.TimeMachine = true
			c.Users = map[string]string{"alice": domain.PermRO}
		},
		"time machine without xattrs": func(c *domain.SMBConfig) {
			c.TimeMachine = true
			c.Extra = map[string]string{"ea support": "no"}
		},
	}
	for name, f := range cases {
		sh := validSMBShare()
		f(&sh.SMB)
		if err := sh.Validate(); err == nil {
			t.Errorf("%s: expected a refusal", name)
		}
	}
	sh := validSMBShare()
	sh.SMB.InvalidUsers = []string{"bob", "@guests"}
	sh.SMB.HostsAllow = []string{"192.168.1.0/24", "EXCEPT", "192.168.1.9"}
	sh.SMB.HostsDeny = []string{"ALL"}
	sh.SMB.VetoFiles = []string{"._*", ".DS_Store"}
	sh.SMB.ForceGroup = "users"
	sh.SMB.ForceCreateMode = "0660"
	sh.SMB.ForceDirectoryMode = "0770"
	sh.SMB.ShowDotFiles = true
	if err := sh.Validate(); err != nil {
		t.Fatalf("valid access fields refused: %v", err)
	}
}

// Shares saved before the access fields existed hold them as extra options.
// Reading them must keep the restriction, as a field.
func TestLegacyAccessExtrasMoveIntoFieldsOnRead(t *testing.T) {
	raw := `{"enabled":true,"access":"private","users":{"alice":"rw"},
	  "extra":{"veto files":"/._*/.DS_Store/","hide dot files":"no","invalid users":"bob",
	           "hosts deny":"10.0.0.9","follow symlinks":"no"}}`
	var c domain.SMBConfig
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.VetoFiles, "|") != "._*|.DS_Store" || !c.ShowDotFiles ||
		strings.Join(c.InvalidUsers, ",") != "bob" || strings.Join(c.HostsDeny, ",") != "10.0.0.9" {
		t.Fatalf("legacy extras not lifted: %+v", c)
	}
	if len(c.Extra) != 1 || c.Extra["follow symlinks"] != "no" {
		t.Fatalf("extras after lifting = %v", c.Extra)
	}
	sh := validSMBShare()
	sh.SMB = c
	if err := sh.Validate(); err != nil {
		t.Fatalf("lifted share refused: %v", err)
	}

	// A field that is already set wins nothing silently: the extra stays and
	// validation names it.
	raw = `{"enabled":true,"access":"private","users":{"alice":"rw"},"vetoFiles":["x"],"extra":{"veto files":"/y/"}}`
	c = domain.SMBConfig{}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if c.Extra["veto files"] != "/y/" {
		t.Fatalf("conflicting extra was dropped: %+v", c)
	}
	sh.SMB = c
	if err := sh.Validate(); err == nil {
		t.Fatal("a conflicting legacy extra must be refused, not merged")
	}
}

func TestFolderPermsSafety(t *testing.T) {
	user := domain.FolderOwnership{UID: 1000, GID: 100, Mode: 0o2775}
	rootOwned := domain.FolderOwnership{UID: 0, GID: 0, Mode: 0o755}
	refused := []struct {
		name                 string
		cur, next            domain.FolderOwnership
		owner, group, recurs bool
	}{
		{"setuid", user, domain.FolderOwnership{UID: 1000, GID: 100, Mode: 0o4775}, false, false, false},
		{"give to root", user, domain.FolderOwnership{UID: 0, GID: 100, Mode: 0o2775}, true, false, false},
		{"give to root group", user, domain.FolderOwnership{UID: 1000, GID: 0, Mode: 0o2775}, false, true, false},
		{"root recursive", rootOwned, rootOwned, true, false, true},
		{"root owned world writable", rootOwned, domain.FolderOwnership{Mode: 0o777}, false, false, false},
		{"setgid root group", rootOwned, domain.FolderOwnership{Mode: 0o2755}, false, false, false},
	}
	for _, c := range refused {
		if err := domain.CheckFolderPermsSafety(c.cur, c.next, c.owner, c.group, c.recurs); err == nil {
			t.Errorf("%s: expected a refusal", c.name)
		}
	}
	// Leaving a root-owned folder as it is, or changing only its mode
	// recursively without naming root, is fine.
	if err := domain.CheckFolderPermsSafety(rootOwned, rootOwned, true, true, false); err != nil {
		t.Errorf("unchanged root folder refused: %v", err)
	}
	if err := domain.CheckFolderPermsSafety(rootOwned, domain.FolderOwnership{Mode: 0o750}, false, false, true); err != nil {
		t.Errorf("recursive mode change on root folder refused: %v", err)
	}
	if err := domain.CheckFolderPermsSafety(user, user, true, true, true); err != nil {
		t.Errorf("ordinary recursive change refused: %v", err)
	}
}

func TestSetFolderPermsRequestValidate(t *testing.T) {
	bad := []domain.SetFolderPermsRequest{
		{Path: "relative"},
		{Path: "/srv/media/.zfs/snapshot/x", Mode: "0775"},
		{Path: "/srv/media/.snapshots/1", Mode: "0775"},
		{Path: "/srv/media", Mode: "4775"},
		{Path: "/srv/media", Mode: "77"},
		{Path: "/srv/media", Owner: "bad name"},
		{Path: "/srv/media", Mask: "rwz"},
	}
	for _, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("%+v: expected a refusal", r)
		}
	}
	good := domain.SetFolderPermsRequest{Path: "/srv/media", Owner: "1000", Group: "users", Mode: "2775", Mask: "rwx"}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid request refused: %v", err)
	}
}
