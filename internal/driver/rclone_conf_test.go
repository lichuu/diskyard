package driver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestRcloneObscureRoundTrip(t *testing.T) {
	for _, p := range []string{"", "x", "a much longer password with spaces & symbols €"} {
		ob, err := RcloneObscure(p)
		if err != nil {
			t.Fatal(err)
		}
		if ob == p || (len(p) > 1 && strings.Contains(ob, p)) {
			t.Fatalf("obscured %q contains the password", ob)
		}
		got, err := rcloneReveal(ob)
		if err != nil || got != p {
			t.Fatalf("reveal(obscure(%q)) = %q err=%v", p, got, err)
		}
	}
	// A value obscured by rclone 1.6x itself (`rclone obscure potato`).
	if got, err := rcloneReveal("YmJiYmJiYmJiYmJiYmJiYp3gcEWbAw"); err != nil || got != "potato" {
		t.Fatalf("reveal of rclone's own output = %q err=%v", got, err)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Saving a remote keeps secrets the form left blank and options the page
// does not show, and never lists a secret back.
func TestSaveManagedRemoteKeepsStoredSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rclone.conf")
	r := domain.CloudRemote{Name: "minio", Provider: "s3", Options: map[string]string{"provider": "Minio", "access_key_id": "id", "endpoint": "http://minio:9000"}}
	if err := saveManagedRemote(path, r, nil); err == nil {
		t.Fatal("an S3 remote without its secret key was saved")
	}
	if err := saveManagedRemote(path, r, map[string]string{"secret_access_key": "s3cret"}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("config mode %v", fi.Mode().Perm())
	}
	// An option set by hand with rclone config.
	if err := os.WriteFile(path, []byte(readFile(t, path)+"storage_class = STANDARD_IA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Options["region"] = "eu-1"
	if err := saveManagedRemote(path, r, map[string]string{"secret_access_key": ""}); err != nil {
		t.Fatal(err)
	}
	conf := readFile(t, path)
	for _, want := range []string{"secret_access_key = s3cret", "region = eu-1", "storage_class = STANDARD_IA", "env_auth = false", "type = s3"} {
		if !strings.Contains(conf, want) {
			t.Fatalf("config lacks %q:\n%s", want, conf)
		}
	}
	list, err := ReadRcloneRemotes(path)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if !list[0].Managed || len(list[0].SecretsSet) != 1 || list[0].SecretsSet[0] != "secret_access_key" {
		t.Fatalf("listed remote = %+v", list[0])
	}
	for _, v := range list[0].Options {
		if v == "s3cret" {
			t.Fatal("secret listed as an option")
		}
	}
	// The type of an existing remote cannot change.
	if err := saveManagedRemote(path, domain.CloudRemote{Name: "minio", Provider: "b2", Options: map[string]string{"account": "a"}}, map[string]string{"key": "k"}); err == nil {
		t.Fatal("type change accepted")
	}
}

func TestSaveManagedRemoteObscuresPasswords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rclone.conf")
	err := saveManagedRemote(path, domain.CloudRemote{Name: "box", Provider: "sftp", Options: map[string]string{"host": "sftp.example", "user": "u"}}, map[string]string{"pass": "hunter22"})
	if err != nil {
		t.Fatal(err)
	}
	conf := readFile(t, path)
	if strings.Contains(conf, "hunter22") {
		t.Fatalf("plain password in config:\n%s", conf)
	}
	var ob string
	for _, l := range strings.Split(conf, "\n") {
		if v, ok := strings.CutPrefix(l, "pass = "); ok {
			ob = v
		}
	}
	if got, err := rcloneReveal(ob); err != nil || got != "hunter22" {
		t.Fatalf("reveal = %q err=%v", got, err)
	}
	// A PEM key is stored on one line with \n escapes, as rclone reads it.
	err = saveManagedRemote(path, domain.CloudRemote{Name: "box", Provider: "sftp", Options: map[string]string{"host": "sftp.example", "user": "u"}}, map[string]string{"key_pem": "-----BEGIN KEY-----\r\nabc\r\n-----END KEY-----\r\n"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, path), `key_pem = -----BEGIN KEY-----\nabc\n-----END KEY-----`) {
		t.Fatalf("key_pem:\n%s", readFile(t, path))
	}
	// A value cannot add a line (and with it another setting).
	if err := saveManagedRemote(path, domain.CloudRemote{Name: "box", Provider: "sftp", Options: map[string]string{"host": "sftp.example\nkey_file = /etc/shadow", "user": "u"}}, nil); err == nil {
		t.Fatal("newline in an option accepted")
	}
}

// Importing a crypt remote brings the remote it stores into along, and
// never replaces a remote Diskyard already has.
func TestImportRcloneRemotesWithDependencies(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "root.conf")
	dst := filepath.Join(dir, "diskyard.conf")
	if err := os.WriteFile(src, []byte("[gdrive]\ntype = drive\ntoken = {\"access_token\":\"x\"}\n\n[gdrive-crypt]\ntype = crypt\nremote = gdrive:backup\npassword = obscured\n\n[other]\ntype = local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ImportRcloneRemotes(src, dst, []string{"gdrive-crypt"})
	if err != nil || strings.Join(got, ",") != "gdrive-crypt,gdrive" {
		t.Fatalf("imported %v err=%v", got, err)
	}
	names, _ := RcloneRemoteNames(dst)
	if names["gdrive"] != "drive" || names["gdrive-crypt"] != "crypt" || names["other"] != "" {
		t.Fatalf("dst remotes = %v", names)
	}
	if !strings.Contains(readFile(t, dst), `token = {"access_token":"x"}`) {
		t.Fatal("OAuth token not copied")
	}
	if _, err := ImportRcloneRemotes(src, dst, []string{"gdrive"}); err == nil {
		t.Fatal("import over an existing remote accepted")
	}
	list, _ := ReadRcloneRemotes(dst)
	for _, r := range list {
		if r.Name == "gdrive" && (r.Options["token"] != "" || len(r.SecretsSet) != 1) {
			t.Fatalf("drive token listed: %+v", r)
		}
	}
}

// Without known_hosts_file rclone sends the password to any server.
func TestSFTPRemotesCheckTheHostKey(t *testing.T) {
	dir := t.TempDir()
	path, src := filepath.Join(dir, "rclone.conf"), filepath.Join(dir, "root.conf")
	if err := saveManagedRemote(path, domain.CloudRemote{Name: "box", Provider: "sftp", Options: map[string]string{"host": "sftp.example", "user": "u"}}, map[string]string{"pass": "hunter22"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("[old]\ntype = sftp\nhost = h\n\n[own]\ntype = sftp\nhost = h\nknown_hosts_file = /root/.ssh/known_hosts\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportRcloneRemotes(src, path, []string{"old", "own"}); err != nil {
		t.Fatal(err)
	}
	conf, err := readRcloneConf(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"box": sftpKnownHosts, "old": sftpKnownHosts, "own": "/root/.ssh/known_hosts"} {
		if got := conf.find(name).get("known_hosts_file"); got != want {
			t.Errorf("%s: known_hosts_file = %q, want %q", name, got, want)
		}
	}
}
