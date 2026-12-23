//go:build realtools

package driver

// Uses one repository in turn with restic and with Rustic over SFTP
// (OpenSSH), a REST server (TLS and a login), Azure (Azurite), Google Cloud
// Storage (fake-gcs-server) and Swift (Swift all in one), and then all of
// it once more with Rustic alone, in a container that has no restic. The
// servers are throwaway ones on a private Docker network, under the names
// of the real ones, with certificates of a throwaway CA. See
// test/rustic_compare_realtools.sh.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
)

const certDir = "/certs" // ca.pem and, for each server's name, <name>.pem and .key

// Azurite's well-known development key.
const azuriteKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="

var tokenServer sync.Once

// serveTokens is oauth2.googleapis.com.
func serveTokens(t *testing.T) {
	tokenServer.Do(func() {
		cert, err := tls.LoadX509KeyPair(certDir+"/oauth2.googleapis.com.pem", certDir+"/oauth2.googleapis.com.key")
		mustOK(t, err)
		l, err := tls.Listen("tcp", "127.0.0.1:443", &tls.Config{Certificates: []tls.Certificate{cert}})
		mustOK(t, err)
		go func() {
			_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"access_token":"given","token_type":"Bearer","expires_in":3600}`)
			}))
		}()
	})
}

func waitForServer(t *testing.T, addr string) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			c.Close()
			return
		}
	}
	t.Fatalf("nothing answers at %s", addr)
}

func startServer(t *testing.T, addr, name string, args ...string) {
	t.Helper()
	srv := exec.Command(name, args...)
	var out bytes.Buffer
	srv.Stdout, srv.Stderr = &out, &out
	mustOK(t, srv.Start())
	t.Cleanup(func() {
		_ = srv.Process.Kill()
		_ = srv.Wait()
		if t.Failed() {
			t.Logf("%s said:\n%s", name, tailOf(out.String()))
		}
	})
	waitForServer(t, addr)
}

func tailOf(s string) string { return s[max(0, len(s)-4000):] }

// sshServer is an sshd that has three kinds of host key and lets bk do
// SFTP and nothing else.
type sshServer struct {
	port string
	key  string            // bk's private key
	host map[string]string // a known_hosts line by kind of key
}

// openDir is a temporary folder bk can get to.
func openDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/srv", "bk-")
	mustOK(t, err)
	mustOK(t, os.Chmod(dir, 0o755))
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func serveSSH(t *testing.T, dir string) sshServer {
	t.Helper()
	conf := openDir(t)
	mustOK(t, os.MkdirAll("/run/sshd", 0o755))
	if exec.Command("id", "bk").Run() != nil {
		runCmd(t, nil, "useradd", "-M", "-d", dir, "-s", "/usr/sbin/nologin", "-p", "*", "bk")
	}
	runCmd(t, nil, "usermod", "-d", dir, "bk")
	runCmd(t, nil, "chown", "bk", dir)
	addr := freePort(t)
	_, port, _ := net.SplitHostPort(addr)
	s := sshServer{port: port, host: map[string]string{}}
	text := "ListenAddress 127.0.0.1\nPort " + port + "\nPidFile none\nStrictModes no\nPasswordAuthentication no\nUsePAM no\nSubsystem sftp internal-sftp\nForceCommand internal-sftp\nAuthorizedKeysFile " + conf + "/authorized\n"
	for _, kind := range []string{"ed25519", "ecdsa", "rsa"} {
		f := filepath.Join(conf, "host_"+kind)
		runCmd(t, nil, "ssh-keygen", "-q", "-t", kind, "-N", "", "-f", f)
		text += "HostKey " + f + "\n"
		pub, err := os.ReadFile(f + ".pub")
		mustOK(t, err)
		s.host[kind] = "[sftp.example]:" + port + " " + string(pub)
	}
	runCmd(t, nil, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", filepath.Join(conf, "id"))
	runCmd(t, nil, "cp", filepath.Join(conf, "id.pub"), filepath.Join(conf, "authorized"))
	mustOK(t, os.Chmod(filepath.Join(conf, "authorized"), 0o644))
	key, err := os.ReadFile(filepath.Join(conf, "id"))
	mustOK(t, err)
	s.key = string(key)
	mustOK(t, os.WriteFile(filepath.Join(conf, "sshd_config"), []byte(text), 0o600))
	startServer(t, addr, "/usr/sbin/sshd", "-D", "-e", "-f", filepath.Join(conf, "sshd_config"))
	return s
}

func (s sshServer) creds(pw, knownHosts string) domain.RepoCredentials {
	return domain.RepoCredentials{Password: pw, Env: map[string]string{domain.SSHKeyCredential: s.key, domain.SSHKnownHostsCredential: knownHosts}}
}

func serveREST(t *testing.T, dir, cert, user, pw string) string {
	t.Helper()
	sum := sha1.Sum([]byte(pw))
	pass := filepath.Join(t.TempDir(), "htpasswd")
	mustOK(t, os.WriteFile(pass, []byte(user+":{SHA}"+base64.StdEncoding.EncodeToString(sum[:])+"\n"), 0o600))
	addr := freePort(t)
	startServer(t, addr, "rest-server", "--path", dir, "--listen", addr, "--htpasswd-file", pass, "--tls", "--tls-cert", cert+".pem", "--tls-key", cert+".key")
	_, port, _ := net.SplitHostPort(addr)
	return "rest:https://rest.example:" + port + "/"
}

// remotePlaces are a repository at each of the servers, name last. bad is
// the credential to spoil for a login that must fail.
type remotePlace struct {
	realRepo
	bad string
}

func remotePlaces(t *testing.T, name string) []remotePlace {
	t.Helper()
	pw := "pw-" + hex.EncodeToString(randomBytes(t, 12))
	ssh := serveSSH(t, openDir(t))
	restPW := "p@/:?#" + hex.EncodeToString(randomBytes(t, 8))
	rest := serveREST(t, t.TempDir(), certDir+"/rest.example", "nas", restPW)
	serveTokens(t)
	gcs, err := rsa.GenerateKey(rand.Reader, 2048)
	mustOK(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(gcs)
	mustOK(t, err)
	account, _ := json.Marshal(map[string]string{"type": "service_account", "project_id": "nas", "private_key_id": "1", "client_id": "1",
		"client_email": "nas@example.iam.gserviceaccount.com", "token_uri": "https://oauth2.googleapis.com/token",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	for _, a := range []string{"nasbackups.blob.core.windows.net:443", "storage.googleapis.com:443", "swift.example:8080"} {
		waitForServer(t, a)
	}
	at := func(what, repo, bad string, env map[string]string) remotePlace {
		return remotePlace{realRepo{what, repo, domain.RepoCredentials{Password: pw, Env: env}}, bad}
	}
	home := ssh.creds(pw, ssh.host["ed25519"]).Env
	return []remotePlace{
		at("sftp", "sftp://bk@sftp.example:"+ssh.port+"/"+name, "", home),
		at("rest", rest+name+"/", "RESTIC_REST_PASSWORD", map[string]string{"RESTIC_REST_USERNAME": "nas", "RESTIC_REST_PASSWORD": restPW}),
		at("azure", "azure:nasrepos:/"+name, "AZURE_ACCOUNT_KEY", map[string]string{"AZURE_ACCOUNT_NAME": "nasbackups", "AZURE_ACCOUNT_KEY": azuriteKey}),
		at("gcs", "gs:nasrepos:/"+name, "", map[string]string{"GOOGLE_PROJECT_ID": "nas", domain.GCSKeyCredential: string(account)}),
		at("gcs-token", "gs:nasrepos:/"+name+"-token", "", map[string]string{"GOOGLE_PROJECT_ID": "nas", "GOOGLE_ACCESS_TOKEN": "given-token"}),
		at("swift", "swift:nasrepos:/"+name, "OS_PASSWORD", map[string]string{"OS_AUTH_URL": "http://swift.example:8080/auth/v1.0", "OS_USERNAME": "test:tester", "OS_PASSWORD": "testing"}),
	}
}

// swapTool puts another build of a program in its place for one test.
func swapTool(t *testing.T, at, with string) {
	t.Helper()
	keep := filepath.Join(t.TempDir(), "kept")
	runCmd(t, nil, "cp", at, keep)
	runCmd(t, nil, "cp", "--remove-destination", with, at)
	t.Cleanup(func() { _ = exec.Command("cp", "--remove-destination", keep, at).Run() })
	t.Log(strings.SplitN(runCmd(t, nil, at, "version"), "\n", 2)[0])
}

func needsRemotes(t *testing.T) {
	t.Helper()
	if os.Getenv("DISKYARD_RUSTIC_REMOTES") == "" {
		t.Skip("DISKYARD_RUSTIC_REMOTES is not set")
	}
}

func resticCmd(t *testing.T, rr realRepo, args ...string) *exec.Cmd {
	t.Helper()
	r := openEngine(t, "restic", rr).(*resticRepo)
	cmd := exec.Command(r.bin, r.args(args...)...)
	cmd.Env = r.sess.env
	return cmd
}

// secretsIn names the credentials that show in text.
func secretsIn(rr realRepo, text string) (found []string) {
	for k, v := range rr.creds.Env {
		if k == "OS_PASSWORD" { // "testing", an ordinary word
			continue
		}
		if len(v) > 5 && !slices.Contains([]string{"RESTIC_REST_USERNAME", "AZURE_ACCOUNT_NAME", "OS_USERNAME", "OS_AUTH_URL", "GOOGLE_PROJECT_ID", domain.SSHKnownHostsCredential}, k) && strings.Contains(text, v) {
			found = append(found, k)
		}
	}
	if strings.Contains(text, rr.creds.Password) {
		found = append(found, "password")
	}
	return found
}

// remoteBackup runs a backup job through the host.
func remoteBackup(t *testing.T, rr realRepo, engine, data string, checked bool) (domain.BackupResult, string) {
	t.Helper()
	var log bytes.Buffer
	res, err := NewLinux().RunBackup(context.Background(), domain.BackupRequest{JobID: "j1", Engine: engine, Repo: rr.repo, Creds: rr.creds,
		Paths: []string{data}, Exclude: []string{"?*.skip", ".."}, KeepDaily: 1, PruneChecked: checked}, &log)
	if err != nil {
		t.Fatalf("%s backup: %v\n%s", engine, err, log.String())
	}
	if s := secretsIn(rr, log.String()+res.Summary); len(s) > 0 {
		t.Fatalf("%v in the log:\n%s", s, log.String())
	}
	return res, log.String()
}

// belowSource is what a restore made under data's own path, without the
// folder itself, which Rustic stores without its owner and mode.
func sameAsSource(t *testing.T, r engineRepo, data, engine string) {
	t.Helper()
	got, err := restoreTree(t, r, latestSnapshot, data, false)
	if err != nil {
		t.Fatalf("restore with %s: %v", engine, err)
	}
	want := fileTree{}
	for k, v := range readTree(t, data) {
		if k != "." && !strings.HasSuffix(k, ".skip") {
			want[strings.TrimPrefix(filepath.Join(data, k), "/")] = v
		}
	}
	delete(got, strings.TrimPrefix(data, "/"))
	if d := diffTrees(want, got); len(d) > 0 || len(got) == 0 {
		t.Errorf("restore with %s differs from the source (restic = source, rustic = restored):\n%s", engine, strings.Join(d, "\n"))
	}
}

func TestRealRemotesRusticAndRestic(t *testing.T) {
	needsRemotes(t)
	ctx := context.Background()
	for _, p := range remotePlaces(t, "both") {
		t.Run(p.name, func(t *testing.T) {
			rr := p.realRepo
			if p.name == "azure" {
				swapTool(t, "/usr/bin/restic", os.Getenv("DISKYARD_UPSTREAM_RESTIC"))
			}
			data := filepath.Join(t.TempDir(), "data")
			makeData(t, data)
			writeData(t, filepath.Join(data, "left.skip"), []byte("x"), 0o600)
			if out, err := resticCmd(t, rr, "init").CombinedOutput(); err != nil {
				t.Fatalf("restic init: %v\n%s", err, out)
			}
			remoteBackup(t, rr, "restic", data, false)
			writeData(t, filepath.Join(data, "docs", "a.txt"), []byte("changed\n"), 0o600)
			res, log := remoteBackup(t, rr, "rustic", data, false)
			if !res.Pruned || !res.PruneChecked || !strings.Contains(log, "Checking the repository with restic") {
				t.Fatalf("%+v\n%s", res, log)
			}
			writeData(t, filepath.Join(data, "big", "more.bin"), randomBytes(t, 20<<20), 0o644)
			if res, log = remoteBackup(t, rr, "rustic", data, true); !res.Pruned || strings.Contains(log, "Checking the repository") {
				t.Fatalf("%+v\n%s", res, log)
			}
			writeData(t, filepath.Join(data, "docs", "b.txt"), []byte("more\n"), 0o600)
			remoteBackup(t, rr, "restic", data, false)

			var lists [2]string
			var trees [2][]snapshotEntry
			for i, engine := range []string{"restic", "rustic"} {
				r := openEngine(t, engine, rr)
				var out bytes.Buffer
				if err := r.Check(ctx, "100%", &out); err != nil {
					t.Errorf("%s check: %v\n%s", engine, err, out.String())
				}
				sameAsSource(t, r, data, engine)
				snaps, err := r.Snapshots(ctx)
				mustOK(t, err)
				lists[i] = fmt.Sprintf("%+v", snaps)
				if len(snaps) != 1 {
					t.Errorf("%s sees %d snapshots", engine, len(snaps))
				}
				trees[i] = collectEntries(t, func(f func(snapshotEntry) bool) error { return r.Walk(ctx, latestSnapshot, f) })
				watched, err := NewLinux().WatchExternalBackup(ctx, "restic", rr.repo, rr.creds, "", engine)
				if err != nil || !strings.Contains(watched, snaps[0].ID) {
					t.Errorf("watch with %s: %s, %v", engine, watched, err)
				}
			}
			if lists[0] != lists[1] || fmt.Sprintf("%+v", trees[0]) != fmt.Sprintf("%+v", trees[1]) {
				t.Errorf("listings differ:\n%s\n%s", lists[0], lists[1])
			}
			size, err := NewLinux().MeasureRepository(ctx, rr.repo, rr.creds, "rustic")
			if err != nil || size.CurrentBytes < 20<<20 {
				t.Errorf("measured %s, %v", size, err)
			}
			t.Logf("measured %s by %s", size, size.Method)

			// restic's lock is seen while it runs, and waited for.
			rust := openEngine(t, "rustic", rr).(*rusticRepo)
			if locks, err := rust.listLocks(ctx); err != nil || len(locks) != 0 {
				t.Fatalf("locks before: %v, %v", locks, err)
			}
			hold := resticCmd(t, rr, "backup", "--stdin", "--tag", "held")
			in, err := hold.StdinPipe()
			mustOK(t, err)
			mustOK(t, hold.Start())
			var held []repoLock
			for deadline := time.Now().Add(30 * time.Second); len(held) == 0 && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
				held, err = rust.listLocks(ctx)
				mustOK(t, err)
			}
			if len(held) != 1 {
				t.Errorf("restic holds a lock, listed: %v", held)
			} else {
				t.Logf("lock %.8s, written %s", held[0].name, held[0].at)
			}
			_, err = io.WriteString(in, "held\n")
			mustOK(t, err)
			short, cancel := context.WithTimeout(ctx, 3*time.Second)
			if err := rust.ReadyToWrite(short, io.Discard); err == nil {
				t.Error("Rustic would write while restic does")
			}
			cancel()
			mustOK(t, in.Close())
			mustOK(t, hold.Wait())
			if locks, err := rust.listLocks(ctx); err != nil || len(locks) != 0 {
				t.Errorf("locks after: %v, %v", locks, err)
			}

			if p.bad != "" {
				bad := rr
				bad.creds.Env = map[string]string{}
				for k, v := range rr.creds.Env {
					bad.creds.Env[k] = v
				}
				bad.creds.Env[p.bad] = base64.StdEncoding.EncodeToString([]byte("wrong-" + hex.EncodeToString(randomBytes(t, 8))))
				rb := openEngine(t, "rustic", bad).(*rusticRepo)
				_, err := rb.Snapshots(ctx)
				_, lockErr := rb.listLocks(ctx)
				if err == nil || lockErr == nil || len(secretsIn(bad, err.Error()+lockErr.Error())) > 0 {
					t.Errorf("a wrong login: %v; locks: %v", err, lockErr)
				}
				t.Logf("a wrong login: %v; locks: %v", err, lockErr)
			}
			// A place without a repository is refused and stays so.
			none := rr
			none.repo = strings.TrimSuffix(rr.repo, "/") + "-none"
			var out bytes.Buffer
			if _, err := NewLinux().RunBackup(ctx, domain.BackupRequest{JobID: "j1", Engine: "rustic", Repo: none.repo, Creds: none.creds, Paths: []string{data}}, &out); err == nil {
				t.Errorf("a backup into nothing succeeded:\n%s", out.String())
			} else {
				t.Logf("no repository: %v", err)
			}
		})
	}
}

// The server's host key: the known one is taken whatever its kind, an
// unknown or changed one ends the run before the key or a file is sent.
func TestRealRemotesSFTPHostKeys(t *testing.T) {
	needsRemotes(t)
	ctx := context.Background()
	srv := serveSSH(t, openDir(t))
	const pw = "pw-of-the-host-key-test"
	repo := "sftp://bk@sftp.example:" + srv.port + "/nas"
	good := realRepo{"sftp", repo, srv.creds(pw, srv.host["ed25519"])}
	if out, err := resticCmd(t, good, "init").CombinedOutput(); err != nil {
		t.Fatalf("restic init: %v\n%s", err, out)
	}
	other := filepath.Join(t.TempDir(), "other")
	runCmd(t, nil, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", other)
	pub, err := os.ReadFile(other + ".pub")
	mustOK(t, err)
	hashed := filepath.Join(t.TempDir(), "hashed")
	mustOK(t, os.WriteFile(hashed, []byte(srv.host["ed25519"]), 0o600))
	runCmd(t, nil, "ssh-keygen", "-H", "-f", hashed)
	hash, err := os.ReadFile(hashed)
	mustOK(t, err)
	cases := []struct {
		name, hosts string
		ok          bool
	}{
		{"ed25519", srv.host["ed25519"], true},
		{"ecdsa", srv.host["ecdsa"], true},
		{"rsa", srv.host["rsa"], true},
		{"hashed", string(hash), true},
		{"unknown", "", false},
		{"another host's", strings.Replace(srv.host["ed25519"], "sftp.example", "other.example", 1), false},
		{"another port's", strings.Replace(srv.host["ed25519"], "["+"sftp.example"+"]:"+srv.port, "sftp.example", 1), false},
		{"changed", "[sftp.example]:" + srv.port + " " + string(pub), false},
	}
	run := func(t *testing.T) {
		for _, c := range cases {
			rr := realRepo{"sftp", repo, srv.creds(pw, c.hosts)}
			var errs [2]error
			for i, engine := range []string{"restic", "rustic"} {
				_, errs[i] = openEngine(t, engine, rr).Snapshots(ctx)
				// ssh takes a key known for the host without a port.
				if ok := c.ok || engine == "restic" && c.name == "another port's"; (errs[i] == nil) != ok {
					t.Errorf("%s with %s host key: %v", engine, c.name, errs[i])
				}
			}
			_, lockErr := openEngine(t, "rustic", rr).(*rusticRepo).listLocks(ctx)
			if (lockErr == nil) != c.ok {
				t.Errorf("listing the locks with %s host key: %v", c.name, lockErr)
			}
			if !c.ok && errs[1] != nil && !strings.Contains(errs[1].Error(), "knownhosts: key") {
				t.Errorf("%s host key: the reason is not told: %v", c.name, errs[1])
			}
			if !c.ok {
				t.Logf("%s host key: %v; locks: %v", c.name, errs[1], lockErr)
			}
		}
	}
	t.Run("rclone", run)
	old := os.Getenv("DISKYARD_OLD_RCLONE")
	if old == "" {
		return
	}
	// Debian's own rclone.
	t.Run("Debian's rclone", func(t *testing.T) {
		swapTool(t, "/usr/bin/rclone", old)
		// It may ask for a kind of host key that is not the known one; it
		// must then refuse, which only the server's first choice escapes.
		for _, c := range cases {
			_, err := openEngine(t, "rustic", realRepo{"sftp", repo, srv.creds(pw, c.hosts)}).Snapshots(ctx)
			if !c.ok && err == nil {
				t.Errorf("%s host key was taken", c.name)
			}
			t.Logf("%s host key: %v", c.name, err)
		}
		all := realRepo{"sftp", repo, srv.creds(pw, srv.host["ed25519"]+srv.host["ecdsa"]+srv.host["rsa"])}
		data := filepath.Join(t.TempDir(), "data")
		makeData(t, data)
		remoteBackup(t, all, "rustic", data, false)
		sameAsSource(t, openEngine(t, "restic", all), data, "restic")
	})
}

func TestRealRemotesRESTTLS(t *testing.T) {
	needsRemotes(t)
	dir := t.TempDir()
	cert := filepath.Join(t.TempDir(), "self")
	runCmd(t, nil, "openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2", "-subj", "/CN=rest.example", "-addext", "subjectAltName=DNS:rest.example", "-keyout", cert+".key", "-out", cert+".pem")
	repo := serveREST(t, dir, cert, "nas", "pw-of-rest-server") + "nas/"
	rr := realRepo{"rest", repo, domain.RepoCredentials{Password: "pw-of-repo", Env: map[string]string{"RESTIC_REST_USERNAME": "nas", "RESTIC_REST_PASSWORD": "pw-of-rest-server"}}}
	r := openEngine(t, "rustic", rr).(*rusticRepo)
	_, err := r.Snapshots(context.Background())
	_, lockErr := r.listLocks(context.Background())
	if err == nil || lockErr == nil || len(secretsIn(rr, err.Error()+lockErr.Error())) > 0 {
		t.Fatalf("a certificate nobody vouches for: %v; locks: %v", err, lockErr)
	}
	t.Logf("%v; locks: %v", err, lockErr)
}

// What a check by Rustic finds, and what only restic's finds, in copies of
// one repository with one thing wrong each.
func TestRealRusticCheckFinds(t *testing.T) {
	if os.Getenv("DISKYARD_RUSTIC_REALTOOLS") == "" {
		t.Skip("DISKYARD_RUSTIC_REALTOOLS is not set")
	}
	ctx := context.Background()
	root := t.TempDir()
	data, local := filepath.Join(root, "data"), filepath.Join(root, "repo")
	makeData(t, data)
	creds := domain.RepoCredentials{Password: "pw-of-check-test"}
	env := []string{"RESTIC_REPOSITORY=" + local, "RESTIC_PASSWORD=" + creds.Password}
	runCmd(t, env, "restic", "init")
	runCmd(t, env, "restic", "backup", data)
	writeData(t, filepath.Join(data, "docs", "a.txt"), []byte("second\n"), 0o600)
	runCmd(t, env, "restic", "backup", data)
	type pack struct {
		kind, path string
	}
	list := func() (packs []pack) {
		r := openEngine(t, "rustic", realRepo{"", local, creds}).(*rusticRepo)
		cmd, err := r.command(ctx, "list", "indexpacks")
		mustOK(t, err)
		out, err := cmd.Output()
		mustOK(t, err)
		for _, l := range strings.Split(string(out), "\n") {
			if m := rusticIndexPackRe.FindStringSubmatch(l); m != nil {
				packs = append(packs, pack{m[1], filepath.Join("data", m[2][:2], m[2])})
			}
		}
		return packs
	}
	packs := list()
	first := func(dir string) string {
		l, err := os.ReadDir(filepath.Join(local, dir))
		mustOK(t, err)
		return filepath.Join(dir, l[0].Name())
	}
	// Before there is an index of data that no snapshot uses, which nothing
	// would miss.
	index := first("index")
	// A snapshot that is gone, with its data still there.
	gone := filepath.Join(root, "gone")
	writeData(t, filepath.Join(gone, "x.bin"), randomBytes(t, 3<<20), 0o600)
	runCmd(t, env, "restic", "backup", "--tag", "gone", gone)
	runCmd(t, env, "restic", "forget", "--tag", "gone", "--unsafe-allow-remove-all")
	unused := ""
	for _, p := range list() {
		if p.kind == "Data" && !slices.Contains(packs, p) {
			unused = p.path
		}
	}
	// Rustic keeps what it read of a repository, damage included: without
	// a cache, and with one from before the damage.
	forget := func() { mustOK(t, os.RemoveAll("/root/.cache/rustic")) }
	remember := func() {
		forget()
		mustOK(t, openEngine(t, "rustic", realRepo{"", local, creds}).Check(ctx, "", io.Discard))
	}
	of := func(kind string) string {
		for _, p := range packs {
			if p.kind == kind {
				return p.path
			}
		}
		t.Fatalf("no %s pack in %v", kind, packs)
		return ""
	}
	edit := func(name string, change func([]byte) []byte) func(string) {
		return func(repo string) {
			p := filepath.Join(repo, name)
			b, err := os.ReadFile(p)
			mustOK(t, err)
			mustOK(t, os.Chmod(p, 0o600))
			mustOK(t, os.WriteFile(p, change(b), 0o600))
		}
	}
	flip := func(b []byte) []byte { b[len(b)/2] ^= 0xff; return b }
	cut := func(b []byte) []byte { return b[:len(b)-100] }
	remove := func(name string) func(string) {
		return func(repo string) { mustOK(t, os.Remove(filepath.Join(repo, name))) }
	}
	stray := strings.Repeat("ab", 32)
	for _, c := range []struct {
		name string
		harm func(string)
		// found by a structure-only check and by one that reads it all
		restic, rustic, resticRead, rusticRead bool
	}{
		{"nothing wrong", func(string) {}, false, false, false, false},
		{"a data pack missing", remove(of("Data")), true, true, true, true},
		{"a tree pack missing", remove(of("Tree")), true, true, true, true},
		{"a data pack cut short", edit(of("Data"), cut), true, true, true, true},
		{"a tree pack cut short", edit(of("Tree"), cut), true, true, true, true},
		{"a byte changed in a data pack", edit(of("Data"), flip), false, false, true, true},
		{"a byte changed in a tree pack", edit(of("Tree"), flip), true, true, true, true},
		{"an index missing", remove(index), true, true, true, true},
		{"a byte changed in an index", edit(index, flip), true, true, true, true},
		{"a byte changed in a snapshot", edit(first("snapshots"), flip), true, true, true, true},
		{"a snapshot cut short", edit(first("snapshots"), cut), true, true, true, true},
		// restic reads what no snapshot uses too.
		{"a byte changed in a data pack no snapshot uses", edit(unused, flip), false, false, true, false},
		{"a pack no index lists", func(repo string) {
			writeData(t, filepath.Join(repo, "data", "ab", stray), randomBytes(t, 5000), 0o600)
		}, false, false, false, false},
	} {
		repo := filepath.Join(root, "copy")
		runCmd(t, nil, "cp", "-a", local, repo)
		c.harm(repo)
		rr := realRepo{c.name, repo, creds}
		for _, x := range []struct {
			engine, subset string
			want, cached   bool
		}{{"restic", "", c.restic, false}, {"rustic", "", c.rustic, false}, {"rustic", "", c.rustic, true}, {"restic", "100%", c.resticRead, false},
			{"rustic", "100%", c.rusticRead, false}, {"rustic", firstPruneSubset, c.rusticRead, true}} {
			if forget(); x.cached {
				remember()
			}
			var log bytes.Buffer
			err := openEngine(t, x.engine, rr).Check(ctx, x.subset, &log)
			t.Logf("%s, %s %q (cache %v): found %v", c.name, x.engine, x.subset, x.cached, err != nil)
			if (err != nil) != x.want {
				t.Errorf("%s, %s %q: %v, want an error: %v\n%s", c.name, x.engine, x.subset, err, x.want, log.String())
			}
		}
		// Rustic's first prune, with restic away, leaves a damaged
		// repository as it is.
		saved := toolDirs
		only := t.TempDir()
		mustOK(t, os.Symlink("/usr/bin/rustic", filepath.Join(only, "rustic")))
		toolDirs = []string{only}
		before := readTree(t, filepath.Join(repo, "data"))
		forget()
		res, err := NewLinux().RunBackup(ctx, domain.BackupRequest{JobID: "j1", Engine: "rustic", Repo: repo, Creds: creds, Paths: []string{data}, KeepDaily: 1}, io.Discard)
		toolDirs = saved
		if (err != nil) != c.rusticRead {
			t.Errorf("%s: a run with a first prune: %+v, %v", c.name, res, err)
		}
		if err != nil {
			after := readTree(t, filepath.Join(repo, "data"))
			for k, v := range before {
				if k != "." && !strings.HasPrefix(v, "d") && after[k] == "" {
					t.Errorf("%s: %s was removed", c.name, k)
				}
			}
		}
		mustOK(t, os.RemoveAll(repo))
	}
}

// Every place with Rustic alone: restic is not in the container.
func TestAloneRustic(t *testing.T) {
	needsRemotes(t)
	if p := findTool("restic"); p != "" {
		t.Fatalf("restic is here: %s", p)
	}
	ctx := context.Background()
	h := NewLinux()
	root := t.TempDir()
	pw := "pw-" + hex.EncodeToString(randomBytes(t, 12))
	places := []realRepo{{"local", filepath.Join(root, "nas"), domain.RepoCredentials{Password: pw}}}
	mustOK(t, os.MkdirAll(filepath.Join(root, "remote"), 0o700))
	mustOK(t, os.MkdirAll(filepath.Dir(rcloneConfigPath), 0o755))
	mustOK(t, os.WriteFile(rcloneConfigPath, []byte("[nasremote]\ntype = alias\nremote = "+filepath.Join(root, "remote")+"\n"), 0o600))
	t.Cleanup(func() { _ = os.Remove(rcloneConfigPath) })
	places = append(places, realRepo{"rclone", "rclone:nasremote:nas", domain.RepoCredentials{Password: pw}})
	mustOK(t, os.MkdirAll(filepath.Join(root, "s3", "bucket"), 0o700))
	addr, env := serveS3(t, filepath.Join(root, "s3"))
	places = append(places, realRepo{"s3", "s3:http://" + addr + "/bucket/nas", domain.RepoCredentials{Password: pw, Env: env}})
	for _, p := range remotePlaces(t, "alone") {
		places = append(places, p.realRepo)
	}
	for _, rr := range places {
		t.Run(rr.name, func(t *testing.T) {
			data := filepath.Join(t.TempDir(), "data")
			makeData(t, data)
			writeData(t, filepath.Join(data, "docs", "latin1-\xe9"), []byte("not UTF-8\n"), 0o644)
			r := openEngine(t, "rustic", rr).(*rusticRepo)
			if rr.name == "local" {
				none := filepath.Join(t.TempDir(), "none")
				mustOK(t, os.WriteFile(none+".toml", nil, 0o600))
				runCmd(t, []string{"RUSTIC_PASSWORD=" + pw}, "rustic", "init", "-P", none, "-r", rr.repo)
			} else {
				cmd, err := r.command(ctx, "init")
				mustOK(t, err)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("rustic init: %v\n%s", err, out)
				}
			}
			remoteBackup(t, rr, "rustic", data, false)
			writeData(t, filepath.Join(data, "docs", "a.txt"), []byte("changed\n"), 0o600)
			res, log := remoteBackup(t, rr, "rustic", data, false)
			if !res.Pruned || !res.PruneChecked || !strings.Contains(log, "with Rustic, since restic is not installed,") {
				t.Fatalf("%+v\n%s", res, log)
			}
			remoteBackup(t, rr, "rustic", data, true)
			// Jobs that name restic, or nothing, still read.
			for _, engine := range []string{"", "restic", "rustic"} {
				snaps, err := h.ListBackupSnapshots(ctx, rr.repo, rr.creds, engine)
				if err != nil || len(snaps) != 1 {
					t.Fatalf("%q lists %v, %v", engine, snaps, err)
				}
				if out, err := h.WatchExternalBackup(ctx, "restic", rr.repo, rr.creds, "", engine); err != nil || !strings.Contains(out, snaps[0].ID) {
					t.Errorf("%q watches %s, %v", engine, out, err)
				}
				var log bytes.Buffer
				sum, err := h.VerifyBackup(ctx, rr.repo, rr.creds, engine, "50%", true, 50, &log)
				if err != nil || strings.Contains(sum, "so Rustic read") != (engine != "rustic") {
					t.Errorf("%q checks: %s, %v\n%s", engine, sum, err, log.String())
				}
				files, err := h.ListBackupFiles(ctx, rr.repo, rr.creds, engine, snaps[0].ID, data)
				if err != nil || len(files.Files) == 0 {
					t.Errorf("%q browses: %+v, %v", engine, files, err)
				}
				files, err = h.ListBackupFiles(ctx, rr.repo, rr.creds, engine, snaps[0].ID, filepath.Join(data, "docs"))
				if err != nil || len(files.Files) != 2 || files.Files[1].Name != "latin1-\ufffd" {
					t.Errorf("%q browses names that are not UTF-8: %+v, %v", engine, files, err)
				}
				to := t.TempDir()
				if _, err := h.RestoreBackup(ctx, domain.BackupRestoreRequest{Repo: rr.repo, SnapshotID: snaps[0].ID, Path: data, TargetDir: to, Engine: engine}, rr.creds, &log); err != nil {
					t.Fatalf("%q restores: %v\n%s", engine, err, log.String())
				}
				made, _ := filepath.Glob(filepath.Join(to, "*", "data"))
				if len(made) != 1 {
					t.Fatalf("%q restored %v", engine, made)
				}
				if d := diffTrees(readTree(t, data), readTree(t, made[0])); len(d) > 0 {
					t.Errorf("%q restored something else:\n%s", engine, strings.Join(d, "\n"))
				}
				if s := secretsIn(rr, log.String()); len(s) > 0 {
					t.Errorf("%v in the log", s)
				}
				size, err := h.MeasureRepository(ctx, rr.repo, rr.creds, engine)
				if err != nil || size.CurrentBytes == 0 {
					t.Errorf("%q measures %s, %v", engine, size, err)
				}
			}
			if _, err := h.RunBackup(ctx, domain.BackupRequest{JobID: "j1", Repo: rr.repo, Creds: rr.creds, Paths: []string{data}}, io.Discard); err == nil {
				t.Error("a job of restic's was made by Rustic")
			}
		})
	}
}
