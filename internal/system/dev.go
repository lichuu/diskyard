package system

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"diskyard/internal/alert"
)

// DevRunner stands in for the real tools so diskyard can run, and be tested,
// without Samba, NFS or root. It keeps a small fake account database and
// records the commands it was asked to run.
type DevRunner struct {
	mu sync.Mutex
	// File, when set, is where the fake accounts live. It is read on every
	// command and written atomically after every change, so separate
	// processes on one dev directory (serve --dev and the command line)
	// agree, as they would through /etc/passwd.
	File string
	// ServicesFile, when set and present, maps a systemd unit to what
	// "systemctl is-active" prints for it, overriding Units; it is read on
	// every use. A unit mapped to "" or "missing" does not exist, and a
	// service none of whose units exist counts as not installed.
	ServicesFile string
	// Accounts maps a system account name to its entry. With File set it
	// is only a copy of the file as of the last command.
	Accounts map[string]DevAccount
	// Fail makes the named tool exit non-zero with this text on stderr.
	Fail map[string]string
	// Missing lists tools to report as not installed.
	Missing map[string]bool
	// Groups maps a system group name to its gid, and Members a group to
	// the accounts listed in it (besides those whose primary group it is).
	Groups  map[string]int
	Members map[string][]string
	// Units maps a systemd unit that exists to what is-active prints for it.
	// Units not listed do not exist.
	Units map[string]string
	// FakeDir, when set, holds the files the read-only status tools are
	// answered from (see fakeTools). Without it they are not installed.
	FakeDir string
	// RepoNames maps "<tool> <repository>" to the backup name whose file
	// in FakeDir answers for it.
	RepoNames map[string]string
	// ResticPace is how long the fake restic takes per file it restores
	// (devrestic.go), so a restore on the fake host can be watched and
	// stopped; zero restores at once.
	ResticPace time.Duration
	// RclonePace is how long the fake rclone takes per file it copies
	// (devrclone.go), so a mirror run can be watched and stopped.
	RclonePace time.Duration
	// Calls holds the most recent commands, at most maxCalls, so a long
	// running demo does not grow without bound. Arguments only: a password
	// goes on stdin and is never recorded.
	Calls []string
}

const maxCalls = 1000

type DevAccount struct {
	UID     int    `json:"uid"`
	Comment string `json:"comment"`
	Samba   bool   `json:"samba"`
}

// NewDevRunner returns a fake host with only the built-in accounts. Use
// LoadDevRunner to persist the accounts in a file.
func NewDevRunner() *DevRunner {
	r := &DevRunner{Accounts: builtinAccounts(),
		// users is the group useradd puts share users in; root and nogroup
		// are the groups of the two built-in accounts. family is a group
		// for folder permissions to offer.
		Groups:  map[string]int{"root": 0, "users": 100, "nogroup": 65534, "family": 1100},
		Members: map[string][]string{"family": {"alice", "bob"}},
		Units:   map[string]string{"smbd": "active", "nfs-server": "active"}}
	return r
}

func builtinAccounts() map[string]DevAccount {
	return map[string]DevAccount{
		"root":   {UID: 0, Comment: "root"},
		"nobody": {UID: 65534, Comment: "nobody"},
	}
}

// LoadDevRunner returns a fake host whose accounts live in file. A missing
// file starts fresh; a damaged one is an error rather than a silent reset.
// The file is checked here so a damaged one stops startup, and read again on
// every command.
func LoadDevRunner(file string) (*DevRunner, error) {
	r := NewDevRunner()
	r.File = file
	accounts, err := loadAccounts(file)
	if err != nil {
		return nil, err
	}
	r.Accounts = accounts
	return r, nil
}

// loadAccounts reads the accounts file over the built-in accounts.
func loadAccounts(file string) (map[string]DevAccount, error) {
	accounts := builtinAccounts()
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return accounts, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &accounts); err != nil {
		return nil, fmt.Errorf("dev accounts file %s is damaged: %w", file, err)
	}
	return accounts, nil
}

// ResetAccounts replaces the fake accounts with the built-in ones plus users,
// each a share user created by diskyard, with uids from 1001 in the order
// given. Demo mode uses it to put its sample users back.
func (r *DevRunner) ResetAccounts(users ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	accounts := builtinAccounts()
	for i, u := range users {
		accounts[u] = DevAccount{UID: 1001 + i, Comment: managedComment, Samba: true}
	}
	r.Accounts = accounts
	return r.save()
}

// units returns the systemd units that exist and what is-active prints for
// each, and whether they came from ServicesFile.
func (r *DevRunner) units() (map[string]string, bool, error) {
	if r.ServicesFile == "" {
		return r.Units, false, nil
	}
	data, err := os.ReadFile(r.ServicesFile)
	if errors.Is(err, os.ErrNotExist) {
		return r.Units, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	var file map[string]string
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, true, fmt.Errorf("dev services file %s is damaged: %w", r.ServicesFile, err)
	}
	units := map[string]string{}
	for u, v := range r.Units {
		units[u] = v
	}
	for u, v := range file {
		if v == "" || v == "missing" {
			delete(units, u)
		} else {
			units[u] = v
		}
	}
	return units, true, nil
}

// serviceTools are the tools that come with each service, so a service the
// services file removes is not installed either.
var serviceTools = map[string][]string{
	"testparm": sambaUnits, "smbcontrol": sambaUnits, "pdbedit": sambaUnits, "smbpasswd": sambaUnits,
	"exportfs": nfsUnits,
}

func (r *DevRunner) save() error {
	if r.File == "" {
		return nil
	}
	data, err := json.MarshalIndent(r.Accounts, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(r.File, data, 0o600)
}

// saved turns a failure to persist the fake accounts into a failed command,
// as a real tool that could not write /etc/passwd would fail.
func (r *DevRunner) saved() (Result, error) {
	if err := r.save(); err != nil {
		return Result{Stderr: "cannot save dev accounts: " + err.Error(), Code: 1}, nil
	}
	return Result{}, nil
}

func (r *DevRunner) Has(tool string) bool {
	if !allowedTools[tool] || r.Missing[tool] {
		return false
	}
	if _, ok := fakeTools[tool]; ok {
		return r.hasFake(tool)
	}
	svc, ok := serviceTools[tool]
	if !ok {
		return true
	}
	// A damaged services file is reported by systemctl; the tools stay.
	units, fromFile, err := r.units()
	if err != nil || !fromFile {
		return true
	}
	for _, u := range svc {
		if _, ok := units[u]; ok {
			return true
		}
	}
	return false
}

func (r *DevRunner) nextUID() int {
	uid := 1000
	for _, a := range r.Accounts {
		if a.UID >= uid && a.UID < 60000 {
			uid = a.UID + 1
		}
	}
	return uid
}

func (r *DevRunner) Run(_ context.Context, tool string, args []string, stdin string) (Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.Has(tool) {
		return Result{}, fmt.Errorf("%s is not installed", tool)
	}
	if err := argsAllowed(tool, args); err != nil {
		return Result{}, err
	}
	r.record(tool, args)
	if msg, ok := r.Fail[tool]; ok {
		return Result{Stderr: msg, Code: 1}, nil
	}
	if _, ok := fakeTools[tool]; ok {
		return r.runFake(tool, args)
	}
	if r.File != "" {
		accounts, err := loadAccounts(r.File)
		if err != nil {
			return Result{Stderr: "cannot read dev accounts: " + err.Error(), Code: 1}, nil
		}
		r.Accounts = accounts
	}
	last := ""
	if len(args) > 0 {
		last = args[len(args)-1]
	}
	switch tool {
	case "getent":
		// A key that is a number looks the id up, as getent does; no key
		// lists the whole database.
		if len(args) > 0 && args[0] == "group" {
			line := func(name string) string {
				return fmt.Sprintf("%s:x:%d:%s\n", name, r.Groups[name], strings.Join(r.Members[name], ","))
			}
			if len(args) == 1 {
				names := make([]string, 0, len(r.Groups))
				for n := range r.Groups {
					names = append(names, n)
				}
				sort.Strings(names)
				var b strings.Builder
				for _, n := range names {
					b.WriteString(line(n))
				}
				return Result{Stdout: b.String()}, nil
			}
			for n, gid := range r.Groups {
				if fmt.Sprint(gid) == last {
					return Result{Stdout: line(n)}, nil
				}
			}
			if _, ok := r.Groups[last]; !ok {
				return Result{Code: 2}, nil
			}
			return Result{Stdout: line(last)}, nil
		}
		if len(args) == 1 && args[0] == "passwd" {
			names := make([]string, 0, len(r.Accounts))
			for n := range r.Accounts {
				names = append(names, n)
			}
			sort.Strings(names)
			var b strings.Builder
			for _, n := range names {
				gid := 100
				if r.Accounts[n].UID == 0 {
					gid = 0
				}
				fmt.Fprintf(&b, "%s:x:%d:%d:%s:/nonexistent:/usr/sbin/nologin\n", n, r.Accounts[n].UID, gid, r.Accounts[n].Comment)
			}
			return Result{Stdout: b.String()}, nil
		}
		for n, a := range r.Accounts {
			if fmt.Sprint(a.UID) == last {
				last = n
				break
			}
		}
		a, ok := r.Accounts[last]
		if !ok {
			return Result{Code: 2}, nil
		}
		gid := 100
		if a.UID == 0 {
			gid = 0
		}
		return Result{Stdout: fmt.Sprintf("%s:x:%d:%d:%s:/nonexistent:/usr/sbin/nologin\n", last, a.UID, gid, a.Comment)}, nil
	case "pdbedit":
		var names []string
		for n, a := range r.Accounts {
			if a.Samba {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		var b strings.Builder
		for _, n := range names {
			fmt.Fprintf(&b, "%s:%d:%s\n", n, r.Accounts[n].UID, r.Accounts[n].Comment)
		}
		return Result{Stdout: b.String()}, nil
	case "useradd":
		if _, ok := r.Accounts[last]; ok {
			return Result{Stderr: "useradd: user '" + last + "' already exists", Code: 9}, nil
		}
		comment := ""
		for i, a := range args {
			if a == "--comment" && i+1 < len(args) {
				comment = args[i+1]
			}
		}
		r.Accounts[last] = DevAccount{UID: r.nextUID(), Comment: comment}
		return r.saved()
	case "userdel":
		delete(r.Accounts, last)
		return r.saved()
	case "smbpasswd":
		a, ok := r.Accounts[last]
		if !ok {
			return Result{Stderr: "Failed to find entry for user " + last, Code: 1}, nil
		}
		a.Samba = !(len(args) > 0 && args[0] == "-x")
		r.Accounts[last] = a
		return r.saved()
	case "testparm":
		// The import reads smb.conf through testparm -s on a private copy
		// named smb.conf; the fake host answers from testparm-smb.conf.txt.
		if len(args) == 2 && args[0] == "-s" && filepath.Base(args[1]) == "smb.conf" && r.FakeDir != "" {
			res, _, err := r.fakeFile("testparm-smb.conf.txt")
			return res, err
		}
	case "systemctl":
		units, _, err := r.units()
		if err != nil {
			return Result{Stderr: err.Error(), Code: 1}, nil
		}
		value, ok := units[last]
		state, enabled, _ := strings.Cut(value, ",")
		if enabled == "" {
			enabled = "enabled"
		}
		switch {
		case len(args) > 0 && args[0] == "show":
			if !ok {
				return Result{Stdout: "not-found\n"}, nil
			}
			return Result{Stdout: "loaded\n"}, nil
		case len(args) > 0 && args[0] == "is-enabled":
			if !ok {
				return Result{Stderr: "Failed to get unit file state for " + last + ".service: No such file or directory", Code: 1}, nil
			}
			code := 0
			if enabled != "enabled" && enabled != "static" {
				code = 1
			}
			return Result{Stdout: enabled + "\n", Code: code}, nil
		case len(args) > 0 && args[0] == "enable":
			switch {
			case !ok:
				return Result{Stderr: "Failed to enable unit: Unit file " + last + ".service does not exist.", Code: 1}, nil
			case strings.HasPrefix(enabled, "masked"):
				return Result{Stderr: "Failed to enable unit: Unit file /etc/systemd/system/" + last + ".service is masked.", Code: 1}, nil
			}
			if err := r.setUnit(last, "active"); err != nil {
				return Result{Stderr: err.Error(), Code: 1}, nil
			}
			return Result{}, nil
		case len(args) > 0 && (args[0] == "start" || args[0] == "stop"):
			// A backup job's or pool operation's unit: started or
			// stopped, as far as the fake host goes.
			if !ok {
				return Result{Stderr: "Failed to " + args[0] + " " + last + ": Unit " + last + " not found.", Code: 5}, nil
			}
			return Result{}, nil
		case !ok:
			return Result{Stdout: "inactive\n", Code: 4}, nil
		case state != "active":
			return Result{Stdout: state + "\n", Code: 3}, nil
		}
		return Result{Stdout: "active\n"}, nil
	}
	return Result{}, nil
}

// setUnit records what a unit now is, in the services file when there is
// one, so every process on the fake host sees it. Called with r.mu held.
func (r *DevRunner) setUnit(unit, value string) error {
	if r.ServicesFile == "" {
		r.Units[unit] = value
		return nil
	}
	file := map[string]string{}
	data, err := os.ReadFile(r.ServicesFile)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &file); err != nil {
			return fmt.Errorf("dev services file %s is damaged: %w", r.ServicesFile, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	file[unit] = value
	out, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(r.ServicesFile, out, 0o644)
}

// backupTool is the program each kind of backup is read with.
var backupTool = map[string]string{BackupRestic: "restic", BackupBorg: "borg", BackupPBS: "proxmox-backup-client", BackupKopia: "kopia"}

// loadDevBackups reads the fake host's backups.json, the "backups" block of
// a config on its own, checked as strictly. A missing file means none.
func loadDevBackups(file string) ([]BackupConfig, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []BackupConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("dev backups file backups.json is damaged: %w", err)
	}
	if err := ValidateBackups(list); err != nil {
		return nil, fmt.Errorf("dev backups file backups.json: %w", err)
	}
	return list, nil
}

// loadDevMirrors reads the fake host's mirrors.json, the "mirrors" block of
// a config on its own. A missing file means none.
func loadDevMirrors(file string) ([]MirrorConfig, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []MirrorConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("dev mirrors file mirrors.json is damaged: %w", err)
	}
	if err := ValidateMirrors(list); err != nil {
		return nil, fmt.Errorf("dev mirrors file mirrors.json: %w", err)
	}
	return list, nil
}

// loadDevMaintenance reads the fake host's maintenance.json, the
// "maintenance" block of a config on its own. A missing file means none.
func loadDevMaintenance(file string) ([]MaintenanceConfig, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []MaintenanceConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("dev maintenance file maintenance.json is damaged: %w", err)
	}
	if err := ValidateMaintenance(list); err != nil {
		return nil, fmt.Errorf("dev maintenance file maintenance.json: %w", err)
	}
	return list, nil
}

// loadDevAlertsConfig reads the fake host's config-alerts.json, the
// "alerts" block of a config on its own, so the page's read-only state can
// be driven. (Not alerts.json: that is the alert state.) A missing file
// means no block.
func loadDevAlertsConfig(file string) (*alert.Config, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c alert.Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("dev alerts file config-alerts.json is damaged: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("dev alerts file config-alerts.json: %w", err)
	}
	return &c, nil
}

// loadDevSnapshots reads the fake host's snapshots.json, the "snapshots"
// block of a config on its own. A missing file means none.
func loadDevSnapshots(file string) ([]SnapshotConfig, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []SnapshotConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("dev snapshots file snapshots.json is damaged: %w", err)
	}
	if err := ValidateSnapshots(list); err != nil {
		return nil, fmt.Errorf("dev snapshots file snapshots.json: %w", err)
	}
	return list, nil
}

// loadDevReplications reads the fake host's replications.json, the
// "replications" block of a config on its own. A missing file means none.
func loadDevReplications(file string) ([]ReplicationConfig, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []ReplicationConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("dev replications file replications.json is damaged: %w", err)
	}
	if err := ValidateReplications(list); err != nil {
		return nil, fmt.Errorf("dev replications file replications.json: %w", err)
	}
	return list, nil
}

// DevSambaStub is the stand-in for /etc/samba/smb.conf that DevHost writes.
const DevSambaStub = "# Stand-in for /etc/samba/smb.conf in diskyard dev mode.\n[global]\n\tworkgroup = WORKGROUP\n"

// DevHostConfig is the config of the fake host: the paths of a real host,
// which System.Root places under the fake host's directory.
func DevHostConfig() Config {
	c := DefaultConfig()
	c.StateFile = "/state.json"
	c.SecureCookies = false
	return c
}

// DevHost prepares a self-contained fake host in dir, shared by serve --dev,
// every other command's --dev and demo mode. Everything, the fake account
// database and services file included, lives under dir, and the runner is
// DevRunner, so nothing on the real host is read as config or changed and no
// system command runs. dir is the System's Root: paths are shown and stored
// as on a real host (/mnt/media), and on disk they are dir/mnt/media.
func DevHost(dir string) (*System, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// Share paths must be real paths, so the roots must be too.
	abs, err := filepath.Abs(dir)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		return nil, err
	}
	for _, d := range []string{"mnt/media", "mnt/photos", "mnt/documents", "mnt/scans", "srv"} {
		if err := os.MkdirAll(filepath.Join(abs, d), 0o755); err != nil {
			return nil, err
		}
	}
	runner, err := LoadDevRunner(filepath.Join(abs, "accounts.json"))
	if err != nil {
		return nil, err
	}
	runner.ServicesFile = filepath.Join(abs, "services.json")
	runner.FakeDir = filepath.Join(abs, "fake")
	cfg := DevHostConfig()
	if cfg.Backups, err = loadDevBackups(filepath.Join(abs, "backups.json")); err != nil {
		return nil, err
	}
	if cfg.Maintenance, err = loadDevMaintenance(filepath.Join(abs, "maintenance.json")); err != nil {
		return nil, err
	}
	if cfg.Snapshots, err = loadDevSnapshots(filepath.Join(abs, "snapshots.json")); err != nil {
		return nil, err
	}
	if cfg.Mirrors, err = loadDevMirrors(filepath.Join(abs, "mirrors.json")); err != nil {
		return nil, err
	}
	if cfg.Replications, err = loadDevReplications(filepath.Join(abs, "replications.json")); err != nil {
		return nil, err
	}
	if cfg.Alerts, err = loadDevAlertsConfig(filepath.Join(abs, "config-alerts.json")); err != nil {
		return nil, err
	}
	runner.RepoNames = map[string]string{}
	for _, b := range cfg.Backups {
		key := backupTool[b.Kind] + " " + b.Repository
		if _, dup := runner.RepoNames[key]; !dup {
			runner.RepoNames[key] = b.Name
		}
	}
	owners := &FakeOwners{File: filepath.Join(abs, "owners.json")}
	sys := &System{Cfg: cfg, Runner: runner, Root: abs, Owners: owners, Perms: owners,
		Volumes: &FakeVolumes{File: filepath.Join(abs, "volumes.json"), Root: abs},
		Remotes: &FakeRemotes{Root: abs, File: filepath.Join(abs, "remote-mounts.json")}}
	if !sys.exists(sys.Cfg.SambaMain) {
		if err := sys.writeAtomic(sys.Cfg.SambaMain, []byte(DevSambaStub), 0o644); err != nil {
			return nil, err
		}
	}
	return sys, nil
}
