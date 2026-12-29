package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestToolOutputHidesTheWholeLogin(t *testing.T) {
	for _, repo := range []string{"rest:https://bob:fir@SECOND@h.example/r", "rest:https://bob:fir/SECOND@h.example/r"} {
		sess, err := newToolSession("restic", repo, domain.RepoCredentials{Password: "repo-pw"})
		if err != nil {
			t.Fatal(err)
		}
		if got := sess.mask("Fatal: open " + repo + ": refused"); got != "Fatal: open rest:https://***@h.example/r: refused" {
			t.Errorf("%q", got)
		}
		sess.close()
	}
}

// Storage credentials reach restic only as its environment, and only those
// the repository's backend takes.
func TestToolSessionS3(t *testing.T) {
	sess, err := newToolSession("restic", "s3:http://minio:9000/bucket", domain.RepoCredentials{
		Password: "repo-pw",
		Env:      map[string]string{"AWS_ACCESS_KEY_ID": "minio-id", "AWS_SECRET_ACCESS_KEY": "minio-secret-key"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.close()
	env := envMap(sess.env)
	if env["RESTIC_PASSWORD"] != "repo-pw" || env["AWS_ACCESS_KEY_ID"] != "minio-id" || env["AWS_SECRET_ACCESS_KEY"] != "minio-secret-key" || env["RESTIC_REPOSITORY"] != "s3:http://minio:9000/bucket" {
		t.Fatalf("env = %v", sess.env)
	}
	if len(sess.args) != 0 {
		t.Fatalf("args = %v, want none", sess.args)
	}
	if got := sess.mask("Fatal: auth minio-secret-key failed for repo-pw"); strings.Contains(got, "minio-secret-key") || strings.Contains(got, "repo-pw") {
		t.Fatalf("mask left a secret: %q", got)
	}

	// A variable the backend does not take is refused, not passed through.
	for _, bad := range []map[string]string{{"LD_PRELOAD": "/tmp/x.so"}, {"B2_ACCOUNT_KEY": "k"}, {"AWS_ACCESS_KEY_ID": "a\nb"}} {
		if _, err := newToolSession("restic", "s3:http://minio:9000/bucket", domain.RepoCredentials{Env: bad}); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
}

func TestToolSessionSSHKeyPinsHostKeys(t *testing.T) {
	creds := domain.RepoCredentials{Password: "pw", Env: map[string]string{
		domain.SSHKeyCredential:        "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----",
		domain.SSHKnownHostsCredential: "[sftp.example]:2222 ssh-ed25519 AAAA",
	}}
	sess, err := newToolSession("restic", "sftp://backup@sftp.example:2222//data/repo", creds)
	if err != nil {
		t.Fatal(err)
	}
	dir := sess.dir
	if len(sess.args) != 2 || sess.args[0] != "-o" || !strings.HasPrefix(sess.args[1], "sftp.command=ssh -i ") {
		t.Fatalf("args = %v", sess.args)
	}
	cmd := sess.args[1]
	for _, want := range []string{"StrictHostKeyChecking=yes", "BatchMode=yes", "GlobalKnownHostsFile=/dev/null", "-p 2222", "backup@sftp.example -s sftp"} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("sftp.command %q lacks %q", cmd, want)
		}
	}
	key, err := os.ReadFile(filepath.Join(dir, "id"))
	if err != nil || !strings.HasSuffix(string(key), "-----END OPENSSH PRIVATE KEY-----\n") {
		t.Fatalf("key file = %q err=%v", key, err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "id")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %v", fi.Mode().Perm())
	}
	sess.close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("key dir left behind: %v", err)
	}

	borg, err := newToolSession("borg", "ssh://borg@host.example/./repo", creds)
	if err != nil {
		t.Fatal(err)
	}
	defer borg.close()
	if rsh := envMap(borg.env)["BORG_RSH"]; !strings.HasPrefix(rsh, "ssh -i ") || !strings.Contains(rsh, "StrictHostKeyChecking=yes") {
		t.Fatalf("BORG_RSH = %q", rsh)
	}
	if envMap(borg.env)["BORG_PASSPHRASE"] != "pw" {
		t.Fatal("borg passphrase not set")
	}
}

func TestToolSessionGCSKeyAndRclone(t *testing.T) {
	sess, err := newToolSession("restic", "gs:bucket:/repo", domain.RepoCredentials{Env: map[string]string{
		"GOOGLE_PROJECT_ID": "p", domain.GCSKeyCredential: `{"type":"service_account"}`,
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.close()
	env := envMap(sess.env)
	if _, raw := env[domain.GCSKeyCredential]; raw {
		t.Fatal("the JSON key itself is in the environment")
	}
	data, err := os.ReadFile(env["GOOGLE_APPLICATION_CREDENTIALS"])
	if err != nil || !strings.Contains(string(data), "service_account") {
		t.Fatalf("GCS key file = %q err=%v", data, err)
	}

	rc, err := newToolSession("restic", "rclone:b2offsite:bucket/repo", domain.RepoCredentials{Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if envMap(rc.env)["RCLONE_CONFIG"] != RcloneConfigPath {
		t.Fatalf("rclone repo env = %v", rc.env)
	}
}

func TestPBSWatchFingerprintIsValidated(t *testing.T) {
	ok := strings.TrimSuffix(strings.Repeat("ab:", 32), ":")
	if _, err := newToolSession("pbs", "backup@pbs!diskyard@pbs.example:store", domain.RepoCredentials{Env: map[string]string{"PBS_FINGERPRINT": ok}}); err != nil {
		t.Fatalf("valid fingerprint refused: %v", err)
	}
	if _, err := newToolSession("pbs", "backup@pbs!diskyard@pbs.example:store", domain.RepoCredentials{Env: map[string]string{"PBS_FINGERPRINT": "ab:cd"}}); err == nil {
		t.Fatal("short fingerprint accepted")
	}
}

// A restic command run by the host gets only Diskyard's environment, never
// the server's own (which could hold other credentials).
func TestResticGetsOnlySessionEnvironment(t *testing.T) {
	dir := t.TempDir()
	saved := toolDirs
	toolDirs = []string{dir}
	t.Cleanup(func() { toolDirs = saved })
	out := filepath.Join(dir, "env.txt")
	script := "#!/bin/sh\nenv > " + out + "\necho '[]'\n"
	if err := os.WriteFile(filepath.Join(dir, "restic"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SECRET_ACCESS_KEY", "from-the-server-env")
	if _, err := NewLinux().ListBackupSnapshots(context.Background(), "s3:http://minio:9000/b", domain.RepoCredentials{Password: "pw", Env: map[string]string{"AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "stored"}}, ""); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out)
	env := string(data)
	if !strings.Contains(env, "AWS_SECRET_ACCESS_KEY=stored") || strings.Contains(env, "from-the-server-env") || !strings.Contains(env, "RESTIC_PASSWORD=pw") {
		t.Fatalf("restic env:\n%s", env)
	}
}
