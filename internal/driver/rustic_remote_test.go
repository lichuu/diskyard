package driver

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func gcsKeyJSON(t *testing.T, kind string) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]string{"type": kind, "client_email": "nas@example.iam.gserviceaccount.com",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	return string(b)
}

func TestRusticRemoteAddresses(t *testing.T) {
	azure := map[string]string{"AZURE_ACCOUNT_NAME": "nasbackups", "AZURE_ACCOUNT_KEY": "a2V5", "AZURE_ACCOUNT_SAS": "?sv=1&sig=x%2By"}
	key := gcsKeyJSON(t, "service_account")
	ssh := map[string]string{domain.SSHKeyCredential: "KEY", domain.SSHKnownHostsCredential: "nas.example ssh-ed25519 AAAA\n"}
	for _, c := range []struct {
		repo string
		env  map[string]string
		want string
		vars []string
		conf []string
	}{
		{"rest:https://h.example:8000/nas", map[string]string{}, "rest:https://h.example:8000/nas/", nil, nil},
		{"rest:http://h.example", map[string]string{"RESTIC_REST_USERNAME": "u", "RESTIC_REST_PASSWORD": "p@/:?# %"}, "rest:http://u:p%40%2F%3A%3F%23%20%25@h.example/", nil, nil},
		// A login in the address wins, as with restic.
		{"rest:https://a:b@h.example/x/", map[string]string{"RESTIC_REST_USERNAME": "u", "RESTIC_REST_PASSWORD": "p"}, "rest:https://a:b@h.example/x/", nil, nil},
		{"azure:backups:/nas/r", azure, "opendal:azblob", []string{"OPENDAL_ENDPOINT=https://nasbackups.blob.core.windows.net", "OPENDAL_CONTAINER=backups", "OPENDAL_ROOT=/nas/r", "OPENDAL_ACCOUNT_NAME=nasbackups", "OPENDAL_ACCOUNT_KEY=a2V5"}, nil},
		{"azure:backups:/", map[string]string{"AZURE_ACCOUNT_NAME": "nasbackups", "AZURE_ACCOUNT_SAS": "?sv=1&sig=x%2By", "AZURE_ENDPOINT_SUFFIX": "core.chinacloudapi.cn"}, "opendal:azblob",
			[]string{"OPENDAL_ENDPOINT=https://nasbackups.blob.core.chinacloudapi.cn", "OPENDAL_CONTAINER=backups", "OPENDAL_ROOT=/", "OPENDAL_ACCOUNT_NAME=nasbackups", "OPENDAL_SAS_TOKEN=sv=1&sig=x%2By"}, nil},
		{"gs:nas-backups:/r", map[string]string{"GOOGLE_ACCESS_TOKEN": "tok", domain.GCSKeyCredential: key}, "opendal:gcs", []string{"OPENDAL_BUCKET=nas-backups", "OPENDAL_ROOT=/r", "OPENDAL_DISABLE_CONFIG_LOAD=true", "OPENDAL_DISABLE_VM_METADATA=true", "OPENDAL_TOKEN=tok"}, nil},
		{"gs:nas-backups:/r", map[string]string{domain.GCSKeyCredential: key}, "opendal:gcs", []string{"OPENDAL_BUCKET=nas-backups", "OPENDAL_ROOT=/r", "OPENDAL_DISABLE_CONFIG_LOAD=true", "OPENDAL_DISABLE_VM_METADATA=true", "OPENDAL_CREDENTIAL=" + base64.StdEncoding.EncodeToString([]byte(key))}, nil},
		{"swift:nas:/a/b", map[string]string{"OS_AUTH_URL": "https://auth.example/v3", "OS_PASSWORD": "pw"}, "rclone:diskyard:nas/a/b", []string{"OS_AUTH_URL=https://auth.example/v3", "OS_PASSWORD=pw"}, []string{"type = swift", "env_auth = true", "no_chunk = true"}},
		{"swift:nas:/", map[string]string{}, "rclone:diskyard:nas", nil, []string{"type = swift", "env_auth = true", "no_chunk = true"}},
		{"sftp:bk@nas.example:/srv/r", ssh, "rclone:diskyard:/srv/r", nil, []string{"type = sftp", "host = nas.example", "port = 22", "user = bk", "key_file = @key@", "known_hosts_file = @known_hosts@", "shell_type = none", "disable_hashcheck = true", "host_key_algorithms = ssh-ed25519"}},
		{"sftp:bk@nas.example:r/x", ssh, "rclone:diskyard:r/x", nil, nil},
		{"sftp://bk@nas.example:2222//srv/r", ssh, "rclone:diskyard:/srv/r", nil, []string{"type = sftp", "host = nas.example", "port = 2222", "user = bk", "key_file = @key@", "known_hosts_file = @known_hosts@", "shell_type = none", "disable_hashcheck = true"}},
		{"sftp://bk@nas.example/r", ssh, "rclone:diskyard:r", nil, nil},
	} {
		a, err := rusticAddress(c.repo, c.env)
		if err != nil || a.repository != c.want || !slices.Equal(a.env, c.vars) {
			t.Errorf("%s: %+v, %v", c.repo, a, err)
			continue
		}
		if c.conf != nil && !slices.Equal(a.rclone.conf, c.conf) {
			t.Errorf("%s: %q", c.repo, a.rclone.conf)
		}
		if a.locks == nil && a.rclone == nil {
			t.Errorf("%s: its locks cannot be listed", c.repo)
		}
		if b, err := rusticAddress(c.repo, nil); err != nil || strings.SplitN(b.repository, ":", 2)[0] != strings.SplitN(a.repository, ":", 2)[0] {
			t.Errorf("%s without its credentials: %+v, %v", c.repo, b, err)
		}
	}
}

func TestRusticRemoteRefuses(t *testing.T) {
	for _, repo := range []string{
		"rest:h.example/r", "rest:ftp://h/", "rest:http+unix:///run/x.sock:/r", "rest:https://h/../x", "rest:https://h/%2e%2e/x", "rest:https://h/a//b", "rest:https://h/?x=1", "rest:https://h/#f", "rest:https:///x", "rest:https://h:99999999/", "rest:https://-h/", "rest:https://h h/", "rest:https://h/\nx",
		"azure:backups", "azure:Backups:/", "azure:b:/x/../y", "azure:backups:/a//b", "azure::/", "azure:back/ups:/",
		"gs:nas-backups", "gs:Nas:/x", "gs:nas/../x:/r", "gs:nas-backups:/../x", "gs:nas-backups?x:/r",
		"swift:nas", "swift:nas:r", "swift:nas:/../x", "swift:na/s:/r", "swift::/r", "swift:-x:/r",
		"sftp:u@h:", "sftp:u@h:~/r", "sftp:u@h:/a/../b", "sftp:-oProxyCommand=x:/r", "sftp:u@-oProxyCommand=x:/r", "sftp:-u@h:/r", "sftp:u@h x:/r", "sftp:u@h:/r\ntype = local",
		"sftp://u@h", "sftp://u@h/", "sftp://u:pw@h/r", "sftp://u@h/r?x", "sftp://u@h/%2e%2e/r", "sftp://u@h/a%0ab", "sftp://u@h:0/r", "sftp://u@h:99999/r", "sftp://u%0a@h/r", "sftp://h%0a/r", "sftp:u,x@h:/r",
	} {
		if a, err := rusticAddress(repo, nil); err == nil {
			t.Errorf("%q was accepted as %+v", repo, a)
		}
	}
	external := `{"type":"external_account","credential_source":{"executable":{"command":"/bin/sh"}}}`
	for name, c := range map[string]struct {
		repo string
		env  map[string]string
	}{
		"azure without a login":        {"azure:backups:/", map[string]string{"AZURE_ACCOUNT_NAME": "nasbackups"}},
		"azure without an account":     {"azure:backups:/", map[string]string{"AZURE_ACCOUNT_KEY": "a2V5"}},
		"azure, account with a host":   {"azure:backups:/", map[string]string{"AZURE_ACCOUNT_NAME": "x.example/", "AZURE_ACCOUNT_KEY": "a2V5"}},
		"azure, suffix with a path":    {"azure:backups:/", map[string]string{"AZURE_ACCOUNT_NAME": "nasbackups", "AZURE_ACCOUNT_KEY": "a2V5", "AZURE_ENDPOINT_SUFFIX": "x/y"}},
		"azure, key not base64":        {"azure:backups:/", map[string]string{"AZURE_ACCOUNT_NAME": "nasbackups", "AZURE_ACCOUNT_KEY": "a!"}},
		"azure, SAS not signed":        {"azure:backups:/", map[string]string{"AZURE_ACCOUNT_NAME": "nasbackups", "AZURE_ACCOUNT_SAS": "sv=1"}},
		"gs without a login":           {"gs:nas-backups:/", map[string]string{"GOOGLE_PROJECT_ID": "p"}},
		"gs, key that names a program": {"gs:nas-backups:/", map[string]string{domain.GCSKeyCredential: external}},
		"gs, no JSON":                  {"gs:nas-backups:/", map[string]string{domain.GCSKeyCredential: "/etc/passwd"}},
		"sftp without a key":           {"sftp:u@h:/r", map[string]string{}},
	} {
		if a, err := rusticAddress(c.repo, c.env); err == nil {
			t.Errorf("%s: %+v", name, a)
		}
	}
	// No password in the refusal.
	if _, err := rusticAddress("rest:https://u:topsecret@h/a/../b", nil); err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Errorf("%v", err)
	}
}

func TestHostKeyAlgorithms(t *testing.T) {
	hashed := func(name string) string {
		salt := []byte("0123456789abcdefghij")
		mac := hmac.New(sha1.New, salt)
		mac.Write([]byte(name))
		return "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	hosts := strings.Join([]string{
		"# comment here x",
		"other.example ecdsa-sha2-nistp256 AAAA",
		"nas.example,192.0.2.4 ssh-ed25519 AAAA",
		hashed("nas.example") + " ssh-rsa AAAA",
		"@revoked nas.example ecdsa-sha2-nistp256 AAAA",
		"[nas.example]:2222 ecdsa-sha2-nistp384 AAAA",
		hashed("[nas.example]:2222") + " bad\talg",
	}, "\n")
	for _, c := range []struct{ host, port, want string }{
		{"nas.example", "22", "ssh-ed25519 rsa-sha2-512 rsa-sha2-256"},
		{"NAS.example", "22", "ssh-ed25519 rsa-sha2-512 rsa-sha2-256"},
		{"192.0.2.4", "22", "ssh-ed25519"},
		{"nas.example", "2222", "ecdsa-sha2-nistp384 bad"},
		{"unknown.example", "22", ""},
	} {
		if got := strings.Join(hostKeyAlgorithms(hosts, c.host, c.port), " "); got != c.want {
			t.Errorf("%s port %s: %q, want %q", c.host, c.port, got, c.want)
		}
	}
}

// The config file rclone gets holds what the address and the stored host
// keys say, and nothing of it is left afterwards.
func TestRusticSFTPSession(t *testing.T) {
	dir := fakeTools(t, map[string]string{
		"rustic": `cp "$RCLONE_CONFIG" "@DIR@/conf"; cp "$(sed -n 's/^key_file = //p' "$RCLONE_CONFIG")" "@DIR@/key"; cp "$(sed -n 's/^known_hosts_file = //p' "$RCLONE_CONFIG")" "@DIR@/hosts"; env > "@DIR@/env"; echo '[]'`,
		"rclone": `[ "$1" = version ] && echo "rclone v${v:-1.60.1}-DEV"; exit 0`,
	})
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	creds := domain.RepoCredentials{Password: "s3cr3t-pw", Env: map[string]string{domain.SSHKeyCredential: "PRIVATE\r\nKEY\r\n", domain.SSHKnownHostsCredential: "nas.example ssh-ed25519 AAAA\n"}}
	r, err := rusticEngine{}.Open("sftp:bk@nas.example:/srv/r", creds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Snapshots(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.Close()
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if read("key") != "PRIVATE\nKEY\n" || read("hosts") != "nas.example ssh-ed25519 AAAA\n" {
		t.Errorf("key %q, hosts %q", read("key"), read("hosts"))
	}
	if conf := read("conf"); !strings.HasPrefix(conf, "[diskyard]\ntype = sftp\nhost = nas.example\n") || strings.Contains(conf, "@") {
		t.Errorf("config:\n%s", conf)
	}
	if env := read("env"); !strings.Contains(env, "RUSTIC_REPOSITORY=rclone:diskyard:/srv/r\n") || strings.Contains(env, "PRIVATE") {
		t.Errorf("environment:\n%s", env)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestSFTPNeedsAnRcloneThatChecksHostKeys(t *testing.T) {
	creds := domain.RepoCredentials{Password: "pw", Env: map[string]string{domain.SSHKeyCredential: "KEY"}}
	for version, ok := range map[string]bool{"v1.54.0": true, "v1.60.1-DEV": true, "v2.0.0": true, "v1.53.3-DEV": false, "v1.9": false, "nonsense": false, "": false} {
		fakeTools(t, map[string]string{"rustic": "exit 0", "rclone": "echo 'rclone " + version + "'"})
		r, err := rusticEngine{}.Open("sftp:bk@nas.example:/srv/r", creds)
		if (err == nil) != ok {
			t.Errorf("rclone %q: %v", version, err)
		}
		if err == nil {
			r.Close()
		}
	}
	fakeTools(t, map[string]string{"rustic": "exit 0"})
	if _, err := (rusticEngine{}).Open("sftp:bk@nas.example:/srv/r", creds); err == nil || !strings.Contains(err.Error(), "rclone") {
		t.Errorf("without rclone: %v", err)
	}
}

func lockNames(locks []repoLock) string {
	var names []string
	for _, l := range locks {
		names = append(names, l.name)
	}
	return strings.Join(names, " ")
}

func TestRESTLocks(t *testing.T) {
	var status int
	var body, asked string
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed a redirect with the login") }))
	defer elsewhere.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, _ := r.BasicAuth()
		asked = r.URL.Path + " " + u + ":" + p + " " + r.Header.Get("Accept")
		if status == http.StatusFound {
			w.Header().Set("Location", elsewhere.URL)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	a, err := rusticAddress("rest:"+srv.URL+"/nas", map[string]string{"RESTIC_REST_USERNAME": "u", "RESTIC_REST_PASSWORD": "p/w"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		status int
		body   string
		want   string
		fails  bool
	}{
		{200, `[{"name":"aa","size":1},{"name":"bb","size":1}]`, "aa bb", false},
		{200, `[]`, "", false},
		{200, `null`, "", false},
		{404, "", "", false},
		{200, `["aa"]`, "", true},
		{200, `[{"size":1}]`, "", true},
		{200, `[{"name":"aa"`, "", true},
		{200, ``, "", true},
		{401, "", "", true},
		{500, "", "", true},
		{302, "", "", true},
	} {
		status, body = c.status, c.body
		locks, err := a.locks(context.Background())
		if (err != nil) != c.fails || lockNames(locks) != c.want {
			t.Errorf("%d %s: %v, %v", c.status, c.body, locks, err)
		}
		if err != nil && strings.Contains(err.Error(), "p/w") {
			t.Errorf("the password is in %v", err)
		}
	}
	if asked != "/nas/locks/ u:p/w application/vnd.x.restic.rest.v2" {
		t.Errorf("asked %q", asked)
	}
	srv.Close()
	if _, err := a.locks(context.Background()); err == nil {
		t.Error("a server that is gone has no locks?")
	}
}

func TestAzureLocks(t *testing.T) {
	var pages []string
	status := 200
	var asked []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r)
		w.WriteHeader(status)
		_, _ = w.Write([]byte("\ufeff" + pages[min(len(asked), len(pages))-1]))
	}))
	defer srv.Close()
	page := func(name, next string) string {
		return `<?xml version="1.0" encoding="utf-8"?><EnumerationResults><Blobs><Blob><Name>` + name + `</Name><Properties><Last-Modified>Tue, 01 Dec 2026 03:00:00 GMT</Last-Modified></Properties></Blob></Blobs><NextMarker>` + next + `</NextMarker></EnumerationResults>`
	}
	key := azureStore{endpoint: srv.URL, account: "nasbackups", container: "backups", key: "a2V5"}
	pages = []string{page("nas/locks/aa", "more"), page("nas/locks/bb", "")}
	locks, err := key.locks("/nas")(context.Background())
	if err != nil || lockNames(locks) != "aa bb" || locks[0].at.Unix() != 1796094000 {
		t.Fatalf("%v, %v", locks, err)
	}
	if len(asked) != 2 || asked[0].URL.Query().Get("prefix") != "nas/locks/" || asked[1].URL.Query().Get("marker") != "more" || !strings.HasPrefix(asked[0].Header.Get("Authorization"), "SharedKey nasbackups:") {
		t.Fatalf("asked %v", asked)
	}
	asked = nil
	sas := azureStore{endpoint: srv.URL, account: "nasbackups", container: "backups", sas: "sv=1&sig=x%2By"}
	pages = []string{page("locks/aa", "")}
	if _, err := sas.locks("/")(context.Background()); err != nil || asked[0].URL.Query().Get("sig") != "x+y" || asked[0].URL.Query().Get("prefix") != "locks/" || asked[0].Header.Get("Authorization") != "" {
		t.Fatalf("%v, asked %v", err, asked)
	}
	for _, c := range []struct {
		status int
		body   string
		ok     bool
	}{
		{200, `<EnumerationResults><Blobs /><NextMarker /></EnumerationResults>`, true},
		{200, `<EnumerationResults><NextMarker /></EnumerationResults>`, false},
		{200, `<html></html>`, false},
		{200, page("", ""), false},
		{200, page("locks/aa", "again"), false}, // never ends
		{403, `<Error><Code>AuthenticationFailed</Code></Error>`, false},
		{404, `<Error><Code>ContainerNotFound</Code></Error>`, false},
	} {
		asked, status, pages = nil, c.status, []string{c.body}
		if locks, err := sas.locks("/")(context.Background()); (err == nil) != c.ok || err != nil && strings.Contains(err.Error(), "sig=") {
			t.Errorf("%d %.60s: %v, %v", c.status, c.body, locks, err)
		}
	}
	srv.Close()
	if _, err := sas.locks("/")(context.Background()); err == nil || strings.Contains(err.Error(), "sig") {
		t.Errorf("a server that is gone: %v", err)
	}
}

func TestGCSLocks(t *testing.T) {
	var body string
	status, tokenStatus := 200, 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			if strings.Count(r.Form.Get("assertion"), ".") != 2 || r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
				t.Errorf("signed in with %v", r.Form)
			}
			w.WriteHeader(tokenStatus)
			fmt.Fprint(w, `{"access_token":"given","error":"invalid_grant"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer given" || r.URL.Query().Get("prefix") != "nas/locks/" || r.URL.Path != "/b/nas-backups/o" {
			t.Errorf("asked %s with %v", r.URL, r.Header)
		}
		w.WriteHeader(status)
		if r.URL.Query().Get("pageToken") == "2" {
			fmt.Fprint(w, `{"kind":"storage#objects","items":[{"name":"nas/locks/bb","updated":"2026-12-01T03:00:00Z"}]}`)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	list, token := gcsListURL, gcsTokenURL
	gcsListURL, gcsTokenURL = srv.URL+"/b/", srv.URL+"/token"
	defer func() { gcsListURL, gcsTokenURL = list, token }()
	a, err := rusticAddress("gs:nas-backups:/nas", map[string]string{domain.GCSKeyCredential: gcsKeyJSON(t, "service_account")})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		status, token int
		body, want    string
		fails         bool
	}{
		{200, 200, `{"kind":"storage#objects","items":[{"name":"nas/locks/aa","updated":"2026-12-01T03:00:00Z"}],"nextPageToken":"2"}`, "aa bb", false},
		{200, 200, `{"kind":"storage#objects"}`, "", false},
		{200, 200, `{}`, "", true},
		{200, 200, `null`, "", true},
		{200, 200, `{"kind":"storage#objects","items":[{}]}`, "", true},
		{403, 200, `{"error":{"message":"no access for given"}}`, "", true},
		{200, 400, `{"kind":"storage#objects"}`, "", true},
	} {
		status, tokenStatus, body = c.status, c.token, c.body
		locks, err := a.locks(context.Background())
		if err != nil && strings.Contains(err.Error(), "given") {
			t.Errorf("access token in %v", err)
		}
		if (err != nil) != c.fails || lockNames(locks) != c.want {
			t.Errorf("%d/%d %s: %v, %v", c.status, c.token, c.body, locks, err)
		}
	}
}

func TestRusticMasksRemoteCredentials(t *testing.T) {
	fakeTools(t, map[string]string{"rustic": "exit 0"})
	key := gcsKeyJSON(t, "service_account")
	for repo, env := range map[string]map[string]string{
		"rest:https://h.example/r":                {"RESTIC_REST_USERNAME": "u", "RESTIC_REST_PASSWORD": "p@ss/word 1"},
		"rest:https://u:in%2Faddress@h.example/r": {},
		"azure:backups:/":                         {"AZURE_ACCOUNT_NAME": "nasbackups", "AZURE_ACCOUNT_SAS": "?sv=1&sig=x%2By%3D"},
		"gs:nas-backups:/":                        {domain.GCSKeyCredential: key},
	} {
		r, err := rusticEngine{}.Open(repo, domain.RepoCredentials{Password: "pw-of-repo", Env: env})
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"p@ss/word 1", "p%40ss%2Fword%201", "p%40ss%2Fword+1", "in/address", "in%2Faddress", "x%2By%3D", "x+y=", base64.StdEncoding.EncodeToString([]byte(key))} {
			used := false
			for _, v := range env {
				used = used || strings.Contains(v, secret)
				if u, err := url.PathUnescape(secret); err == nil {
					used = used || strings.Contains(v, u)
				}
			}
			if (used || strings.Contains(repo, secret)) && strings.Contains(r.Mask("error: "+secret+" refused"), secret) {
				t.Errorf("%s: %q is not masked", repo, secret)
			}
		}
		r.Close()
	}
}

func TestRemoteRepositoryKey(t *testing.T) {
	for _, same := range [][]string{
		{"rest:https://h.example/r", "rest:https://H.example:443/r/", "rest:http://u:pw@h.example/r"},
		{"sftp:a@nas.example:/srv/r", "sftp://a@nas.example//srv/r/", "sftp:b@NAS.example:/srv/r", "sftp://a@nas.example:22//srv/./r"},
		{"sftp:a@nas.example:r", "sftp://a@nas.example/r"},
		{"azure:backups:/r", "azure:backups:r", "azure:backups:/r/"},
		{"gs:nas:/", "gs:nas:"},
		{"swift:nas:/r", "swift:nas:/r/"},
	} {
		for _, r := range same {
			if got, want := RepositoryKey(r), RepositoryKey(same[0]); got != want {
				t.Errorf("%s is %q, %s is %q", r, got, same[0], want)
			}
			if strings.Contains(RepositoryKey(r), "pw") {
				t.Errorf("the key of %s holds its login", r)
			}
		}
	}
	for _, other := range [][2]string{
		{"sftp:a@nas.example:r", "sftp:b@nas.example:r"},
		{"sftp:a@nas.example:r", "sftp:a@nas.example:/r"},
		{"sftp://a@nas.example:22//r", "sftp://a@nas.example:2222//r"},
		{"rest:https://h.example/r", "rest:https://h.example/s"},
		{"rest:https://h.example/r", "rest:https://h.example:8000/r"},
	} {
		if RepositoryKey(other[0]) == RepositoryKey(other[1]) {
			t.Errorf("%s and %s share a key", other[0], other[1])
		}
	}
}

// Without restic, Rustic lists, checks and watches what restic wrote; a
// backup keeps to its program.
func TestRusticReadsWhereResticIsMissing(t *testing.T) {
	ctx := context.Background()
	fakeTools(t, map[string]string{"rustic": fakeRustic})
	t.Setenv("TMPDIR", t.TempDir())
	h := NewLinux()
	creds := domain.RepoCredentials{Password: "pw"}
	repo := "/srv/backups/repo"
	for _, engine := range []string{"", "restic", "rustic"} {
		snaps, err := h.ListBackupSnapshots(ctx, repo, creds, engine)
		if err != nil || len(snaps) != 1 {
			t.Errorf("engine %q lists %v, %v", engine, snaps, err)
		}
		if out, err := h.WatchExternalBackup(ctx, "restic", repo, creds, "", engine); err != nil || !strings.Contains(out, rusticTestID[:8]) {
			t.Errorf("engine %q watches %s, %v", engine, out, err)
		}
		if _, err := h.ListBackupFiles(ctx, repo, creds, engine, rusticTestID, "/srv"); err != nil {
			t.Errorf("engine %q browses: %v", engine, err)
		}
		var log strings.Builder
		sum, err := h.VerifyBackup(ctx, repo, creds, engine, "", false, 0, &log)
		said := strings.Contains(sum, "so Rustic read the repository") && strings.Contains(log.String(), "so Rustic read the repository")
		if err != nil || said != (engine != "rustic") {
			t.Errorf("engine %q verifies: %q, %v\n%s", engine, sum, err, log.String())
		}
	}
	for _, engine := range []string{"", "restic"} {
		_, err := h.RunBackup(ctx, domain.BackupRequest{JobID: "j1", Engine: engine, Repo: repo, Creds: creds, Paths: []string{t.TempDir()}}, nil)
		if err == nil || !strings.Contains(err.Error(), "restic") {
			t.Errorf("a backup with %q: %v", engine, err)
		}
	}
	// What Rustic cannot open is refused, with both reasons.
	if _, err := h.ListBackupSnapshots(ctx, "sftp:u@h:/r", creds, "restic"); err == nil || !strings.Contains(err.Error(), "restic is not installed") || !strings.Contains(err.Error(), "SSH key") {
		t.Errorf("%v", err)
	}
	if _, err := h.WatchExternalBackup(ctx, "borg", "/srv/b", creds, "", "rustic"); err == nil {
		t.Error("Rustic for a Borg repository")
	}
	// Rustic missing is not made up for with restic.
	fakeTools(t, map[string]string{"restic": fakeRestic})
	if _, err := h.ListBackupSnapshots(ctx, repo, creds, "rustic"); err == nil {
		t.Error("restic read for Rustic")
	}
}

// Rustic's listing breaks off at a name that is not UTF-8. The folder is
// then read from its stored tree, with the names restic would list.
func TestRusticNamesThatAreNotUTF8(t *testing.T) {
	const tree = `{"nodes":[{"name":"a","type":"file","size":2,"content":["x"]},{"name":"caf\\xe9\\xe9.tmp","type":"file","size":3},{"name":"q\\\"\\\\","type":"file","size":4},{"name":"..","type":"dir"},{"name":"a/b","type":"dir"},{"name":"sub","type":"dir","mode":2147484141}]}`
	script := func(tree string) string {
		return `shift 4
for a in "$@"; do last=$a; done
case "$1 $2 $last" in
"ls --json latest") echo '[{"path":"srv","type":"dir"},'; echo 'error: path contains invalid UTF-8 characters' >&2; exit 1 ;;
"ls --json latest:/") echo '[{"path":"srv","type":"dir"}]' ;;
"ls --json latest:/srv") echo '[{"path":"a","type":"file","size":2},'; echo 'error: path contains invalid UTF-8 characters' >&2; exit 1 ;;
"cat tree latest:/srv") cat <<'X'
` + tree + `
X
;;
*) echo "error: unexpected $*" >&2; exit 2 ;;
esac`
	}
	fakeTools(t, map[string]string{"rustic": script(tree)})
	r, err := rusticEngine{}.Open("/srv/repo", domain.RepoCredentials{Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	var got []string
	if err := r.List(ctx, latestSnapshot, "/srv", func(e snapshotEntry) bool {
		got = append(got, fmt.Sprintf("%s %v %d", e.Path, e.Kind == entryDir, e.Size))
		return true
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"/srv true 0", "/srv/a false 2", "/srv/caf\ufffd\ufffd.tmp false 3", `/srv/q"\ false 4`, "/srv/sub true 0"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
	// The sample of a check comes from what can be asked for by name.
	for range 20 {
		s, ok, err := pickVerifySample(ctx, r, 1<<20)
		if err != nil || !ok || s.path != "/srv/a" && s.path != `/srv/q"\` {
			t.Fatalf("%+v, %v, %v", s, ok, err)
		}
	}
	// A tree that is cut short or is none is no listing.
	for _, bad := range []string{`{"nodes":[{"name":"b","type":"file"}`, `{"nodes":[{"name":"b","type":"file"}]`, `[]`, `{}`, ``, `{"nodes":[{"name":"\\q","type":"file"}]}`} {
		if _, err := readRusticTree(strings.NewReader(bad), func(rusticNode) bool { return true }); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
}

// Debian's restic is built without Azure. For such a repository it counts
// as missing; for any other it is used.
func TestResticWithoutAzure(t *testing.T) {
	const s3 = "All Extended Options:\n  s3.connections  a\n"
	creds := domain.RepoCredentials{Password: "pw", Env: map[string]string{"AZURE_ACCOUNT_NAME": "nasbackups", "AZURE_ACCOUNT_KEY": "a2V5"}}
	for _, c := range []struct {
		name, script, repo string
		rustic             bool
	}{
		{"without", "printf '" + s3 + "'", "azure:backups:/r", true},
		{"with", "printf '" + s3 + "  azure.connections  b\n'", "azure:backups:/r", false},
		{"no such command", "exit 1", "azure:backups:/r", false},
		{"another place", "printf '" + s3 + "'", "/srv/r", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			fakeTools(t, map[string]string{"restic": c.script, "rustic": "exit 0"})
			creds := creds
			if !strings.HasPrefix(c.repo, "azure:") {
				creds.Env = nil
			}
			r, engine, instead, err := openToRead("", c.repo, creds)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if got := engine == (rusticEngine{}); got != c.rustic || (instead != "") != c.rustic {
				t.Errorf("Rustic %v, %q", got, instead)
			}
			if c.rustic && instead != "restic is not installed with support for Azure, so Rustic read the repository" {
				t.Error(instead)
			}
		})
	}
	fakeTools(t, map[string]string{"restic": "printf '" + s3 + "'"})
	if _, err := (resticEngine{}).Open("azure:backups:/r", creds); err == nil || !strings.Contains(err.Error(), "support for Azure") {
		t.Errorf("a backup with it: %v", err)
	}
}

func TestRefusedRepositoryHidesLogin(t *testing.T) {
	for _, prefix := range []string{"s4:", "rest:", "local:", "b2:", "gs:", "azure:", "swift:", "rclone:/"} {
		repo := prefix + "https://user:password@host/../r"
		if _, err := rusticAddress(repo, nil); err == nil || strings.Contains(err.Error(), "password") {
			t.Errorf("refusal of %q: %v", repo, err)
		}
		if key := RepositoryKey(strings.Replace(repo, "/../", "/", 1) + "?bad"); strings.Contains(key, "password") {
			t.Errorf("job destination shows login: %s", key)
		}
	}
}
