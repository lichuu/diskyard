package driver

import (
	"cmp"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// The repositories Rustic reaches over a REST server, Azure, Google Cloud
// Storage, SFTP and Swift. Each uses the address and the credentials restic
// uses, and finds the files where restic puts them.
//
// Rustic speaks REST, Azure and Google Cloud Storage itself. SFTP and
// Swift go through rclone, which Rustic starts, with a config file of one
// remote that lives as long as the session. Rustic's own SFTP takes neither
// a known_hosts file nor a key given to it for one run; its Swift cannot
// sign in, it only takes a token.

var (
	azureContainerRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{1,61}[a-z0-9])$`)
	azureAccountRe   = regexp.MustCompile(`^[a-z0-9]{3,24}$`)
	gcsBucketRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$`)
	swiftContainerRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,254}$`)
	restHostRe       = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?|\[[0-9A-Fa-f:.]+\])(:[0-9]{1,5})?$`)
	sftpHostRe       = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9][A-Za-z0-9.-]*)$`)
	sftpUserRe       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]*$`)
)

// --- REST server ---

// restURL reads rest:http[s]://[user:password@]host[:port]/[folder/]. The
// login is the one in the address or, when it has none, the stored one, as
// restic has it.
func restURL(repo string, env map[string]string) (*url.URL, error) {
	bad := errors.New("give it as rest:https://host[:port]/[folder/]")
	u, err := url.Parse(strings.TrimPrefix(repo, "rest:"))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		!restHostRe.MatchString(u.Host) || hasDotDot(u.Path) || strings.Contains(u.Path, "//") {
		return nil, bad
	}
	if !strings.HasSuffix(u.Path, "/") {
		u = u.JoinPath("/")
	}
	if _, set := u.User.Password(); u.User.Username() == "" && !set {
		u.User = nil
		if name, pw := env["RESTIC_REST_USERNAME"], env["RESTIC_REST_PASSWORD"]; name != "" || pw != "" {
			u.User = url.UserPassword(name, pw)
		}
	}
	return u, nil
}

func rusticREST(repo string, env map[string]string) (rusticAddr, error) {
	u, err := restURL(repo, env)
	if err != nil {
		// The address may hold a password.
		return rusticAddr{}, fmt.Errorf("rustic cannot use this REST repository: %w", err)
	}
	a := rusticAddr{repository: "rest:" + u.String(), locks: restLocks(u)}
	if u.User != nil {
		// Rustic takes the login only in the address, where it is written
		// in another way than it was typed.
		pw, _ := u.User.Password()
		a.secrets = append(a.secrets, pw, strings.TrimPrefix(url.UserPassword("", pw).String(), ":"), url.QueryEscape(pw), url.PathEscape(pw))
	}
	return a, nil
}

// restLocks lists the locks folder of a REST server. The server gives no
// times: a lock counts as stale once it has been seen for long enough.
func restLocks(repo *url.URL) lockLister {
	return func(ctx context.Context) ([]repoLock, error) {
		u := repo.JoinPath("locks/")
		login := u.User
		u.User = nil
		data, status, err := storageGet(ctx, u.String(), func(r *http.Request) {
			r.Header.Set("Accept", "application/vnd.x.restic.rest.v2")
			if login != nil {
				pw, _ := login.Password()
				r.SetBasicAuth(login.Username(), pw)
			}
		})
		if err != nil {
			return nil, fmt.Errorf("listing the REST server's locks: %w", err)
		}
		switch {
		case status == http.StatusNotFound:
			return nil, nil // not a repository: Rustic says so
		case status >= 300 && status < 400:
			// Rustic would follow it, and a write would arrive as a read.
			return nil, errors.New("the REST server redirects to another address; give the repository that address")
		case status != http.StatusOK:
			return nil, fmt.Errorf("listing the REST server's locks: %d %s", status, http.StatusText(status))
		}
		var files []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(data, &files); err != nil {
			return nil, fmt.Errorf("reading the REST server's locks: %w", err)
		}
		// null is an empty list from some servers; Rustic reads it so too.
		var locks []repoLock
		for _, f := range files {
			if f.Name == "" {
				return nil, errors.New("the REST server returned a lock entry without a name")
			}
			locks = append(locks, repoLock{name: f.Name})
		}
		return locks, nil
	}
}

// storageGet sends a GET and returns the answer, whatever its status. It
// follows no redirect: the server it leads to would get the credentials.
// Its errors do not hold the URL, which may carry a token.
func storageGet(ctx context.Context, u string, prepare func(*http.Request)) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, errors.New("bad address")
	}
	prepare(req)
	return storageDo(req)
}

func storageDo(req *http.Request) ([]byte, int, error) {
	client := &http.Client{Timeout: storageCallTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxStorageAnswer))
	return data, resp.StatusCode, err
}

// --- Azure ---

// bucketAddress reads <scheme>:bucket:[/][folder], as restic takes Azure,
// Google Cloud Storage and Swift addresses.
func bucketAddress(repo, scheme string, name *regexp.Regexp) (bucket, root string, err error) {
	bucket, prefix, colon := strings.Cut(strings.TrimPrefix(repo, scheme+":"), ":")
	root, err = rusticRoot(prefix)
	if err != nil || !colon || !name.MatchString(bucket) {
		return "", "", fmt.Errorf("give it as %s:name:/[folder]", scheme)
	}
	return bucket, root, nil
}

// azureStore is a container and the way in: the account's key, or a SAS.
type azureStore struct {
	endpoint, account, container string
	key, sas                     string
}

func rusticAzure(repo string, env map[string]string) (rusticAddr, error) {
	container, root, err := bucketAddress(repo, "azure", azureContainerRe)
	if err != nil {
		return rusticAddr{}, fmt.Errorf("rustic cannot use Azure repository %q: %w", domain.HideRepoLogin(repo), err)
	}
	if env == nil {
		return rusticAddr{repository: "opendal:azblob"}, nil
	}
	s := azureStore{account: env["AZURE_ACCOUNT_NAME"], container: container, key: env["AZURE_ACCOUNT_KEY"], sas: strings.TrimPrefix(env["AZURE_ACCOUNT_SAS"], "?")}
	suffix := cmp.Or(env["AZURE_ENDPOINT_SUFFIX"], "core.windows.net")
	if !azureAccountRe.MatchString(s.account) || !rusticS3HostRe.MatchString(suffix) {
		return rusticAddr{}, errors.New("rustic needs the Azure repository's storage account name, and an endpoint suffix that is a host name")
	}
	s.endpoint = "https://" + s.account + ".blob." + suffix
	a := rusticAddr{repository: "opendal:azblob", locks: s.locks(root), env: []string{
		"OPENDAL_ENDPOINT=" + s.endpoint,
		"OPENDAL_CONTAINER=" + container,
		"OPENDAL_ROOT=" + root,
		"OPENDAL_ACCOUNT_NAME=" + s.account,
	}}
	switch {
	case s.key != "": // restic takes the key when it has both
		if _, err := base64.StdEncoding.DecodeString(s.key); err != nil {
			return rusticAddr{}, errors.New("the Azure account key is not valid: it is not base64")
		}
		a.env = append(a.env, "OPENDAL_ACCOUNT_KEY="+s.key)
	case s.sas != "":
		q, err := url.ParseQuery(s.sas)
		if err != nil || q.Get("sig") == "" {
			return rusticAddr{}, errors.New("the Azure SAS token is not valid: it has no signature")
		}
		a.env = append(a.env, "OPENDAL_SAS_TOKEN="+s.sas)
		a.secrets = append(a.secrets, s.sas, q.Get("sig"), url.QueryEscape(q.Get("sig")))
	default:
		return rusticAddr{}, errors.New("rustic needs the Azure repository's account key or SAS token stored with it")
	}
	return a, nil
}

func (s azureStore) locks(root string) lockLister {
	prefix := strings.TrimPrefix(path.Join(root, "locks")+"/", "/")
	return func(ctx context.Context) ([]repoLock, error) {
		var locks []repoLock
		marker := ""
		for range maxLockPages {
			q := url.Values{"restype": {"container"}, "comp": {"list"}, "prefix": {prefix}, "maxresults": {"1000"}}
			if marker != "" {
				q.Set("marker", marker)
			}
			var signErr error
			full := s.endpoint + "/" + s.container + "?" + q.Encode()
			if s.key == "" {
				full += "&" + s.sas
			}
			data, status, err := storageGet(ctx, full, func(r *http.Request) {
				r.Header.Set("X-Ms-Version", "2021-12-02")
				r.Header.Set("X-Ms-Date", time.Now().UTC().Format(http.TimeFormat))
				if s.key != "" {
					signErr = s.sign(r, q)
				}
			})
			if err = errors.Join(signErr, err); err != nil {
				return nil, fmt.Errorf("listing Azure container %s: %w", s.container, err)
			}
			if status != http.StatusOK {
				var e struct{ Code string }
				_ = xml.Unmarshal(trimBOM(data), &e)
				return nil, fmt.Errorf("listing Azure container %s: %d %s", s.container, status, cmp.Or(e.Code, http.StatusText(status)))
			}
			var out struct {
				XMLName xml.Name `xml:"EnumerationResults"`
				Blobs   *struct {
					Blob []struct {
						Name       string
						Properties struct {
							LastModified string `xml:"Last-Modified"`
						}
					}
				}
				NextMarker string
			}
			if err := xml.Unmarshal(trimBOM(data), &out); err != nil {
				return nil, fmt.Errorf("reading the Azure listing: %w", err)
			}
			if out.Blobs == nil {
				return nil, errors.New("Azure returned no list of repository locks")
			}
			for _, b := range out.Blobs.Blob {
				if b.Name == "" {
					return nil, errors.New("Azure returned a lock entry without a name")
				}
				at, _ := http.ParseTime(b.Properties.LastModified)
				locks = append(locks, repoLock{path.Base(b.Name), at})
			}
			if marker = out.NextMarker; marker == "" {
				return locks, nil
			}
		}
		return nil, errors.New("the repository holds too many locks to list")
	}
}

func trimBOM(b []byte) []byte { return []byte(strings.TrimPrefix(string(b), "\ufeff")) }

// sign adds Azure's Shared Key authorization to a GET without a body.
func (s azureStore) sign(r *http.Request, q url.Values) error {
	key, err := base64.StdEncoding.DecodeString(s.key)
	if err != nil {
		return errors.New("the account key is not base64")
	}
	text := "GET" + strings.Repeat("\n", 12) + "x-ms-date:" + r.Header.Get("X-Ms-Date") + "\nx-ms-version:" + r.Header.Get("X-Ms-Version") +
		"\n/" + s.account + r.URL.EscapedPath()
	names := make([]string, 0, len(q))
	for k := range q {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		text += "\n" + k + ":" + q.Get(k)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(text))
	r.Header.Set("Authorization", "SharedKey "+s.account+":"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return nil
}

// --- Google Cloud Storage ---

const gcsScope = "https://www.googleapis.com/auth/devstorage.read_write"

// Where Google answers; tests put their own server here.
var (
	gcsListURL  = "https://storage.googleapis.com/storage/v1/b/"
	gcsTokenURL = "https://oauth2.googleapis.com/token"
)

// gcsStore is a bucket and the way in: an access token, or a service
// account's key that Google gives one for.
type gcsStore struct {
	bucket, token string
	email         string
	key           *rsa.PrivateKey
}

func rusticGCS(repo string, env map[string]string) (rusticAddr, error) {
	bucket, root, err := bucketAddress(repo, "gs", gcsBucketRe)
	if err != nil {
		return rusticAddr{}, fmt.Errorf("rustic cannot use Google Cloud Storage repository %q: %w", domain.HideRepoLogin(repo), err)
	}
	if env == nil {
		return rusticAddr{repository: "opendal:gcs"}, nil
	}
	s := gcsStore{bucket: bucket, token: env["GOOGLE_ACCESS_TOKEN"]}
	a := rusticAddr{repository: "opendal:gcs", env: []string{
		"OPENDAL_BUCKET=" + bucket,
		"OPENDAL_ROOT=" + root,
		// Only the credentials given here.
		"OPENDAL_DISABLE_CONFIG_LOAD=true",
		"OPENDAL_DISABLE_VM_METADATA=true",
	}}
	raw := env[domain.GCSKeyCredential]
	switch {
	case s.token != "": // restic takes the token when it has both
		a.env = append(a.env, "OPENDAL_TOKEN="+s.token)
	case raw != "":
		var k struct {
			Type  string `json:"type"`
			Email string `json:"client_email"`
			Key   string `json:"private_key"`
		}
		// Other kinds name programs to run and addresses to ask.
		if json.Unmarshal([]byte(raw), &k) != nil || k.Type != "service_account" || k.Email == "" {
			return rusticAddr{}, errors.New("rustic needs a Google service account key: a JSON file with \"type\": \"service_account\"")
		}
		if s.key, err = rsaKey(k.Key); err != nil {
			return rusticAddr{}, fmt.Errorf("the Google service account key is not valid: %w", err)
		}
		s.email = k.Email
		enc := base64.StdEncoding.EncodeToString([]byte(raw))
		a.env = append(a.env, "OPENDAL_CREDENTIAL="+enc)
		a.secrets = append(a.secrets, enc, k.Key, strings.TrimSpace(k.Key))
	default:
		return rusticAddr{}, errors.New("rustic needs the repository's Google service account key or access token stored with it")
	}
	a.locks = s.locks(root)
	return a, nil
}

func rsaKey(text string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("its private_key is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("its private_key cannot be read")
	}
	key, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("its private_key is not an RSA key")
	}
	return key, nil
}

// signIn is an access token: the one given, or one Google gives for the
// service account's signature.
func (s gcsStore) signIn(ctx context.Context) (string, error) {
	if s.token != "" {
		return s.token, nil
	}
	now := time.Now().Unix()
	claims, err := json.Marshal(map[string]any{"iss": s.email, "scope": gcsScope, "aud": gcsTokenURL, "iat": now, "exp": now + 600})
	if err != nil {
		return "", err
	}
	text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(text))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {text + "." + base64.RawURLEncoding.EncodeToString(sig)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gcsTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	data, status, err := storageDo(req)
	if err != nil {
		return "", err
	}
	var out struct {
		Token string `json:"access_token"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &out)
	if status != http.StatusOK || out.Token == "" {
		mask := &toolSession{secrets: []string{form.Get("assertion")}}
		return "", fmt.Errorf("Google refused the service account key: %d %s", status, mask.mask(out.Error))
	}
	return out.Token, nil
}

func (s gcsStore) locks(root string) lockLister {
	prefix := strings.TrimPrefix(path.Join(root, "locks")+"/", "/")
	return func(ctx context.Context) ([]repoLock, error) {
		fail := func(err error) ([]repoLock, error) {
			return nil, fmt.Errorf("listing Google Cloud Storage bucket %s: %w", s.bucket, err)
		}
		token, err := s.signIn(ctx)
		if err != nil {
			return fail(err)
		}
		var locks []repoLock
		page := ""
		for range maxLockPages {
			q := url.Values{"prefix": {prefix}, "maxResults": {"1000"}}
			if page != "" {
				q.Set("pageToken", page)
			}
			data, status, err := storageGet(ctx, gcsListURL+s.bucket+"/o?"+q.Encode(), func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+token)
			})
			if err != nil {
				return fail(err)
			}
			var out struct {
				Kind  string `json:"kind"`
				Items []struct {
					Name    string    `json:"name"`
					Updated time.Time `json:"updated"`
				} `json:"items"`
				Next  string `json:"nextPageToken"`
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			err = json.Unmarshal(data, &out)
			if status != http.StatusOK {
				mask := &toolSession{secrets: []string{token}}
				return fail(fmt.Errorf("%d %s", status, mask.mask(cmp.Or(out.Error.Message, http.StatusText(status)))))
			}
			if err != nil {
				return fail(err)
			}
			// A list without items leaves them out, but says what it is.
			if out.Kind != "storage#objects" {
				return fail(errors.New("the answer is no list of files"))
			}
			for _, o := range out.Items {
				if o.Name == "" {
					return fail(errors.New("a lock entry without a name"))
				}
				locks = append(locks, repoLock{path.Base(o.Name), o.Updated})
			}
			if page = out.Next; page == "" {
				return locks, nil
			}
		}
		return nil, errors.New("the repository holds too many locks to list")
	}
}

// --- SFTP and Swift, through rclone ---

// rcloneRemoteName is the one remote in the config file of a session.
const rcloneRemoteName = "diskyard"

// rcloneRemote is a remote made up for one repository. target is the
// repository in it; conf are its settings, in which @key@ and
// @known_hosts@ stand for the files of the session.
type rcloneRemote struct {
	target          string
	conf            []string
	key, knownHosts string
}

// sftpTarget is where an SFTP repository is. path is as the server reads
// it: from the login's folder unless it starts with a slash.
type sftpTarget struct {
	user, host, port, path string
}

// sftpAddress reads sftp:[user@]host:path and
// sftp://[user@]host[:port]/path as restic does: in the second form a path
// from the root has two slashes.
func sftpAddress(repo string) (sftpTarget, error) {
	bad := errors.New("give it as sftp:user@host:/folder or sftp://user@host:port//folder")
	var t sftpTarget
	dir := ""
	if strings.HasPrefix(repo, "sftp://") {
		u, err := url.Parse(repo)
		if err != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !strings.HasPrefix(u.Path, "/") {
			return t, bad
		}
		if _, set := u.User.Password(); set {
			return t, bad
		}
		t.user, t.host, t.port, dir = u.User.Username(), u.Hostname(), u.Port(), u.Path[1:]
		if strings.Contains(t.host, ":") {
			t.host = "[" + t.host + "]"
		}
	} else {
		m := resticSFTPShortRe.FindStringSubmatch(repo)
		if m == nil {
			return t, bad
		}
		t.user, t.host, dir = strings.TrimSuffix(m[2], "@"), m[3], repo[len(m[0]):]
	}
	if n, err := strconv.Atoi(cmp.Or(t.port, "22")); err != nil || n < 1 || n > 65535 {
		return t, bad
	}
	t.port = cmp.Or(t.port, "22")
	if !sftpHostRe.MatchString(t.host) || t.user != "" && !sftpUserRe.MatchString(t.user) || hasDotDot(dir) || strings.ContainsFunc(dir, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return t, bad
	}
	if t.path = path.Clean(dir); t.path == "." || strings.HasPrefix(t.path, "~") {
		return t, bad
	}
	return t, nil
}

func rusticSFTP(repo string, env map[string]string) (rusticAddr, error) {
	t, err := sftpAddress(repo)
	if err != nil {
		return rusticAddr{}, fmt.Errorf("rustic cannot use SFTP repository %q: %w", domain.HideRepoLogin(repo), err)
	}
	if env == nil {
		return rusticAddr{repository: "rclone:" + rcloneRemoteName + ":" + t.path}, nil
	}
	key := env[domain.SSHKeyCredential]
	if key == "" {
		return rusticAddr{}, errors.New("rustic needs an SSH key stored with the SFTP repository: without one, only restic can use root's own SSH setup")
	}
	if t.user == "" {
		// As ssh does.
		u, err := user.Current()
		if err != nil || !sftpUserRe.MatchString(u.Username) {
			return rusticAddr{}, errors.New("the SFTP repository's address names no user")
		}
		t.user = u.Username
	}
	hosts := env[domain.SSHKnownHostsCredential]
	conf := []string{
		"type = sftp",
		"host = " + t.host,
		"port = " + t.port,
		"user = " + t.user,
		"key_file = @key@",
		// An unknown or changed host key ends the connection before the
		// login.
		"known_hosts_file = @known_hosts@",
		// No commands on the server, which restic does not run either.
		"shell_type = none",
		"disable_hashcheck = true",
	}
	if algs := hostKeyAlgorithms(hosts, t.host, t.port); len(algs) > 0 {
		// Without it rclone may ask for a kind of host key the server has
		// but Diskyard does not know, and then refuse the server.
		conf = append(conf, "host_key_algorithms = "+strings.Join(algs, " "))
	}
	return rusticAddr{repository: "rclone:" + rcloneRemoteName + ":" + t.path,
		rclone: &rcloneRemote{target: rcloneRemoteName + ":" + t.path, conf: conf, key: key, knownHosts: hosts}}, nil
}

// hostKeyAlgorithms are the algorithms of the host keys that known_hosts
// lines hold for host.
func hostKeyAlgorithms(knownHosts, host, port string) []string {
	name := strings.ToLower(strings.Trim(host, "[]"))
	if port != "22" {
		name = "[" + name + "]:" + port
	}
	var algs []string
	for line := range strings.Lines(knownHosts) {
		f := strings.Fields(line)
		if len(f) < 3 || strings.HasPrefix(f[0], "#") || strings.HasPrefix(f[0], "@") {
			continue
		}
		known := slices.Contains(strings.Split(strings.ToLower(f[0]), ","), name)
		if h := strings.Split(f[0], "|"); len(h) == 4 && h[1] == "1" {
			salt, err1 := base64.StdEncoding.DecodeString(h[2])
			want, err2 := base64.StdEncoding.DecodeString(h[3])
			mac := hmac.New(sha1.New, salt)
			mac.Write([]byte(name))
			known = err1 == nil && err2 == nil && hmac.Equal(mac.Sum(nil), want)
		}
		if !known {
			continue
		}
		add := []string{f[1]}
		if f[1] == "ssh-rsa" { // the kind of key; its SHA-1 signatures are history
			add = []string{"rsa-sha2-512", "rsa-sha2-256"}
		}
		for _, a := range add {
			if !slices.Contains(algs, a) && sshAlgorithmRe.MatchString(a) {
				algs = append(algs, a)
			}
		}
	}
	return algs
}

var sshAlgorithmRe = regexp.MustCompile(`^[a-z0-9][a-z0-9@.-]*$`)

func rusticSwift(repo string, env map[string]string) (rusticAddr, error) {
	container, root, err := bucketAddress(repo, "swift", swiftContainerRe)
	if err != nil || !strings.HasPrefix(repo, "swift:"+container+":/") {
		return rusticAddr{}, fmt.Errorf("rustic cannot use Swift repository %q: give it as swift:name:/[folder]", domain.HideRepoLogin(repo))
	}
	target := rcloneRemoteName + ":" + strings.TrimSuffix(container+root, "/")
	a := rusticAddr{repository: "rclone:" + target}
	if env == nil {
		return a, nil
	}
	// rclone reads restic's variables, with the library restic uses. Rustic
	// does not tell it how large a pack is; without no_chunk rclone would
	// store it in segments, which restic lists as an empty file.
	a.rclone = &rcloneRemote{target: target, conf: []string{"type = swift", "env_auth = true", "no_chunk = true"}}
	for _, f := range domain.RepoCredentialFields("restic", repo) {
		if v := env[f.Key]; v != "" {
			a.env = append(a.env, f.Key+"="+v)
		}
	}
	return a, nil
}

// addRemote writes the config file for r and points Rustic's rclone, and
// the lock listing, at it.
func (s *toolSession) addRemote(a *rusticAddr) error {
	r := a.rclone
	conf := "[" + rcloneRemoteName + "]\n" + strings.Join(r.conf, "\n") + "\n"
	if r.key != "" {
		key, err := s.writeFile("id", strings.ReplaceAll(r.key, "\r\n", "\n"))
		if err != nil {
			return err
		}
		hosts, err := s.writeFile("known_hosts", r.knownHosts)
		if err != nil {
			return err
		}
		conf = strings.NewReplacer("@key@", key, "@known_hosts@", hosts).Replace(conf)
	}
	p, err := s.writeFile("rclone.conf", conf)
	if err != nil {
		return err
	}
	a.env = append(a.env, "RCLONE_CONFIG="+p)
	a.locks = rcloneLocks(r.target, p, a.env, s.mask)
	return nil
}

var rcloneVersionRe = regexp.MustCompile(`^rclone v([0-9]+)\.([0-9]+)`)

// checkRclone: an rclone before 1.54 passes over known_hosts_file, and
// would send files to any server that answers.
func checkRclone(ctx context.Context) error {
	p := findTool("rclone")
	if p == "" {
		return errors.New("rustic reaches this repository through rclone, which is not installed")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p, "version", "--config", "/dev/null")
	cmd.Env = backupToolBaseEnv()
	out, err := cmd.Output()
	m := rcloneVersionRe.FindSubmatch(out)
	if err != nil || m == nil {
		return errors.New("rustic reaches this repository through rclone, whose version cannot be told")
	}
	major, _ := strconv.Atoi(string(m[1]))
	minor, _ := strconv.Atoi(string(m[2]))
	if major < 1 || major == 1 && minor < 54 {
		return fmt.Errorf("rustic reaches this repository through rclone, and rclone %d.%d does not check the server's host key; it takes 1.54 or later", major, minor)
	}
	return nil
}

// remoteKey is RepositoryKey for the repositories in this file.
func remoteKey(repo string) string {
	scheme, _, _ := strings.Cut(repo, ":")
	switch scheme {
	case "rest":
		if u, err := restURL(repo, nil); err == nil {
			host := strings.ToLower(u.Hostname())
			if p := u.Port(); p != "" && p != "80" && p != "443" {
				host = net.JoinHostPort(host, p)
			}
			return "rest:" + host + strings.TrimSuffix(u.Path, "/")
		}
	case "sftp":
		if t, err := sftpAddress(repo); err == nil {
			who := ""
			if !filepath.IsAbs(t.path) { // from the login's own folder
				who = t.user + "@"
			}
			return "sftp:" + who + strings.ToLower(t.host) + ":" + t.port + ":" + t.path
		}
	default:
		if bucket, prefix, ok := strings.Cut(strings.TrimPrefix(repo, scheme+":"), ":"); ok {
			return scheme + ":" + bucket + ":" + strings.Trim(path.Join("/", prefix), "/")
		}
	}
	return strings.TrimRight(domain.HideRepoLogin(repo), "/")
}
