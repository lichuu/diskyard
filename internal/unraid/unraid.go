// Package unraid reads an Unraid flash drive's config folder and types what
// it holds, so a diskyard install can pick up the shares and share users
// without anyone retyping them. The package is pure: it reads files and runs
// no commands.
package unraid

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// Config is everything read from an Unraid config folder.
type Config struct {
	// ServerName is the NAME setting of ident.cfg.
	ServerName string
	// Shares are the config folder's shares, sorted by name.
	Shares []Share
	// Users are the config folder's share users (passwd accounts with
	// UID >= 1000), sorted by name.
	Users []User
	// Notes are plain-language notes about anything the folder holds that
	// cannot be carried over.
	Notes []string
}

// Share is one shares/<name>.cfg, typed.
type Share struct {
	// Name is the share name; Unraid's client path for it is
	// /mnt/user/<name> (or /mnt/<pool>/<name> for a cache-only share).
	Name string
	// File is the .cfg file the share was read from.
	File string
	// Comment is shareComment.
	Comment string
	// SMBExport is shareExport: "e" exported, "eh" exported hidden,
	// "-" not exported.
	SMBExport ExportMode
	// SMBSecurity is shareSecurity: public, secure or private.
	SMBSecurity Security
	// SMBReadList and SMBWriteList are shareReadList and shareWriteList,
	// the comma-separated user lists.
	SMBReadList  []string
	SMBWriteList []string
	// NFSExport is shareExportNFS: "e" or "-" (Unraid has no hidden NFS
	// export); NFSSecurity is shareSecurityNFS; NFSFsid is
	// shareExportNFSFsid; NFSHosts is shareHostListNFS.
	NFSExport   ExportMode
	NFSSecurity NFSSecurity
	NFSFsid     int
	NFSHosts    []NFSClient
	// UseCache is shareUseCache and CachePool is shareCachePool: no (hard
	// disks only), yes (new files on the fast pool, moved to hard disks
	// later), prefer (kept on the fast pool, moved back there), only (fast
	// pool only).
	UseCache  CacheMode
	CachePool string
	// TimeMachine is shareFruit.
	TimeMachine bool
}

// ExportMode is an Unraid export setting: "e", "eh" or "-".
type ExportMode string

const (
	NotExported    ExportMode = "-"
	Exported       ExportMode = "e"
	ExportedHidden ExportMode = "eh"
)

// Security is shareSecurity: who may use the share over SMB.
type Security string

const (
	// SecurityPublic lets guests read and write.
	SecurityPublic Security = "public"
	// SecuritySecure lets guests read; shareWriteList users write.
	SecuritySecure Security = "secure"
	// SecurityPrivate lets only shareReadList read and shareWriteList write.
	SecurityPrivate Security = "private"
)

// NFSSecurity is shareSecurityNFS.
type NFSSecurity string

const (
	// NFSPublic exports to every computer, read and write.
	NFSPublic NFSSecurity = "public"
	// NFSSecure exports to every computer, read only.
	NFSSecure NFSSecurity = "secure"
	// NFSPrivate exports only to the shareHostListNFS hosts.
	NFSPrivate NFSSecurity = "private"
)

// CacheMode is shareUseCache.
type CacheMode string

const (
	CacheNo     CacheMode = "no"
	CacheYes    CacheMode = "yes"
	CachePrefer CacheMode = "prefer"
	CacheOnly   CacheMode = "only"
)

// NFSClient is one space-separated host(opts) entry of shareHostListNFS,
// in /etc/exports syntax.
type NFSClient struct {
	Host string
	Opts []string
}

// User is a share user from passwd, with whether smbpasswd holds a password
// for them.
type User struct {
	Name string
	UID  int
	// HasSMBPassword says smbpasswd holds a usable NT hash for this user.
	HasSMBPassword bool
}

// minShareUID is the lowest passwd UID Unraid gives a share user.
const minShareUID = 1000

// ntHashRe matches a 32-character NT hash.
var ntHashRe = regexp.MustCompile(`^[0-9A-Fa-f]{32}$`)

// Read reads an Unraid config folder: ident.cfg, passwd, smbpasswd and
// shares/*.cfg. Missing files are tolerated; the folder itself must exist.
func Read(dir string) (Config, error) {
	root, err := openFolder(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Config{}, fmt.Errorf("the Unraid config folder %s does not exist", dir)
		}
		return Config{}, fmt.Errorf("the Unraid config folder %s cannot be read: %w", dir, err)
	}
	defer root.Close()
	var cfg Config
	var notes []string
	note := func(format string, a ...any) {
		notes = append(notes, fmt.Sprintf(format, a...))
	}

	// ident.cfg holds the server name.
	if ident, err := readCfg(root, "ident.cfg"); err == nil {
		cfg.ServerName = ident["NAME"]
	} else if err != errNotExistOrUnreadable {
		note("ident.cfg could not be read: %v", err)
	}

	// passwd holds the share users: the accounts with UID >= 1000.
	users, allNames, err := readPasswd(root, "passwd")
	if err != nil {
		note("passwd could not be read: %v", err)
	}

	// smbpasswd holds each user's password hashes.
	hashes, err := readSMBPasswd(root, "smbpasswd")
	if err != nil {
		note("smbpasswd could not be read: %v", err)
	}
	for _, name := range slices.Sorted(maps.Keys(hashes)) {
		if !allNames[name] {
			note("smbpasswd has a password for %s, which passwd does not list; it is not imported", name)
		}
	}
	for i := range users {
		h, ok := hashes[users[i].Name]
		if !ok {
			continue
		}
		if ntHashRe.MatchString(h.NTHash) {
			users[i].HasSMBPassword = true
		} else {
			note("the stored password hash for %s is not 32 hex characters; a password must be set", users[i].Name)
		}
	}
	cfg.Users = users

	// shares/*.cfg holds each share.
	var names []string
	shares, err := root.OpenFile("shares", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err == nil {
		names, err = shares.Readdirnames(-1)
		shares.Close()
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		note("the shares folder could not be listed: %v", err)
	}
	sort.Strings(names)
	for _, name := range names {
		if !strings.HasSuffix(name, ".cfg") {
			continue
		}
		rel := filepath.Join("shares", name)
		text, err := readFile(root, rel)
		if err != nil {
			note("%s could not be read: %v", name, err)
			continue
		}
		k, problems := parseCfg(string(text))
		for _, p := range problems {
			note("%s: %s", name, p)
		}
		cfg.Shares = append(cfg.Shares, shareFromCfg(filepath.Join(dir, rel), k))
	}

	sort.Slice(cfg.Shares, func(i, j int) bool { return cfg.Shares[i].Name < cfg.Shares[j].Name })
	sort.Slice(cfg.Users, func(i, j int) bool { return cfg.Users[i].Name < cfg.Users[j].Name })
	cfg.Notes = notes
	return cfg, nil
}

// maxFileSize is far above any file Unraid keeps in its config folder.
const maxFileSize = 1 << 20

// openFolder is os.OpenRoot, which waits for a writer when dir is a named pipe.
func openFolder(dir string) (*os.Root, error) {
	if fi, err := os.Stat(dir); err == nil && !fi.IsDir() {
		return nil, &fs.PathError{Op: "open", Path: dir, Err: syscall.ENOTDIR}
	}
	return os.OpenRoot(dir)
}

// readFile reads one regular file of a config folder. The agent reads the
// folder as root, and others may be able to write to it, so a link that
// leaves the folder, a device, a pipe or an oversized file is refused.
func readFile(root *os.Root, name string) ([]byte, error) {
	// Non-blocking, so opening a pipe returns.
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxFileSize {
		return nil, fmt.Errorf("%s is larger than 1 MiB", name)
	}
	return b, nil
}

// ReadSMBPasswd reads an smbpasswd file, refusing what readFile refuses.
func ReadSMBPasswd(file string) ([]SMBPasswdEntry, error) {
	root, err := openFolder(filepath.Dir(file))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	text, err := readFile(root, filepath.Base(file))
	if err != nil {
		return nil, err
	}
	return ParseSMBPasswd(string(text)), nil
}

// errNotExistOrUnreadable marks a config file that is simply not there.
var errNotExistOrUnreadable = errors.New("not there")

func shareFromCfg(file string, k map[string]string) Share {
	s := Share{
		Name:         strings.TrimSuffix(filepath.Base(file), ".cfg"),
		File:         file,
		Comment:      k["shareComment"],
		SMBExport:    ExportMode(k["shareExport"]),
		SMBSecurity:  Security(k["shareSecurity"]),
		NFSExport:    ExportMode(k["shareExportNFS"]),
		NFSSecurity:  NFSSecurity(k["shareSecurityNFS"]),
		UseCache:     CacheMode(k["shareUseCache"]),
		CachePool:    k["shareCachePool"],
		TimeMachine:  k["shareFruit"] == "yes",
		SMBReadList:  splitList(k["shareReadList"]),
		SMBWriteList: splitList(k["shareWriteList"]),
	}
	if n, err := strconv.Atoi(k["shareExportNFSFsid"]); err == nil && n > 0 {
		s.NFSFsid = n
	}
	for _, tok := range strings.Fields(k["shareHostListNFS"]) {
		host, opts, _ := strings.Cut(tok, "(")
		host = strings.TrimSuffix(host, ")")
		if host == "" {
			continue
		}
		s.NFSHosts = append(s.NFSHosts, NFSClient{Host: host, Opts: splitList(strings.TrimSuffix(opts, ")"))})
	}
	return s
}

// splitList splits a comma-separated Unraid list, dropping empty entries.
func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// readCfg reads one KEY="value" config file. Unknown keys are kept; the
// caller ignores what it does not know.
func readCfg(root *os.Root, name string) (map[string]string, error) {
	text, err := readFile(root, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errNotExistOrUnreadable
		}
		return nil, err
	}
	k, _ := parseCfg(string(text))
	return k, nil
}

// parseCfg reads Unraid's KEY="value" lines: blank lines and '#' comments
// are skipped, CRLF is tolerated, a value may or may not be quoted, and a
// line without '=' is reported by number, never quoted, so the caller can
// note it. The last value of
// a repeated key wins.
func parseCfg(text string) (map[string]string, []string) {
	out := map[string]string{}
	var problems []string
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			problems = append(problems, fmt.Sprintf("line %d is not a KEY=value setting; it was ignored", i+1))
			continue
		}
		out[strings.TrimSpace(k)] = unquote(strings.TrimSpace(v))
	}
	return out, problems
}

// unquote strips one layer of matching double quotes, as Unraid writes them.
func unquote(v string) string {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return v[1 : len(v)-1]
	}
	return v
}

// readPasswd reads /etc/passwd-format lines and returns the share users
// (UID >= 1000) plus every account name, so a password for a system account
// can be told apart from one for an unknown account.
func readPasswd(root *os.Root, name string) ([]User, map[string]bool, error) {
	text, err := readFile(root, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var users []User
	names := map[string]bool{}
	for _, line := range strings.Split(string(text), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ":")
		if len(f) < 7 {
			continue // not a passwd line; nothing sensible to say about it
		}
		names[f[0]] = true
		uid, err := strconv.Atoi(f[2])
		if err != nil || uid < minShareUID {
			continue
		}
		users = append(users, User{Name: f[0], UID: uid})
	}
	return users, names, nil
}

// SMBPasswdEntry is one smbpasswd-format line:
// name:uid:LMHASH:NTHASH:[flags]:LCT-...
type SMBPasswdEntry struct {
	Name   string
	UID    int
	LMHash string
	NTHash string
	Flags  string
}

// ParseSMBPasswd parses smbpasswd-format text. Lines that are not
// name:uid:LMHASH:NTHASH:... are skipped.
func ParseSMBPasswd(text string) []SMBPasswdEntry {
	var out []SMBPasswdEntry
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ":")
		if len(f) < 4 {
			continue
		}
		e := SMBPasswdEntry{Name: f[0], LMHash: f[2], NTHash: f[3]}
		if len(f) >= 5 {
			e.Flags = f[4]
		}
		if uid, err := strconv.Atoi(f[1]); err == nil {
			e.UID = uid
		}
		out = append(out, e)
	}
	return out
}

// ValidNTHash says whether h is a 32-character NT hash, as smbpasswd
// stores it.
func ValidNTHash(h string) bool { return ntHashRe.MatchString(h) }

// readSMBPasswd returns the smbpasswd entries by user name.
func readSMBPasswd(root *os.Root, name string) (map[string]SMBPasswdEntry, error) {
	text, err := readFile(root, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	out := map[string]SMBPasswdEntry{}
	for _, e := range ParseSMBPasswd(string(text)) {
		// The importer uses the first matching line, even if its hash is invalid.
		if _, exists := out[e.Name]; !exists {
			out[e.Name] = e
		}
	}
	return out, nil
}
