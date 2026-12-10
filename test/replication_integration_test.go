//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"diskyard/internal/repl"
	"diskyard/internal/system"
)

// Replication's SSH against a real sshd on 127.0.0.1, as a run makes it:
// diskyard's own key made by ssh-keygen, the set-up steps the page shows
// run as root (the account, the restricted key), an unknown host key
// refused, a trusted one accepted, every word of the far command arriving
// as one argument however hostile, and a changed host key refused. zfs and
// btrfs are stand-ins on the far side's PATH that write down the argv they
// were given; real sends are test/snapshot-trial.sh's.

const (
	farUser = "dyfar"
	farPort = 2222
	farArgv = "/tmp/diskyard-far-argv"
	pwned   = "/tmp/diskyard-pwned"
)

// standIn writes /usr/local/sbin/NAME: it records its argv, NUL after
// each word, and answers "version" as the real tool would.
func standIn(t *testing.T, name string) {
	t.Helper()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = version ]; then echo " + name + "-0.0-standin; exit 0; fi\n" +
		"for a in \"$@\"; do printf '%s\\0' \"$a\"; done > " + farArgv + "\n"
	must(t, os.MkdirAll("/usr/local/sbin", 0o755))
	must(t, os.WriteFile("/usr/local/sbin/"+name, []byte(script), 0o755))
	t.Cleanup(func() { _ = os.Remove("/usr/local/sbin/" + name) })
}

// sshd starts sshd on 127.0.0.1:farPort with hostKey and its own
// configuration; the returned func stops it.
func sshd(t *testing.T, dir, hostKey string) func() {
	t.Helper()
	bin := ""
	for _, p := range []string{"/usr/sbin/sshd", "/usr/bin/sshd"} {
		if _, err := os.Stat(p); err == nil {
			bin = p
			break
		}
	}
	if bin == "" {
		t.Fatal("sshd is not installed")
	}
	must(t, os.MkdirAll("/run/sshd", 0o755))
	cfg := filepath.Join(dir, "sshd_config")
	must(t, os.WriteFile(cfg, []byte(strings.Join([]string{
		"Port " + strconv.Itoa(farPort),
		"ListenAddress 127.0.0.1",
		"HostKey " + hostKey,
		"PidFile " + filepath.Join(dir, "sshd.pid"),
		"UsePAM no",
		"PasswordAuthentication no",
		"KbdInteractiveAuthentication no",
		"PermitRootLogin no",
		"AuthenticationMethods publickey",
		"StrictModes yes",
		"LogLevel VERBOSE",
		"",
	}, "\n")), 0o600))
	cmd := exec.Command(bin, "-D", "-e", "-f", cfg)
	var log strings.Builder
	cmd.Stderr = &log
	must(t, cmd.Start())
	// Wait until it answers.
	for i := 0; ; i++ {
		out, _ := exec.Command("ssh-keyscan", "-T", "2", "-p", strconv.Itoa(farPort), "127.0.0.1").Output()
		if len(out) > 0 {
			break
		}
		if i == 50 {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("sshd did not answer: %s", log.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	return func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("sshd said:\n%s", log.String())
		}
	}
}

func hostKey(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", p).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	return p
}

func farArgs(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(farArgv)
	must(t, err)
	return strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
}

func TestReplicationSSH(t *testing.T) {
	if os.Getenv("DISKYARD_INTEGRATION_ACCOUNTS") != "1" {
		t.Skip("creates a real account and runs sshd; set DISKYARD_INTEGRATION_ACCOUNTS=1 on a disposable machine")
	}
	rootSSH, rootErr := os.Stat("/root/.ssh")
	dir := t.TempDir()
	keys := repl.Keys{Dir: filepath.Join(dir, "secrets")}
	x := repl.HostExec{Keys: keys}

	// diskyard's own key, by ssh-keygen, 0600 in its own directory.
	pub, made, err := repl.EnsureKey(ctx, x, keys)
	if err != nil || !made || !strings.HasPrefix(pub, "ssh-ed25519 ") {
		t.Fatalf("EnsureKey = %q, %v, %v", pub, made, err)
	}
	if fi, err := os.Stat(keys.Private()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("private key: %v, %v", fi, err)
	}

	standIn(t, "zfs")
	standIn(t, "btrfs")

	// The set-up steps the page shows, run as root as a person would.
	target := system.ReplicationTarget{Host: "127.0.0.1", Port: farPort, User: farUser, Dataset: "tank/copies/media"}
	_ = exec.Command("userdel", "-r", farUser).Run()
	t.Cleanup(func() { _ = exec.Command("userdel", "-r", farUser).Run() })
	for _, s := range repl.Setup(target, "zfs", pub, false) {
		cmd := exec.Command("/bin/sh", "-c", s.Command)
		cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("set-up step %q: %v: %s", s.Command, err, out)
		}
	}
	home, err := exec.Command("sh", "-c", "getent passwd "+farUser+" | cut -d: -f6").Output()
	must(t, err)
	ak, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(home)), ".ssh/authorized_keys"))
	if err != nil || !strings.HasPrefix(string(ak), "restrict "+pub) {
		t.Fatalf("authorized_keys = %q, %v", ak, err)
	}
	// The stand-in zfs was asked to allow exactly the receiving set.
	if got := farArgs(t); !slices.Equal(got, []string{"allow", "-u", farUser, "create,mount,receive", "tank/copies"}) {
		t.Fatalf("zfs allow argv = %q", got)
	}

	stop := sshd(t, dir, hostKey(t, dir, "host_a"))

	// Not trusted yet: refused, and nothing is added to known_hosts.
	out, err := x.Output(ctx, repl.SSHTest(target, keys), time.Minute)
	if err != nil || out.Code != 255 {
		t.Fatalf("unknown host: %+v, %v", out, err)
	}
	if msg := repl.SSHFailure(target, out.Stderr, false); !strings.Contains(msg, "is not trusted yet") {
		t.Fatalf("unknown host says %q (stderr %q)", msg, out.Stderr)
	}
	if k, _ := repl.Trusted(keys, target.Host, farPort); len(k) != 0 {
		t.Fatalf("an unknown host key was added: %v", k)
	}

	// Trusted: the key ssh-keyscan found, then a connection works.
	found, err := repl.Scan(ctx, x, target.Host, farPort)
	if err != nil || len(found) == 0 {
		t.Fatalf("Scan = %v, %v", found, err)
	}
	must(t, repl.Trust(keys, target.Host, farPort, found[0]))
	out, err = x.Output(ctx, repl.SSHTest(target, keys), time.Minute)
	if err != nil || out.Code != 0 || !strings.Contains(out.Stdout, "zfs-0.0-standin") {
		t.Fatalf("trusted host: %+v, %v", out, err)
	}

	// Hostile names reach the far side as one word each, and nothing in
	// them runs.
	_ = os.Remove(pwned)
	hostile := []string{
		`/srv/it's a "copy" $(touch ` + pwned + `) ` + "`touch " + pwned + "`" + ` ;touch ` + pwned + ` & | > \ * ~ #x`,
		"/srv/-rf --help",
		"/srv/'''",
	}
	for _, p := range hostile {
		bt := target
		bt.Dataset, bt.Path = "", p
		_ = os.Remove(farArgv)
		out, err := x.Output(ctx, repl.Far(bt, keys, repl.FarBtrfsShow(p)), time.Minute)
		if err != nil || out.Code != 0 {
			t.Fatalf("btrfs subvolume show %q: %+v, %v", p, out, err)
		}
		if got := farArgs(t); !slices.Equal(got, []string{"subvolume", "show", p}) {
			t.Fatalf("far argv for %q = %q", p, got)
		}
	}
	for _, ds := range []string{"tank/copies/media: x", "tank/copies/me dia:-x"} {
		_ = os.Remove(farArgv)
		out, err := x.Output(ctx, repl.Far(target, keys, repl.FarZFSProbe(ds)), time.Minute)
		if err != nil || out.Code != 0 {
			t.Fatalf("zfs list %q: %+v, %v", ds, out, err)
		}
		if got := farArgs(t); got[len(got)-1] != ds {
			t.Fatalf("far argv for %q = %q", ds, got)
		}
	}
	if _, err := os.Stat(pwned); err == nil {
		t.Fatal("a hostile name ran a command on the far side")
	}

	// The same server with another host key: refused as changed, and the
	// trusted key is kept as it was.
	stop()
	stop = sshd(t, dir, hostKey(t, dir, "host_b"))
	defer stop()
	before, _ := os.ReadFile(keys.KnownHosts())
	out, err = x.Output(ctx, repl.SSHTest(target, keys), time.Minute)
	if err != nil || out.Code != 255 {
		t.Fatalf("changed host key: %+v, %v", out, err)
	}
	if msg := repl.SSHFailure(target, out.Stderr, true); !strings.Contains(msg, "has changed since it was trusted") {
		t.Fatalf("changed host key says %q (stderr %q)", msg, out.Stderr)
	}
	if after, _ := os.ReadFile(keys.KnownHosts()); string(after) != string(before) {
		t.Fatalf("known_hosts changed:\n%s\n->\n%s", before, after)
	}

	// Root's own ~/.ssh was neither made nor changed.
	nowSSH, nowErr := os.Stat("/root/.ssh")
	if (rootErr == nil) != (nowErr == nil) || rootErr == nil && !nowSSH.ModTime().Equal(rootSSH.ModTime()) {
		t.Fatal("root's ~/.ssh was touched")
	}
}
