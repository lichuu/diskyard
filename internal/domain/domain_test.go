package domain_test

import (
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func intPtr(v int) *int { return &v }

func validSMBShare() domain.Share {
	return domain.Share{
		Name:    "media",
		Path:    "/srv/media",
		Comment: "Family media",
		SMB: domain.SMBConfig{
			Enabled:    true,
			Browseable: true,
			Access:     domain.AccessPrivate,
			Users:      map[string]string{"alice": domain.PermRW},
		},
	}
}

func TestShareNameValidation(t *testing.T) {
	validNames := []string{"a", "media", "Backup_01", "photos.2026-q1", strings.Repeat("a", 63)}
	for _, name := range validNames {
		sh := validSMBShare()
		sh.Name = name
		if err := sh.Validate(); err != nil {
			t.Errorf("expected valid share name %q, got error: %v", name, err)
		}
	}

	invalidNames := []string{
		"",
		strings.Repeat("a", 64),
		"-leading-dash",
		".leading-dot",
		"_leading-underscore",
		"has space",
		"evil]\n[pwned",
		"evil\x00name",
		"evil%u",
		"evil/path",
		"evil\\path",
		"evil\"quote",
		"global",
		"GLOBAL",
		"Global",
		"homes",
		"HOMES",
		"printers",
		"Printers",
	}
	for _, name := range invalidNames {
		sh := validSMBShare()
		sh.Name = name
		if err := sh.Validate(); err == nil {
			t.Errorf("expected invalid/reserved share name %q to fail validation", name)
		}
	}
}

func TestValidateAbsPathAndSharePathInjection(t *testing.T) {
	validPaths := []string{"/", "/srv", "/srv/media", "/srv/My Media", "/mnt/pool-1/sub_dir"}
	for _, p := range validPaths {
		if err := domain.ValidateAbsPath(p); err != nil {
			t.Errorf("expected valid path %q, got error: %v", p, err)
		}
	}

	invalidPaths := []string{
		"",
		"srv/media",
		"./media",
		"../etc/passwd",
		"/srv/../etc/passwd",
		"/srv/media/",
		"/srv//media",
		"/srv/media/.",
		"/srv/a\x00b",
		"/srv/a\nb",
		"/srv/a\rb",
		"/srv/a\tb",
		"/srv/a\x7fb",
		"/srv/a\x1bb",
	}
	for _, p := range invalidPaths {
		if err := domain.ValidateAbsPath(p); err == nil {
			t.Errorf("expected invalid path %q to fail ValidateAbsPath", p)
		}
	}

	// SMB-enabled share must reject Samba metacharacters in Path (%, ", \).
	smbBadPaths := []string{
		"/srv/data%u",
		"/srv/%(HOME)",
		"/srv/data\"quote",
		"/srv/data\\cont",
	}
	for _, p := range smbBadPaths {
		sh := validSMBShare()
		sh.Path = p
		if err := sh.Validate(); err == nil {
			t.Errorf("expected SMB share with unsafe path %q to fail validation", p)
		}
	}

	// NFS-only share permits paths with #, ", \ (escaped in octal by render.Exports).
	nfsShare := domain.Share{
		Name: "nfsdata",
		Path: `/srv/My #1 "Data"\dir`,
		NFS: domain.NFSConfig{
			Enabled: true,
			Clients: []domain.NFSClient{{Host: "192.0.2.0/24", Squash: domain.SquashRoot}},
		},
	}
	if err := nfsShare.Validate(); err != nil {
		t.Errorf("expected NFS-only share with escapable chars to pass validation, got: %v", err)
	}
}

func TestSambaValueAndExtraInjectionBoundaries(t *testing.T) {
	badValues := []string{
		"line1\nline2",
		"line1\rline2",
		"null\x00byte",
		"del\x7fchar",
		"tab\tchar",
		"macro %u",
		`quoted "val"`,
		`trailing\`,
		strings.Repeat("x", 201),
	}
	for _, v := range badValues {
		sh := validSMBShare()
		sh.Comment = v
		if err := sh.Validate(); err == nil {
			t.Errorf("expected unsafe comment %q to fail validation", v)
		}
	}

	// Safe extra options allowed.
	sh := validSMBShare()
	sh.SMB.Extra = map[string]string{
		"hide files":         "/desktop.ini/Thumbs.db/",
		"follow symlinks":    "no",
		"server smb encrypt": "required",
		"strict sync":        "yes",
	}
	if err := sh.Validate(); err != nil {
		t.Fatalf("expected safe SMB.Extra options to pass, got: %v", err)
	}

	// Dangerous RCE, include, privilege-escalation, override, and malformed extra keys MUST be rejected.
	dangerousKeys := []string{
		"",
		"   ",
		" veto files",
		"veto files ",
		"veto  files",
		"Veto Files",
		"key=val",
		"key\nnext",
		"key\x00null",
		strings.Repeat("a", 65),
		"preexec",
		"root preexec",
		"root  preexec",
		"postexec",
		"root postexec",
		"exec",
		"preexec close",
		"magic script",
		"magic output",
		"dfree command",
		"print command",
		"message command",
		"add share command",
		"shutdown script",
		"panic action",
		"passwd program",
		"include",
		"config file",
		"admin users",
		"path",
		"directory",
		"copy",
		"guest ok",
		"public",
		"read only",
		"writable",
		"writeable",
		"valid users",
		"invalid users",
		"write list",
		"read list",
		"force user",
		"force group",
		"vfs objects",
		"vfs object",
		// Access options are share fields, never extras.
		"veto files",
		"hide dot files",
		"hosts allow",
		"hosts deny",
		"allow hosts",
		"force create mode",
		"force directory mode",
		"inherit owner",
		"dos filemode",
		// Generated from the switches, and not on the allowlist.
		"fruit:aapl",
		"shadow:snapdir",
		"recycle:repository",
		"smb encrypt",
		"wide links",
	}
	for _, k := range dangerousKeys {
		sh := validSMBShare()
		sh.SMB.Extra = map[string]string{k: "yes"}
		if err := sh.Validate(); err == nil {
			t.Errorf("expected dangerous/invalid SMB.Extra key %q to be rejected", k)
		}
	}

	// Unsafe values in SMB.Extra MUST be rejected.
	for _, v := range []string{"yes\nroot preexec = id", "yes\x00", "%u", `"yes"`, `yes\`} {
		sh := validSMBShare()
		sh.SMB.Extra = map[string]string{"follow symlinks": v}
		if err := sh.Validate(); err == nil {
			t.Errorf("expected unsafe SMB.Extra value %q to be rejected", v)
		}
	}
}

func TestSMBConfigInvariants(t *testing.T) {
	t.Run("must_enable_smb_or_nfs", func(t *testing.T) {
		sh := domain.Share{Name: "none", Path: "/srv/none"}
		if err := sh.Validate(); err == nil {
			t.Fatal("expected error when neither SMB nor NFS enabled")
		}
	})

	t.Run("public_forbids_users", func(t *testing.T) {
		sh := validSMBShare()
		sh.SMB.Access = domain.AccessPublic
		if err := sh.Validate(); err == nil {
			t.Fatal("expected error for public share with users")
		}
	})

	t.Run("readonly_access_rules", func(t *testing.T) {
		sh := validSMBShare()
		sh.SMB.Access = domain.AccessReadOnly
		if err := sh.Validate(); err == nil {
			t.Fatal("expected error for readonly share with users")
		}
		sh.SMB.Users = nil
		if err := sh.Validate(); err != nil {
			t.Fatalf("expected valid readonly share without users, got: %v", err)
		}
		sh.SMB.TimeMachine = true
		if err := sh.Validate(); err == nil {
			t.Fatal("expected TimeMachine on readonly share to fail")
		}
	})

	t.Run("secure_requires_rw_users", func(t *testing.T) {
		sh := validSMBShare()
		sh.SMB.Access = domain.AccessSecure
		sh.SMB.Users = map[string]string{"alice": domain.PermRO}
		if err := sh.Validate(); err == nil {
			t.Fatal("expected error for secure share with ro user")
		}
		sh.SMB.Users = nil
		if err := sh.Validate(); err == nil {
			t.Fatal("expected error for secure share with no users")
		}
	})

	t.Run("private_requires_valid_users_and_perms", func(t *testing.T) {
		sh := validSMBShare()
		sh.SMB.Users = nil
		if err := sh.Validate(); err == nil {
			t.Fatal("expected error for private share with no users")
		}
		sh.SMB.Users = map[string]string{"BAD USER": domain.PermRW}
		if err := sh.Validate(); err == nil {
			t.Fatal("expected error for invalid username")
		}
		sh.SMB.Users = map[string]string{"alice": "admin"}
		if err := sh.Validate(); err == nil {
			t.Fatal("expected error for invalid permission")
		}
	})

	t.Run("force_user_root_blocked", func(t *testing.T) {
		sh := validSMBShare()
		sh.SMB.ForceUser = "root"
		if err := sh.Validate(); err == nil {
			t.Fatal("expected forceUser=root to be rejected")
		}
		sh.SMB.ForceUser = "alice"
		if err := sh.Validate(); err != nil {
			t.Fatalf("expected valid forceUser=alice, got: %v", err)
		}
	})

	t.Run("masks_and_timemachine_rules", func(t *testing.T) {
		sh := validSMBShare()
		sh.SMB.CreateMask = "664"
		if err := sh.Validate(); err == nil {
			t.Fatal("expected invalid createMask 664 to fail")
		}
		sh.SMB.CreateMask = "0664"
		sh.SMB.DirectoryMask = "0888"
		if err := sh.Validate(); err == nil {
			t.Fatal("expected invalid directoryMask 0888 to fail")
		}
		sh.SMB.DirectoryMask = "0775"
		sh.SMB.TimeMachine = true
		sh.SMB.RecycleBin = true
		if err := sh.Validate(); err == nil {
			t.Fatal("expected TimeMachine + RecycleBin to fail")
		}
		sh.SMB.RecycleBin = false
		sh.SMB.Access = domain.AccessPublic
		sh.SMB.Users = nil
		if err := sh.Validate(); err == nil {
			t.Fatal("expected TimeMachine on public share to fail")
		}
	})

	t.Run("previous_versions_rules", func(t *testing.T) {
		sh := validSMBShare()
		sh.SMB.PreviousVersions = true
		sh.SMB.RecycleBin = true
		sh.SMB.WindowsACLs = true
		sh.SMB.Audit = true
		if err := sh.Validate(); err != nil {
			t.Fatalf("Previous Versions with recycle bin, ACLs and audit should be valid: %v", err)
		}
		sh.SMB.RecycleBin = false
		sh.SMB.TimeMachine = true
		if err := sh.Validate(); err == nil {
			t.Fatal("expected TimeMachine + Previous Versions to fail")
		}
		sh.SMB.TimeMachine = false
		for _, backend := range []string{"", "zfs", "btrfs"} {
			sh.SMB.PreviousVersionsBackend = backend
			if err := sh.Validate(); err != nil {
				t.Fatalf("backend %q should be valid: %v", backend, err)
			}
		}
		sh.SMB.PreviousVersionsBackend = "ext4"
		if err := sh.Validate(); err == nil {
			t.Fatal("expected unknown Previous Versions backend to fail")
		}
	})
}

func TestValidateNFSHostAndConfig(t *testing.T) {
	validHosts := []string{
		"*",
		"192.0.2.10",
		"192.0.2.0/24",
		"::1",
		"2001:db8::1",
		"2001:db8::/32",
		"client1",
		"workstation.lan.example.com",
		"*.lan.example.com",
	}
	for _, h := range validHosts {
		if err := domain.ValidateNFSHost(h); err != nil {
			t.Errorf("expected valid NFS host %q, got error: %v", h, err)
		}
	}

	invalidHosts := []string{
		"",
		" ",
		"192.0.2.0/33",
		"2001:db8::/129",
		"192.0.2.1(rw,no_root_squash)",
		"192.0.2.1 *(rw,no_root_squash)",
		"192.0.2.1\n/ *(rw,no_root_squash)",
		"192.0.2.1\x00",
		"host#comment",
		"host;id",
		"-badhost",
		"badhost-",
		"*.",
		"*.*.example.com",
		"fe80::1%eth0",
		"fe80::1%x(rw) *(rw,no_root_squash)",
		"fe80::1%x\n/ *(rw,no_root_squash)",
		strings.Repeat("a.", 130) + "com",
	}
	for _, h := range invalidHosts {
		if err := domain.ValidateNFSHost(h); err == nil {
			t.Errorf("expected invalid/injection NFS host %q to be rejected", h)
		}
	}

	t.Run("duplicate_and_option_bounds", func(t *testing.T) {
		dup := domain.NFSConfig{
			Enabled: true,
			Clients: []domain.NFSClient{
				{Host: "NAS.Example.com", Squash: domain.SquashRoot},
				{Host: "nas.example.com", Squash: domain.SquashAll},
			},
		}
		if err := dup.Validate(); err == nil {
			t.Fatal("expected duplicate case-insensitive NFS client to fail")
		}

		badSquash := domain.NFSConfig{
			Enabled: true,
			Clients: []domain.NFSClient{{Host: "10.0.0.1", Squash: "root,no_root_squash"}},
		}
		if err := badSquash.Validate(); err == nil {
			t.Fatal("expected invalid squash to fail")
		}

		badUID := domain.NFSConfig{
			Enabled: true,
			Clients: []domain.NFSClient{{Host: "10.0.0.1", Squash: domain.SquashAll, AnonUID: intPtr(-1)}},
		}
		if err := badUID.Validate(); err == nil {
			t.Fatal("expected negative anonUid to fail")
		}

		highGID := domain.NFSConfig{
			Enabled: true,
			Clients: []domain.NFSClient{{Host: "10.0.0.1", Squash: domain.SquashAll, AnonGID: intPtr(domain.MaxAnonID + 1)}},
		}
		if err := highGID.Validate(); err == nil {
			t.Fatal("expected anonGid above the largest id to fail")
		}
		// Ids past 65534 are ordinary on hosts with large id ranges (AD,
		// LDAP, systemd-homed); V1 took them and V2 must too.
		bigGID := domain.NFSConfig{
			Enabled: true,
			Clients: []domain.NFSClient{{Host: "10.0.0.1", Squash: domain.SquashAll, AnonUID: intPtr(100000), AnonGID: intPtr(100000)}},
		}
		if err := bigGID.Validate(); err != nil {
			t.Fatalf("anon ids above 65534 must be allowed: %v", err)
		}

		negFSID := domain.NFSConfig{
			Enabled: true,
			FSID:    -1,
			Clients: []domain.NFSClient{{Host: "10.0.0.1", Squash: domain.SquashRoot}},
		}
		if err := negFSID.Validate(); err == nil {
			t.Fatal("expected negative fsid to fail")
		}
	})
}

func TestValidatePassword(t *testing.T) {
	valid := []string{
		"12345678",
		"S3cur3!P@ssword#2026",
		strings.Repeat("a", 256),
	}
	for _, pw := range valid {
		if err := domain.ValidatePassword(pw); err != nil {
			t.Errorf("expected valid password len=%d, got: %v", len(pw), err)
		}
	}

	invalid := []string{
		"",
		"short7!",
		strings.Repeat("a", 257),
		"password\nwithnewline",
		"password\rwithcr",
		"password\x00withnull",
		"password\twithtab",
		"password\x7fwithdel",
		"password\x1bwithesc",
	}
	for _, pw := range invalid {
		if err := domain.ValidatePassword(pw); err == nil {
			t.Errorf("expected invalid password %q to fail validation", pw)
		}
	}
}

func TestStorageOpRequestDevicePathInjection(t *testing.T) {
	validReqs := []domain.StorageOpRequest{
		{
			Action:  "create_pool",
			Kind:    "zfs",
			Pool:    "tank0",
			Layout:  "mirror",
			Devices: []string{"/dev/sda", "/dev/nvme0n1p1", "/dev/disk/by-id/ata-WDC_WD40EFRX-1.0"},
		},
		{
			Action:  "wipe_disk",
			Kind:    "disk",
			Devices: []string{"/dev/sdb"},
		},
		{
			Action:     "create_pool",
			Kind:       "btrfs",
			Pool:       "data_pool",
			Devices:    []string{"/dev/mapper/vg0-data"},
			Mountpoint: "/mnt/data",
		},
	}
	for i, req := range validReqs {
		if err := req.Validate(); err != nil {
			t.Errorf("valid storage req %d failed: %v", i, err)
		}
	}

	maliciousDevices := []string{
		"",
		"/etc/passwd",
		"/dev/",
		"/dev/.",
		"/dev/..",
		"/dev/../etc/passwd",
		"/dev/../../etc/shadow",
		"/dev/disk/by-id/../../../tmp/evil",
		"/dev/./sda",
		"/dev//sda",
		"/dev/sda/",
		"/dev/-rf",
		"/dev/disk/-flag",
		"/dev/sda;rm -rf /",
		"/dev/sda$(id)",
		"/dev/sda`id`",
		"/dev/sda /dev/sdb",
		"/dev/sda\n/dev/sdb",
		"/dev/sda\x00",
		"sda",
	}
	for _, dev := range maliciousDevices {
		req := domain.StorageOpRequest{
			Action:  "wipe_disk",
			Kind:    "disk",
			Devices: []string{dev},
		}
		if err := req.Validate(); err == nil {
			t.Errorf("expected malicious/invalid device path %q to be rejected", dev)
		}
	}

	invalidReqs := []domain.StorageOpRequest{
		{Action: "rm_rf", Kind: "zfs", Pool: "tank", Devices: []string{"/dev/sda"}},
		{Action: "create_pool", Kind: "ext4", Pool: "tank", Devices: []string{"/dev/sda"}},
		{Action: "create_pool", Kind: "zfs", Pool: "-badpool", Devices: []string{"/dev/sda"}},
		{Action: "create_pool", Kind: "zfs", Pool: "tank;id", Devices: []string{"/dev/sda"}},
		{Action: "create_pool", Kind: "zfs", Pool: "tank"}, // 0 devices
		{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sda", "/dev/sdb"}},
		{Action: "create_pool", Kind: "zfs", Pool: "tank", Devices: []string{"/dev/sda"}, Mountpoint: "../mnt/evil"},
	}
	for i, req := range invalidReqs {
		if err := req.Validate(); err == nil {
			t.Errorf("expected invalid storage req %d (%+v) to fail validation", i, req)
		}
	}
}

func TestAlertRouteValidateKindFields(t *testing.T) {
	ok := []domain.AlertRoute{
		{Name: "n", Kind: "ntfy", Endpoint: "https://ntfy.sh/x"},
		{Name: "p", Kind: "pushover", Endpoint: "uQiRzpo4DXghDmr9QzzfQu27cmVRsG"},
		{Name: "p2", Kind: "pushover", Endpoint: "https://api.pushover.net/1/messages.json", Config: map[string]string{"user": "u1"}},
		{Name: "t", Kind: "telegram", Endpoint: "https://api.telegram.org/botX/sendMessage", Config: map[string]string{"chatId": "-1"}},
		{Name: "s", Kind: "smtp", Endpoint: "mail.example.com:587", Config: map[string]string{"from": "a@x", "to": "b@x"}},
		{Name: "h", Kind: "heartbeat", Endpoint: "https://hc-ping.com/uuid", Config: map[string]string{"failEndpoint": "https://hc-ping.com/uuid/fail"}},
	}
	for _, r := range ok {
		if err := r.Validate(); err != nil {
			t.Errorf("%s rejected: %v", r.Kind, err)
		}
	}
	bad := []domain.AlertRoute{
		{Name: "n", Kind: "ntfy", Endpoint: "ntfy.sh/x"},
		{Name: "w", Kind: "webhook", Endpoint: "file:///etc/passwd"},
		{Name: "t", Kind: "telegram", Endpoint: "https://api.telegram.org/botX/sendMessage"},
		{Name: "s", Kind: "smtp", Endpoint: "mail.example.com", Config: map[string]string{"from": "a@x", "to": "b@x"}},
		{Name: "s2", Kind: "smtp", Endpoint: "mail.example.com:25"},
		{Name: "p", Kind: "pushover", Endpoint: "https://api.pushover.net/1/messages.json"},
		{Name: "h", Kind: "heartbeat", Endpoint: "https://hc-ping.com/uuid", Config: map[string]string{"failEndpoint": "gopher://x"}},
	}
	for _, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("%s route %+v accepted", r.Kind, r)
		}
	}
}

// Previous Versions lists <label>_<UTC time>: Samba cuts the name at the
// first '_', matches the label against shadow:snapprefix and reads the rest
// with shadow:format.
func TestInPreviousVersions(t *testing.T) {
	listed := []string{
		"auto-3f9a1c2b4d5e6f70_20261212-003000",
		"manual_20261212-003000",
		"hourly-v1-snap-media-hourly_20261212-003000",
		"before.upgrade:1_20261212-003000",
	}
	for _, name := range listed {
		if !domain.InPreviousVersions(name) {
			t.Errorf("%q is not listed", name)
		}
	}
	skipped := []string{
		"20261212-003000",                       // no label
		"_20261212-003000",                      // empty label
		"auto-3f9a1c2b4d5e6f70-20261212-003000", // the old job naming
		"my_snaps-job_20261212-003000",          // '_' inside the label
		"manual_2026-12-12",                     // not the time layout
		"manual_20261312-003000",                // month 13
		"-dash_20261212-003000",
		"manual-2026-12-12",
		"repl-job-20261212-003000",
	}
	for _, name := range skipped {
		if domain.InPreviousVersions(name) {
			t.Errorf("%q is listed", name)
		}
	}
	if domain.ShadowFormat != domain.SnapDelimiter+"%Y%m%d-%H%M%S" {
		t.Errorf("shadow:format %q must be the delimiter followed by domain.SnapTimeLayout in strptime form", domain.ShadowFormat)
	}
	if got := domain.VersionsLabel("my_snaps-a_b"); got != "my-snaps-a-b" {
		t.Errorf("VersionsLabel = %q", got)
	}
}

// OwnsSnapshot takes exactly stem + time, whichever character ends the stem.
func TestOwnsSnapshot(t *testing.T) {
	cases := []struct {
		stem, name string
		want       bool
	}{
		{"auto-job1_", "auto-job1_20261212-003000", true},
		{"auto-job1-", "auto-job1-20261212-003000", true},
		{"auto-job1_", "auto-job1-20261212-003000", false},
		{"auto-job1-", "auto-job1_20261212-003000", false},
		{"auto-job1_", "auto-job1_20261212-003000-x", false},
		{"auto-job1_", "auto-job10_20261212-003000", false},
		{"auto-job1_", "auto-job1_by-hand", false},
		{"repl-job1-", "repl-job1-20261212-003000", true},
	}
	for _, c := range cases {
		if got := domain.OwnsSnapshot(c.stem, c.name); got != c.want {
			t.Errorf("OwnsSnapshot(%q, %q) = %v, want %v", c.stem, c.name, got, c.want)
		}
	}
}

// The command it names must run as the service user, whose database it is.
func TestOIDCWithoutAnyAdminNamesThePasswdCommand(t *testing.T) {
	cfg := &domain.OIDCConfig{
		Enabled:      true,
		Issuer:       "https://id.example.com",
		ClientID:     "diskyard",
		RedirectURL:  "https://nas.example.com/api/v1/oidc/callback",
		ViewerGroups: []string{"family"},
	}
	err := cfg.Validate(false)
	if err == nil || !strings.Contains(err.Error(), "sudo -u _diskyard diskyard passwd") {
		t.Fatalf("Validate(false) = %v, want it to name sudo -u _diskyard diskyard passwd", err)
	}
}
