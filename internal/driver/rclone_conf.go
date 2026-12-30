package driver

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"diskyard/internal/domain"
)

// Diskyard keeps its rclone remotes in one INI file it reads and writes
// itself, so secrets never pass through a command line (where any local
// user could read them in /proc) and editing a remote keeps the secrets
// that were not retyped.

// RcloneConfigPath is Diskyard's own rclone config.
const RcloneConfigPath = "/etc/diskyard/rclone.conf"

// RootRcloneConfigPaths are where `rclone config`, run as root, keeps its
// remotes: the current location first, then the one before rclone 1.39.
var RootRcloneConfigPaths = []string{"/root/.config/rclone/rclone.conf", "/root/.rclone.conf"}

var rcloneConfMu sync.Mutex

// sftpKnownHosts holds the SSH host keys trusted on the web page
// (jobs.DefaultKnownHostsPath). Without known_hosts_file rclone accepts any
// server, and sends it the password.
const sftpKnownHosts = "/var/lib/diskyard/known_hosts"

// checkSFTPHost has rclone check the remote's server, unless the remote names
// a file of its own or runs ssh itself.
func checkSFTPHost(s *rcloneSection) {
	if s.get("type") == "sftp" && s.get("known_hosts_file") == "" && s.get("ssh") == "" {
		s.set("known_hosts_file", sftpKnownHosts)
	}
}

type rcloneSection struct {
	name string
	keys []string
	vals map[string]string
}

func (s *rcloneSection) get(k string) string { return s.vals[k] }

func (s *rcloneSection) set(k, v string) {
	if _, ok := s.vals[k]; !ok {
		s.keys = append(s.keys, k)
	}
	s.vals[k] = v
}

type rcloneConf struct {
	sections []*rcloneSection
}

func (c *rcloneConf) find(name string) *rcloneSection {
	for _, s := range c.sections {
		if s.name == name {
			return s
		}
	}
	return nil
}

func (c *rcloneConf) remove(name string) bool {
	for i, s := range c.sections {
		if s.name == name {
			c.sections = append(c.sections[:i], c.sections[i+1:]...)
			return true
		}
	}
	return false
}

// put replaces the section of the same name in place, or appends it.
func (c *rcloneConf) put(sec *rcloneSection) {
	for i, s := range c.sections {
		if s.name == sec.name {
			c.sections[i] = sec
			return
		}
	}
	c.sections = append(c.sections, sec)
}

// parseRcloneConf reads rclone's INI format: [name] headers and key = value
// lines; '#' and ';' start comments.
func parseRcloneConf(data []byte) (*rcloneConf, error) {
	conf := &rcloneConf{}
	var cur *rcloneSection
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			cur = &rcloneSection{name: strings.TrimSpace(line[1 : len(line)-1]), vals: map[string]string{}}
			conf.sections = append(conf.sections, cur)
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || cur == nil {
			return nil, fmt.Errorf("rclone config line %d is not key = value inside a [remote]", n)
		}
		cur.set(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	return conf, sc.Err()
}

func (c *rcloneConf) marshal() []byte {
	var b bytes.Buffer
	for i, s := range c.sections {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[%s]\n", s.name)
		for _, k := range s.keys {
			fmt.Fprintf(&b, "%s = %s\n", k, s.vals[k])
		}
	}
	return b.Bytes()
}

func readRcloneConf(path string) (*rcloneConf, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &rcloneConf{}, nil
	}
	if err != nil {
		return nil, err
	}
	return parseRcloneConf(data)
}

func writeRcloneConf(path string, c *rcloneConf) error {
	if err := refuseNixManaged(path); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".rclone.conf-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(c.marshal()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return renameSynced(tmp.Name(), path)
}

// rcloneObscureKey is the fixed key rclone obscures config passwords with
// (rclone fs/config/obscure). Obscuring is not encryption: it only keeps a
// password from being read at a glance, and rclone requires it for its
// password options.
var rcloneObscureKey = []byte{
	0x9c, 0x93, 0x5b, 0x48, 0x73, 0x0a, 0x55, 0x4d,
	0x6b, 0xfd, 0x7c, 0x63, 0xc8, 0x86, 0xa9, 0x2b,
	0xd3, 0x90, 0x19, 0x8e, 0xb8, 0x12, 0x8a, 0xfb,
	0xf4, 0xde, 0x16, 0x2b, 0x8b, 0x95, 0xf6, 0x38,
}

// RcloneObscure obscures a password the way `rclone obscure` does.
func RcloneObscure(plain string) (string, error) {
	block, err := aes.NewCipher(rcloneObscureKey)
	if err != nil {
		return "", err
	}
	out := make([]byte, aes.BlockSize+len(plain))
	iv := out[:aes.BlockSize]
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	cipher.NewCTR(block, iv).XORKeyStream(out[aes.BlockSize:], []byte(plain))
	return base64.RawURLEncoding.EncodeToString(out), nil
}

// rcloneReveal undoes RcloneObscure.
func rcloneReveal(obscured string) (string, error) {
	data, err := base64.RawURLEncoding.DecodeString(obscured)
	if err != nil {
		return "", err
	}
	if len(data) < aes.BlockSize {
		return "", errors.New("obscured value too short")
	}
	block, err := aes.NewCipher(rcloneObscureKey)
	if err != nil {
		return "", err
	}
	out := make([]byte, len(data)-aes.BlockSize)
	cipher.NewCTR(block, data[:aes.BlockSize]).XORKeyStream(out, data[aes.BlockSize:])
	return string(out), nil
}

// rcloneSecretKeys are config keys that hold credentials in remote types
// the page does not manage (OAuth tokens, crypt passwords, ...).
func rcloneLooksSecret(key string) bool {
	k := strings.ToLower(key)
	for _, w := range []string{"pass", "secret", "token", "key", "password2", "sas_url", "service_account"} {
		if strings.Contains(k, w) && k != "key_file" && k != "access_key_id" {
			return true
		}
	}
	return false
}

// remoteFromSection describes a remote without any secret value.
func remoteFromSection(s *rcloneSection) domain.CloudRemote {
	provider := s.get("type")
	r := domain.CloudRemote{Name: s.name, Provider: provider, Options: map[string]string{}}
	fields, managed := domain.CloudProviderFields[provider]
	r.Managed = managed
	if managed {
		for _, f := range fields {
			v := s.get(f.Key)
			if v == "" {
				continue
			}
			if f.Secret {
				r.SecretsSet = append(r.SecretsSet, f.Key)
			} else {
				r.Options[f.Key] = v
			}
		}
	} else {
		for _, k := range s.keys {
			if k == "type" || s.vals[k] == "" {
				continue
			}
			if rcloneLooksSecret(k) {
				r.SecretsSet = append(r.SecretsSet, k)
			} else {
				r.Options[k] = s.vals[k]
			}
		}
	}
	r.HasSecret = len(r.SecretsSet) > 0
	r.Endpoint = r.Options["endpoint"]
	if r.Endpoint == "" {
		r.Endpoint = r.Options["url"]
	}
	if r.Endpoint == "" {
		r.Endpoint = r.Options["host"]
	}
	r.Region = r.Options["region"]
	if len(r.Options) == 0 {
		r.Options = nil
	}
	return r
}

// ReadRcloneRemotes lists the remotes in an rclone config, without secrets.
func ReadRcloneRemotes(path string) ([]domain.CloudRemote, error) {
	conf, err := readRcloneConf(path)
	if err != nil {
		return nil, err
	}
	out := make([]domain.CloudRemote, 0, len(conf.sections))
	for _, s := range conf.sections {
		out = append(out, remoteFromSection(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// saveManagedRemote writes a remote the page manages into the config at
// path. A secret field absent from secrets keeps its stored value.
func saveManagedRemote(path string, remote domain.CloudRemote, secrets map[string]string) error {
	remote = domain.NormalizeCloudRemote(remote)
	rcloneConfMu.Lock()
	defer rcloneConfMu.Unlock()
	conf, err := readRcloneConf(path)
	if err != nil {
		return err
	}
	old := conf.find(remote.Name)
	var stored []string
	if old != nil {
		if t := old.get("type"); t != remote.Provider {
			return fmt.Errorf("remote %q already exists as a %s remote; choose another name or remove it first", remote.Name, t)
		}
		for _, f := range domain.CloudProviderFields[remote.Provider] {
			if f.Secret && old.get(f.Key) != "" {
				stored = append(stored, f.Key)
			}
		}
	}
	if err := domain.ValidateCloudRemote(remote, secrets, stored); err != nil {
		return err
	}
	sec := &rcloneSection{name: remote.Name, vals: map[string]string{}}
	sec.set("type", remote.Provider)
	for _, f := range domain.CloudProviderFields[remote.Provider] {
		if !f.Secret {
			if v := remote.Options[f.Key]; v != "" {
				sec.set(f.Key, v)
			}
			continue
		}
		v, typed := secrets[f.Key]
		if !typed || v == "" {
			if old != nil && old.get(f.Key) != "" {
				sec.set(f.Key, old.get(f.Key))
			}
			continue
		}
		switch {
		case f.Obscure:
			ob, err := RcloneObscure(v)
			if err != nil {
				return err
			}
			v = ob
		case f.Multiline:
			// rclone reads a PEM key from one line with \n escapes.
			v = strings.ReplaceAll(strings.TrimSpace(strings.ReplaceAll(v, "\r\n", "\n")), "\n", `\n`)
		}
		sec.set(f.Key, v)
	}
	if old != nil {
		// Keep options the page does not show (storage_class, acl, ...),
		// set with rclone config or by an import.
		for _, k := range old.keys {
			if _, shown := domain.RemoteFieldFor(remote.Provider, k); !shown && k != "type" && sec.get(k) == "" {
				sec.set(k, old.get(k))
			}
		}
	}
	if remote.Provider == "s3" && sec.get("env_auth") == "" {
		sec.set("env_auth", "false")
	}
	checkSFTPHost(sec)
	conf.put(sec)
	return writeRcloneConf(path, conf)
}

func deleteRcloneRemote(path, name string) error {
	rcloneConfMu.Lock()
	defer rcloneConfMu.Unlock()
	conf, err := readRcloneConf(path)
	if err != nil {
		return err
	}
	if !conf.remove(name) {
		return fmt.Errorf("remote %q not found", name)
	}
	return writeRcloneConf(path, conf)
}

// rcloneWrapped names the remotes a wrapping remote (crypt, alias, union,
// chunker, compress, hasher, combine) stores its data in.
func rcloneWrapped(s *rcloneSection) []string {
	var refs []string
	add := func(spec string) {
		spec = strings.TrimSpace(spec)
		if name, _, ok := strings.Cut(spec, ":"); ok && name != "" && !strings.ContainsAny(name, "/\\") {
			refs = append(refs, name)
		}
	}
	add(s.get("remote"))
	for _, k := range []string{"upstreams"} {
		for _, f := range strings.Fields(s.get(k)) {
			add(f)
		}
	}
	return refs
}

// ImportRcloneRemotes copies the named remotes from the rclone config at
// src into the one at dst, together with every remote they wrap. A remote
// dst already has is never replaced. It returns the names copied.
func ImportRcloneRemotes(src, dst string, names []string) ([]string, error) {
	rcloneConfMu.Lock()
	defer rcloneConfMu.Unlock()
	from, err := readRcloneConf(src)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", src, err)
	}
	to, err := readRcloneConf(dst)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dst, err)
	}
	var copied []string
	seen := map[string]bool{}
	var visit func(name string, requested bool) error
	visit = func(name string, requested bool) error {
		if seen[name] {
			return nil
		}
		seen[name] = true
		if !domain.RemoteNameRe.MatchString(name) {
			return fmt.Errorf("invalid remote name %q", name)
		}
		if to.find(name) != nil {
			if requested {
				return fmt.Errorf("Diskyard already has a remote named %q", name)
			}
			return nil
		}
		s := from.find(name)
		if s == nil {
			return fmt.Errorf("remote %q is not in %s", name, src)
		}
		checkSFTPHost(s)
		to.put(s)
		copied = append(copied, name)
		for _, ref := range rcloneWrapped(s) {
			if err := visit(ref, false); err != nil {
				return fmt.Errorf("remote %q wraps %q: %w", name, ref, err)
			}
		}
		return nil
	}
	for _, n := range names {
		if err := visit(n, true); err != nil {
			return nil, err
		}
	}
	if len(copied) == 0 {
		return nil, nil
	}
	if err := writeRcloneConf(dst, to); err != nil {
		return nil, err
	}
	return copied, nil
}

// rootRcloneConfig is root's own rclone config, or "" when there is none.
func rootRcloneConfig() string {
	for _, p := range RootRcloneConfigPaths {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

// RcloneRemoteSection is one remote to add to an rclone config, key by
// key, values exactly as rclone stores them.
type RcloneRemoteSection struct {
	Name string
	Keys []string
	Vals map[string]string
}

// AddRcloneRemotes adds remotes to the rclone config at path, skipping any
// it already has (the user's own edits win). It returns the names added.
func AddRcloneRemotes(path string, remotes []RcloneRemoteSection) ([]string, error) {
	rcloneConfMu.Lock()
	defer rcloneConfMu.Unlock()
	conf, err := readRcloneConf(path)
	if err != nil {
		return nil, err
	}
	var added []string
	for _, r := range remotes {
		if !domain.RemoteNameRe.MatchString(r.Name) {
			return nil, fmt.Errorf("invalid remote name %q", r.Name)
		}
		if conf.find(r.Name) != nil {
			continue
		}
		sec := &rcloneSection{name: r.Name, vals: map[string]string{}}
		for _, k := range r.Keys {
			v := r.Vals[k]
			if strings.ContainsAny(k+v, "\r\n\x00") || strings.ContainsAny(k, "=[] ") {
				return nil, fmt.Errorf("remote %q: invalid setting %q", r.Name, k)
			}
			sec.set(k, v)
		}
		conf.put(sec)
		added = append(added, r.Name)
	}
	if len(added) == 0 {
		return nil, nil
	}
	return added, writeRcloneConf(path, conf)
}

// RcloneRemoteNames lists the remotes in the rclone config at path.
func RcloneRemoteNames(path string) (map[string]string, error) {
	conf, err := readRcloneConf(path)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, s := range conf.sections {
		out[s.name] = s.get("type")
	}
	return out, nil
}
