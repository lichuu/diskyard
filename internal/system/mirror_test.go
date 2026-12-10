package system

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseDestination(t *testing.T) {
	good := map[string][2]string{
		"b2:my-bucket/photos":    {"b2", "my-bucket/photos"},
		"offsite:bucket":         {"offsite", "bucket"},
		"s3_main:b/a b/c.d":      {"s3_main", "b/a b/c.d"},
		"remote-2:bucket/x-y_z":  {"remote-2", "bucket/x-y_z"},
		"0remote:bucket/2026/01": {"0remote", "bucket/2026/01"},
	}
	for in, want := range good {
		r, p, err := ParseDestination(in)
		if err != nil || r != want[0] || p != want[1] {
			t.Errorf("%q: %q %q %v", in, r, p, err)
		}
	}
	bad := []string{
		"", "bucket", ":bucket", "b2:", "-b2:bucket", "--config=/tmp/x:bucket", "b2,env_auth=true:bucket",
		":s3,provider=AWS:bucket", "b2:-bucket", "b2:/bucket", "b2:bucket/../other", "b2:bucket/./x",
		"b2:bucket//x", "b2:bucket/", "b2:a:b", "b2:bucket\nx", "b2:bucket\x00", "b2:bucket\\x",
		"b 2:bucket", "b.2:bucket", "b2:bucket/ x", "b2:..", "b2:.", "b2:bucket x",
		strings.Repeat("a", 65) + ":bucket", "b2:" + strings.Repeat("a", 1100),
	}
	for _, in := range bad {
		if _, _, err := ParseDestination(in); err == nil {
			t.Errorf("%q was accepted", in)
		}
	}
}

func TestCheckMirrorSource(t *testing.T) {
	for _, ok := range []string{"/mnt/photos", "/srv/a b/c", "/mnt/-x"} {
		if err := CheckMirrorSource(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "/", "mnt/photos", "/mnt/../etc", "/mnt/photos/", "/mnt/a:b", "/mnt/a\nb", "/mnt//a", "-x", "/mnt/./a"} {
		if err := CheckMirrorSource(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func intp(n int) *int { return &n }

func TestValidateMirrors(t *testing.T) {
	base := func() MirrorConfig {
		return MirrorConfig{Name: "photos", Source: "/mnt/photos", Destination: "b2:bucket/photos", Schedule: JobSchedule{At: "03:00"}}
	}
	if err := ValidateMirrors([]MirrorConfig{base()}); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(m *MirrorConfig){
		"name":             func(m *MirrorConfig) { m.Name = "-photos" },
		"name dot":         func(m *MirrorConfig) { m.Name = ".photos" },
		"name state file":  func(m *MirrorConfig) { m.Name = "Remotes.json" },
		"source":           func(m *MirrorConfig) { m.Source = "/mnt/../etc" },
		"destination":      func(m *MirrorConfig) { m.Destination = "--config:x" },
		"mode":             func(m *MirrorConfig) { m.Mode = "bisync" },
		"schedule":         func(m *MirrorConfig) { m.Schedule.At = "25:00" },
		"max delete copy":  func(m *MirrorConfig) { m.MaxDelete = intp(5) },
		"max delete big":   func(m *MirrorConfig) { m.Mode = MirrorMirror; m.MaxDelete = intp(1000001) },
		"max delete neg":   func(m *MirrorConfig) { m.Mode = MirrorMirror; m.MaxDelete = intp(-1) },
		"limit":            func(m *MirrorConfig) { m.LimitUploadKiB = -1 },
		"exclude empty":    func(m *MirrorConfig) { m.Excludes = []string{""} },
		"exclude newline":  func(m *MirrorConfig) { m.Excludes = []string{"*.tmp\n--delete"} },
		"heartbeat no env": func(m *MirrorConfig) { m.Heartbeat = &JobHeartbeat{Kind: HeartbeatHealthchecks, URLEnv: "HC"} },
		"heartbeat verify": func(m *MirrorConfig) {
			m.EnvFile = "/etc/diskyard/m.env"
			m.Heartbeat = &JobHeartbeat{Kind: HeartbeatHealthchecks, URLEnv: "HC", VerifyURLEnv: "V"}
		},
	}
	for name, edit := range cases {
		m := base()
		edit(&m)
		if err := ValidateMirrors([]MirrorConfig{m}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	m := base()
	m.Mode, m.MaxDelete = MirrorMirror, intp(0)
	if err := ValidateMirrors([]MirrorConfig{m}); err != nil {
		t.Errorf("max_delete 0: %v", err)
	}
	a, b := base(), base()
	b.Name = "PHOTOS"
	if err := ValidateMirrors([]MirrorConfig{a, b}); err == nil {
		t.Error("names differing only in case were accepted")
	}
}

func TestRcloneArgsRoundTrip(t *testing.T) {
	runs := []RcloneRun{
		{Mode: MirrorCopy, Source: "/mnt/photos", Destination: "b2:bucket/photos"},
		{Mode: MirrorMirror, Source: "/mnt/photos", Destination: "b2:bucket/photos", MaxDelete: 0, DryRun: true, Debug: true},
		{Mode: MirrorMirror, Source: "/mnt/a b", Destination: "offsite:x", MaxDelete: 1000, LimitUploadKiB: 2048,
			Excludes: []string{"*.tmp", "-rf", "--delete-before"}, Config: "/root/.config/rclone/rclone.conf"},
	}
	for _, r := range runs {
		args := RcloneArgs(r)
		if err := CheckRcloneArgs(args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
		// The paths always come after "--".
		if args[len(args)-3] != "--" {
			t.Errorf("%v: no -- before the paths", args)
		}
	}
	if err := CheckRcloneArgs(ListRemotesArgs("")); err != nil {
		t.Error(err)
	}
	if err := CheckRcloneArgs(ListRemotesArgs("/etc/rclone.conf")); err != nil {
		t.Error(err)
	}
	if err := CheckRcloneArgs(VersionArgs()); err != nil {
		t.Error(err)
	}
}

func TestCheckRcloneArgsRefuses(t *testing.T) {
	ok := RcloneArgs(RcloneRun{Mode: MirrorMirror, Source: "/mnt/photos", Destination: "b2:bucket/photos", MaxDelete: 10})
	with := func(edit func([]string) []string) []string { return edit(slices.Clone(ok)) }
	bad := [][]string{
		nil,
		{"purge", "b2:bucket"},
		{"delete", "b2:bucket"},
		{"config", "create", "x", "s3"},
		{"listremotes", "--long"},
		{"listremotes", "--config", "relative.conf"},
		{"version", "--check"},
		{"mount", "b2:bucket", "/mnt"},
		{"bisync", "/mnt/a/", "b2:b"},
		with(func(a []string) []string { a[0] = "move"; return a }),
		with(func(a []string) []string { return append(a, "--delete-before") }),
		with(func(a []string) []string { return slices.Insert(a, 10, "--backup-dir", "b2:old") }),
		with(func(a []string) []string { return slices.Insert(a, 10, "--rc") }),
		with(func(a []string) []string { a[len(a)-1] = "b2:bucket/../x"; return a }),
		with(func(a []string) []string { a[len(a)-1] = "--config=/etc/x"; return a }),
		with(func(a []string) []string { a[len(a)-2] = "/mnt/a:b/"; return a }),
		with(func(a []string) []string { a[len(a)-2] = "b2:other/"; return a }),
		with(func(a []string) []string { a[len(a)-2] = "/mnt/photos"; return a }),
		with(func(a []string) []string { a[len(a)-3] = "-x"; return a }),
		with(func(a []string) []string { return a[:len(a)-1] }),
		with(func(a []string) []string { return append(a, "extra") }),
		with(func(a []string) []string { a[9] = "-1"; return a }),
		with(func(a []string) []string { a[9] = "010"; return a }),
		with(func(a []string) []string { a[4] = "DEBUG\n"; return a }),
		with(func(a []string) []string { return slices.Insert(a, 10, "--exclude=a\nb") }),
		with(func(a []string) []string { return slices.Insert(a, 10, "--config", "../x") }),
		with(func(a []string) []string { return slices.Insert(a, 10, "--bwlimit", "10M") }),
	}
	for _, a := range bad {
		if err := CheckRcloneArgs(a); err == nil {
			t.Errorf("%q was accepted", a)
		}
	}
}

func TestRcloneEnv(t *testing.T) {
	if err := checkRcloneEnv([]string{"RCLONE_CONFIG_B2_TYPE=b2", "RCLONE_CONFIG_OFFSITE_SECRET_ACCESS_KEY=x"}); err != nil {
		t.Fatal(err)
	}
	for _, kv := range []string{"RCLONE_CONFIG=/tmp/x", "RCLONE_CONFIG_PASS=x", "RCLONE_PASSWORD_COMMAND=sh", "LD_PRELOAD=/x.so",
		"RCLONE_CONFIG_B2_TYPE", "RCLONE_CONFIG_B2_PASSWORD_COMMAND=x", "RCLONE_CONFIG_B2_TYPE=a\nb", "PATH=/tmp"} {
		if err := checkRcloneEnv([]string{kv}); err == nil {
			t.Errorf("%q was accepted", kv)
		}
	}
}

func TestMirrorRemote(t *testing.T) {
	good := []MirrorRemote{
		{Name: "b2", Kind: RemoteB2},
		{Name: "offsite", Kind: RemoteS3, Provider: "AWS", Region: "eu-west-1"},
		{Name: "r2", Kind: RemoteS3, Provider: "Cloudflare", Endpoint: "https://0123abcd.r2.example.com", Region: "auto"},
		{Name: "minio", Kind: RemoteS3, Provider: "Minio", Endpoint: "http://192.0.2.10:9000"},
		{Name: "wasabi", Kind: RemoteS3, Provider: "Wasabi", Endpoint: "s3.eu-central-1.example.com"},
	}
	for _, r := range good {
		if err := r.Validate(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := []MirrorRemote{
		{Name: "b-2", Kind: RemoteB2},
		{Name: "_b2", Kind: RemoteB2},
		{Name: "b2", Kind: "drive"},
		{Name: "b2", Kind: RemoteB2, Endpoint: "https://example.com"},
		{Name: "s", Kind: RemoteS3, Provider: "Evil"},
		{Name: "s", Kind: RemoteS3, Provider: "Minio"},
		{Name: "s", Kind: RemoteS3, Provider: "Minio", Endpoint: "http://minio.example.com"},
		{Name: "s", Kind: RemoteS3, Provider: "Minio", Endpoint: "https://u:p@example.com"},
		{Name: "s", Kind: RemoteS3, Provider: "Minio", Endpoint: "https://example.com/path"},
		{Name: "s", Kind: RemoteS3, Provider: "Minio", Endpoint: "https://example.com:99999"},
		{Name: "s", Kind: RemoteS3, Provider: "Minio", Endpoint: "https://example.com\n"},
		{Name: "s", Kind: RemoteS3, Provider: "AWS", Region: "EU WEST"},
	}
	for _, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("%+v was accepted", r)
		}
	}
	env := RemoteEnv(good[1], map[string]string{"ACCESS_KEY_ID": "AK", "SECRET_ACCESS_KEY": "SK"})
	for k := range env {
		if !RemoteEnvAllowed("offsite", RemoteS3, k) {
			t.Errorf("%s not allowed", k)
		}
		if err := checkRcloneEnv([]string{k + "=" + env[k]}); err != nil {
			t.Error(err)
		}
	}
	if env["RCLONE_CONFIG_OFFSITE_TYPE"] != "s3" || env["RCLONE_CONFIG_OFFSITE_PROVIDER"] != "AWS" {
		t.Errorf("%v", env)
	}
	if RemoteEnvAllowed("offsite", RemoteB2, "RCLONE_CONFIG_OFFSITE_PROVIDER") || RemoteEnvAllowed("offsite", RemoteS3, "RCLONE_CONFIG_OTHER_TYPE") {
		t.Error("a variable of another kind or remote was allowed")
	}
}

func TestUnmountedFstab(t *testing.T) {
	fstab := []byte("# comment\nUUID=a / ext4 defaults 0 1\nUUID=b /mnt/disk1 ext4 defaults 0 2\n/dev/sdc1 /mnt/with\\040space xfs noauto 0 0\nUUID=c none swap sw 0 0\n")
	info := []byte("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n30 22 8:17 / /mnt/disk1 rw - ext4 /dev/sdb1 rw\n")
	if got := UnmountedFstab("/mnt/disk1/photos", fstab, info); got != "" {
		t.Errorf("mounted disk: %q", got)
	}
	if got := UnmountedFstab("/mnt/with space/a", fstab, info); got != "/mnt/with space" {
		t.Errorf("unmounted: %q", got)
	}
	if got := UnmountedFstab("/srv/a", fstab, info); got != "" {
		t.Errorf("root: %q", got)
	}
}

func TestMirrorSourceReady(t *testing.T) {
	root := t.TempDir()
	root, _ = filepath.EvalSymlinks(root)
	s := &System{Root: root, Cfg: DevHostConfig()}
	if err := os.MkdirAll(filepath.Join(root, "mnt/empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "mnt/full"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mnt/full/a"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "mnt/full"), filepath.Join(root, "mnt/link")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.CheckMirrorSourceReady(ctx, "/mnt/full"); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{"/mnt/empty": "is empty", "/mnt/missing": "does not exist", "/mnt/link": "symbolic link"} {
		if err := s.CheckMirrorSourceReady(ctx, p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", p, err)
		}
	}
}
