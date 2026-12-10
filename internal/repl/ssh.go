package repl

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/model"
	"diskyard/internal/system"
)

// HostKey is one of a server's SSH host keys.
type HostKey struct {
	// Type is the key's algorithm, such as ssh-ed25519.
	Type string `json:"type"`
	// Key is the key in base64, as in known_hosts.
	Key string `json:"key"`
	// Fingerprint is SHA256:..., as ssh-keygen -l prints it.
	Fingerprint string `json:"fingerprint"`
}

// keyTypes are the host key types diskyard accepts, best first.
var keyTypes = []string{"ssh-ed25519", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521", "ssh-rsa"}

func keyRank(t string) int {
	for i, k := range keyTypes {
		if k == t {
			return i
		}
	}
	return -1
}

// ParseKey checks a key of that type in base64: it decodes, and the blob
// names the same type. It returns the key with its fingerprint.
func ParseKey(typ, b64 string) (HostKey, error) {
	if keyRank(typ) < 0 {
		return HostKey{}, fmt.Errorf("%q is not a host key type diskyard accepts", typ)
	}
	blob, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(blob) < 4 {
		return HostKey{}, errors.New("the key is not valid base64")
	}
	n := binary.BigEndian.Uint32(blob)
	if int(n) > len(blob)-4 || string(blob[4:4+n]) != typ {
		return HostKey{}, fmt.Errorf("the key does not hold a %s key", typ)
	}
	sum := sha256.Sum256(blob)
	return HostKey{Type: typ, Key: b64, Fingerprint: "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])}, nil
}

// Pattern is how known_hosts names a server: the host, or [host]:port for
// a port other than 22. Host names are kept in lower case.
func Pattern(host string, port int) string {
	host = strings.ToLower(host)
	if port == 0 || port == 22 {
		return host
	}
	return "[" + host + "]:" + strconv.Itoa(port)
}

// ParseKeyscan reads ssh-keyscan's output: lines of "HOST TYPE KEY";
// comments and anything else are skipped. Best key type first.
func ParseKeyscan(out string) []HostKey {
	var keys []HostKey
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || strings.HasPrefix(f[0], "#") {
			continue
		}
		k, err := ParseKey(f[1], f[2])
		if err != nil || seen[k.Fingerprint] {
			continue
		}
		seen[k.Fingerprint] = true
		keys = append(keys, k)
	}
	sort.SliceStable(keys, func(i, j int) bool { return keyRank(keys[i].Type) < keyRank(keys[j].Type) })
	return keys
}

// Scan asks a server for its host keys, best type first. An unreachable
// server is an error that says so.
func Scan(ctx context.Context, x Exec, host string, port int) ([]HostKey, error) {
	if err := model.ValidateReplHost(host); err != nil {
		return nil, err
	}
	if err := model.ValidatePort(port); err != nil {
		return nil, err
	}
	out, err := x.Output(ctx, Keyscan(host, port), 30*time.Second)
	if err != nil {
		return nil, err
	}
	keys := ParseKeyscan(out.Stdout)
	if len(keys) == 0 {
		where := Pattern(host, port)
		return nil, fmt.Errorf("%s did not answer with an SSH host key: it cannot be reached from this server, or nothing listens for SSH on that port. Check the address and port, and that sshd runs there.", where)
	}
	return keys, nil
}

// knownLine is one line of known_hosts.
type knownLine struct {
	pattern string
	key     HostKey
	raw     string
}

func readKnown(k Keys) ([]knownLine, error) {
	data, err := os.ReadFile(k.KnownHosts())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []knownLine
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || strings.HasPrefix(f[0], "#") {
			continue
		}
		key, err := ParseKey(f[1], f[2])
		if err != nil {
			continue
		}
		out = append(out, knownLine{pattern: f[0], key: key, raw: line})
	}
	return out, nil
}

// Trusted lists the host keys trusted for a server.
func Trusted(k Keys, host string, port int) ([]HostKey, error) {
	lines, err := readKnown(k)
	if err != nil {
		return nil, err
	}
	p := Pattern(host, port)
	var out []HostKey
	for _, l := range lines {
		if l.pattern == p {
			out = append(out, l.key)
		}
	}
	return out, nil
}

// TrustedServer is one server in known_hosts.
type TrustedServer struct {
	Pattern string    `json:"server"`
	Keys    []HostKey `json:"keys"`
}

// TrustedAll lists every server diskyard trusts.
func TrustedAll(k Keys) ([]TrustedServer, error) {
	lines, err := readKnown(k)
	if err != nil {
		return nil, err
	}
	out := []TrustedServer{}
	at := map[string]int{}
	for _, l := range lines {
		i, ok := at[l.pattern]
		if !ok {
			i = len(out)
			at[l.pattern] = i
			out = append(out, TrustedServer{Pattern: l.pattern})
		}
		out[i].Keys = append(out[i].Keys, l.key)
	}
	return out, nil
}

// Trust stores key as the one host key of a server, replacing any it had:
// what the admin confirmed by its fingerprint. The file is diskyard's own,
// written atomically, mode 0600.
func Trust(k Keys, host string, port int, key HostKey) error {
	if err := model.ValidateReplHost(host); err != nil {
		return err
	}
	if _, err := ParseKey(key.Type, key.Key); err != nil {
		return err
	}
	lines, err := readKnown(k)
	if err != nil {
		return err
	}
	p := Pattern(host, port)
	var b strings.Builder
	for _, l := range lines {
		if l.pattern != p {
			b.WriteString(l.pattern + " " + l.key.Type + " " + l.key.Key + "\n")
		}
	}
	b.WriteString(p + " " + key.Type + " " + key.Key + "\n")
	if err := os.MkdirAll(k.Dir, 0o700); err != nil {
		return err
	}
	return fileutil.WriteAtomic(k.KnownHosts(), []byte(b.String()), 0o600)
}

// Forget removes a server's host keys.
func Forget(k Keys, host string, port int) error {
	lines, err := readKnown(k)
	if err != nil {
		return err
	}
	p := Pattern(host, port)
	var b strings.Builder
	found := false
	for _, l := range lines {
		if l.pattern == p {
			found = true
			continue
		}
		b.WriteString(l.pattern + " " + l.key.Type + " " + l.key.Key + "\n")
	}
	if !found {
		return nil
	}
	return fileutil.WriteAtomic(k.KnownHosts(), []byte(b.String()), 0o600)
}

// PublicKey reads diskyard's public key; "" when there is none yet.
func PublicKey(k Keys) (string, error) {
	data, err := os.ReadFile(k.Public())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(data))
	f := strings.Fields(line)
	if len(f) < 2 {
		return "", fmt.Errorf("%s is damaged", k.Public())
	}
	if _, err := ParseKey(f[0], f[1]); err != nil {
		return "", fmt.Errorf("%s is damaged: %v", k.Public(), err)
	}
	return f[0] + " " + f[1] + " " + KeyComment, nil
}

// EnsureKey makes diskyard's key pair with ssh-keygen if there is none,
// and returns the public key. The private key is mode 0600 in the secrets
// directory (0700); diskyard never touches root's ~/.ssh.
func EnsureKey(ctx context.Context, x Exec, k Keys) (pub string, made bool, err error) {
	if pub, err := PublicKey(k); err != nil || pub != "" {
		return pub, false, err
	}
	if err := os.MkdirAll(k.Dir, 0o700); err != nil {
		return "", false, err
	}
	if err := os.Chmod(k.Dir, 0o700); err != nil {
		return "", false, err
	}
	if _, err := os.Lstat(k.Private()); err == nil {
		return "", false, fmt.Errorf("%s exists without its public key %s; remove it, and diskyard makes a new pair", k.Private(), k.Public())
	}
	out, err := x.Output(ctx, Keygen(k), time.Minute)
	if err != nil {
		return "", false, err
	}
	if out.Code != 0 {
		return "", false, fmt.Errorf("ssh-keygen failed: %s", firstLine(out.Stderr, out.Code))
	}
	if err := os.Chmod(k.Private(), 0o600); err != nil {
		return "", false, err
	}
	pub, err = PublicKey(k)
	if err == nil && pub == "" {
		err = errors.New("ssh-keygen made no public key")
	}
	return pub, err == nil, err
}

// firstLine is the first line of a tool's message, or its exit status.
func firstLine(s string, code int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "exit status " + strconv.Itoa(code)
	}
	lines := strings.Split(s, "\n")
	var keep []string
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "@@@") {
			keep = append(keep, l)
		}
		if len(keep) == 3 {
			break
		}
	}
	return strings.Join(keep, " ")
}

// SSHFailure words an ssh that ended with exit status 255 (ssh's own
// failure, not the far command's), in a sentence that says what to do.
// trusted says whether known_hosts has a key for the server.
func SSHFailure(t system.ReplicationTarget, stderr string, trusted bool) string {
	server := t.Server()
	low := strings.ToLower(stderr)
	switch {
	case strings.Contains(low, "remote host identification has changed") ||
		strings.Contains(low, "host key verification failed") && trusted:
		return fmt.Sprintf("The host key of %s has changed since it was trusted, so diskyard did not connect. Either that server was reinstalled or its SSH keys were replaced, or something between the two servers is pretending to be it. Check the key on %s itself (ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub, run there), and only if it is the one shown, trust the server again on the page or with \"diskyard replicate trust %s\".", server, t.Host, t.Host)
	case strings.Contains(low, "host key verification failed") || strings.Contains(low, "host key is known"):
		return fmt.Sprintf("%s is not trusted yet, so diskyard did not connect. Check its host key and trust it on the page, or with \"diskyard replicate trust %s\".", server, t.Host)
	case strings.Contains(low, "permission denied"):
		return fmt.Sprintf("%s refused diskyard's key for the account %s. Add diskyard's public key to ~%s/.ssh/authorized_keys there, as the set-up steps show.", server, t.User, t.User)
	case strings.Contains(low, "could not resolve hostname") || strings.Contains(low, "name or service not known") || strings.Contains(low, "temporary failure in name resolution"):
		return fmt.Sprintf("The name %s could not be looked up from this server. Check the address.", t.Host)
	case strings.Contains(low, "connection refused"):
		return fmt.Sprintf("%s refused the connection: nothing listens for SSH on port %d there. Check that sshd runs and the port is right.", server, t.SSHPort())
	case strings.Contains(low, "timed out") || strings.Contains(low, "no route to host") || strings.Contains(low, "network is unreachable") || strings.Contains(low, "connection closed") || strings.Contains(low, "broken pipe"):
		return fmt.Sprintf("%s could not be reached from this server (%s). Check that it is on and that the network between the two servers is up; the next run tries again.", server, firstLine(stderr, 255))
	}
	return fmt.Sprintf("ssh to %s failed: %s.", server, strings.TrimSuffix(firstLine(stderr, 255), "."))
}
