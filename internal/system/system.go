// Package system is the only place diskyard touches the host: the two
// generated files, the Samba and NFS reload commands, and share users.
package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"diskyard/internal/model"
	"diskyard/internal/render"
)

type System struct {
	Cfg    Config
	Runner Runner
	// Root is the directory the host's files are under: empty on a real
	// host, the fake host's directory in dev and demo mode. Every path in
	// Cfg, in the state and in a message is as seen on the host; see
	// hostfs.go.
	Root string
	// Owners sets folder groups; nil is the real host (fchown). The fake
	// host records them instead (FakeOwners).
	Owners Owners
	// Volumes reads and changes ZFS datasets and Btrfs subvolumes; nil is
	// the real host (HostVolumes). The fake host keeps them in a file
	// instead (FakeVolumes).
	Volumes Volumes
}

// CheckPath verifies that a share path is a real directory strictly inside one
// of the configured share roots. The path must already be the real path: one
// that goes through a symbolic link is refused, so what is stored is what is
// served. A root itself is refused because sharing it shares every disk or
// directory below it, which is never what a single share means.
func (s *System) CheckPath(path string) error {
	resolved, outside, err := s.evalSymlinks(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &MissingPathError{Path: path}
		}
		return fmt.Errorf("%s cannot be read: %v", path, err)
	}
	if outside {
		return fmt.Errorf("%s goes through a symbolic link that leads outside the host's files", path)
	}
	if resolved != path {
		return fmt.Errorf("%s goes through a symbolic link; use the real path %s", path, resolved)
	}
	fi, err := s.stat(path)
	if err != nil {
		return fmt.Errorf("%s cannot be read: %v", path, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	for _, root := range s.Cfg.ShareRoots {
		rr, outside, err := s.evalSymlinks(root)
		if err != nil || outside {
			continue
		}
		if path == rr {
			return fmt.Errorf("%s is a share root itself; share a directory inside it", path)
		}
		if strings.HasPrefix(path, rr+"/") {
			return nil
		}
	}
	return fmt.Errorf("%s is outside the allowed share roots (%s); change share_roots in the config to allow it",
		path, strings.Join(s.Cfg.ShareRoots, ", "))
}

// Apply writes the generated files for st and reloads the services.
//
// Order matters: the Samba file is checked by testparm before anything on the
// host changes, the NFS file is rolled back if exportfs rejects it (a
// duplicate of a hand-written line is not a rejection, see readExportfs), and
// only then is the Samba file moved into place. A returned error means the host was
// left as it was, unless the error says that putting it back failed too.
// Warnings are problems that did not stop the change, such as a service that
// is not running.
func (s *System) Apply(ctx context.Context, st *model.State) (warnings []string, err error) {
	// The callers validate too; this keeps the guarantee where the files are
	// written, whoever the caller is.
	if err := st.Validate(); err != nil {
		return nil, &InputError{err.Error()}
	}
	smbText, nfsText := render.Samba(st), render.NFS(st)
	doSMB := render.HasSMB(st) || s.exists(s.Cfg.SambaInclude)
	doNFS := render.HasNFS(st) || s.exists(s.Cfg.NFSExports)

	smbTmp := s.Cfg.SambaInclude + ".new"
	if doSMB {
		if render.HasSMB(st) && !s.Runner.Has("testparm") {
			return nil, errors.New("Samba is not installed (testparm not found), so SMB shares cannot be created")
		}
		if err := s.mkdirAll(filepath.Dir(smbTmp), 0o755); err != nil {
			return nil, err
		}
		// Cleanup only: on success the file was renamed away and this is a no-op.
		defer func() { _ = s.remove(smbTmp) }()
		if err := s.writeFile(smbTmp, []byte(smbText), 0o644); err != nil {
			return nil, err
		}
		// WriteFile's mode is filtered by the umask; the file is renamed into
		// place later and must end up world-readable like the rest of smb.conf.
		if err := s.chmod(smbTmp, 0o644); err != nil {
			return nil, err
		}
		if s.Runner.Has("testparm") {
			res, err := s.Runner.Run(ctx, "testparm", []string{"-s", smbTmp}, "")
			if err != nil {
				return nil, fmt.Errorf("could not check the Samba config: %w", err)
			}
			if res.Code != 0 {
				return nil, fmt.Errorf("Samba rejected the generated config: %s", firstLines(res.Stderr, 4))
			}
		}
	}

	restoreNFS := func() error { return nil }
	if doNFS {
		if render.HasNFS(st) && !s.Runner.Has("exportfs") {
			return nil, errors.New("the NFS server is not installed (exportfs not found), so NFS exports cannot be created")
		}
		old, readErr := s.readFile(s.Cfg.NFSExports)
		hadOld := readErr == nil
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			// Without the old content there is nothing to roll back to.
			return nil, fmt.Errorf("cannot read %s: %w", s.Cfg.NFSExports, readErr)
		}
		if err := s.writeAtomic(s.Cfg.NFSExports, []byte(nfsText), 0o644); err != nil {
			return nil, err
		}
		restoreNFS = func() error {
			var err error
			if hadOld {
				err = s.writeAtomic(s.Cfg.NFSExports, old, 0o644)
			} else if err = s.remove(s.Cfg.NFSExports); errors.Is(err, os.ErrNotExist) {
				err = nil
			}
			if err != nil {
				return fmt.Errorf("the exports file %s could not be put back and was left in its new state (%v)", s.Cfg.NFSExports, err)
			}
			if !s.Runner.Has("exportfs") {
				return nil
			}
			// The old file may hold a duplicate of a hand-written line too
			// (an import not yet tidied up); like the change, that is no
			// failure to reload.
			if _, err := s.reloadExports(ctx); err != nil {
				return fmt.Errorf("the previous exports file %s was put back but the NFS server could not reload it (%v), so the exports in effect may not match it", s.Cfg.NFSExports, err)
			}
			return nil
		}
		if s.Runner.Has("exportfs") {
			dups, reloadErr := s.reloadExports(ctx)
			if reloadErr != nil {
				var refusal *exportfsRefusal
				failure := fmt.Errorf("could not reload NFS exports: %w", reloadErr)
				if errors.As(reloadErr, &refusal) {
					failure = fmt.Errorf("the NFS server rejected the exports: %s", refusal.msg)
				}
				return nil, withRollback(failure, restoreNFS())
			}
			warnings = append(warnings, duplicateWarnings(st, dups)...)
		}
	}

	if doSMB {
		if err := s.rename(smbTmp, s.Cfg.SambaInclude); err != nil {
			return nil, withRollback(err, restoreNFS())
		}
		if s.Runner.Has("smbcontrol") {
			res, err := s.Runner.Run(ctx, "smbcontrol", []string{"all", "reload-config"}, "")
			if err != nil || res.Code != 0 {
				warnings = append(warnings, "The Samba config was written, but Samba could not be told to reload it (is smbd running?). It will be read on the next start.")
			}
		}
	}
	return warnings, nil
}

// withRollback joins a failure with the failure to undo it, so a caller can
// never mistake a half-applied change for an untouched host.
func withRollback(failure, rollback error) error {
	if rollback == nil {
		return failure
	}
	return fmt.Errorf("%w; putting the host back also failed: %v", failure, rollback)
}

// ServiceStatus describes one of the two file services.
type ServiceStatus struct {
	Installed bool   `json:"installed"`
	Active    string `json:"active"` // "active", "inactive", "failed" or "unknown"
	// Unit is the systemd unit found for the service, "" when none was.
	Unit string `json:"unit"`
	// Enabled is what "systemctl is-enabled" prints for the unit
	// (enabled, disabled, static, masked, ...), "unknown" when there is no
	// unit or systemd could not say.
	Enabled string `json:"enabled"`
	// CanStart says whether POST /api/services/{smb|nfs}/start would do
	// something: the unit exists, is not masked, and is stopped or not
	// enabled.
	CanStart bool `json:"canStart"`
}

// The unit names each service has across the supported systems, in the order
// they are tried: Samba is smbd on Debian and Ubuntu, smb on Arch.
var (
	sambaUnits = []string{"smbd", "smb"}
	nfsUnits   = []string{"nfs-server"}
)

type Status struct {
	Samba ServiceStatus `json:"samba"`
	NFS   ServiceStatus `json:"nfs"`
	// IncludePresent is whether the main smb.conf includes the generated file.
	// Without that line Samba never sees the shares.
	IncludePresent bool   `json:"includePresent"`
	IncludeLine    string `json:"includeLine"`
	// IncludeError is set when smb.conf exists but could not be read, so
	// whether it includes the file is unknown; IncludePresent is then false.
	IncludeError string `json:"includeError"`
	// InSync is whether the files on disk match what the stored shares render to.
	InSync bool     `json:"inSync"`
	Drift  []string `json:"drift"`
	// Duplicates are stored shares that a file a person wrote defines too
	// (smb.conf and what it includes, /etc/exports, /etc/exports.d): until
	// those lines are removed the service has two definitions.
	Duplicates []Duplicate `json:"duplicates"`
}

// service reports the first of units that systemd knows and whether it runs.
// is-active alone cannot tell a stopped unit from a missing one (both print
// "inactive"), so the load state is asked first.
func (s *System) service(ctx context.Context, units []string) (unit, active string) {
	if !s.Runner.Has("systemctl") {
		return "", "unknown"
	}
	for _, u := range units {
		res, err := s.Runner.Run(ctx, "systemctl", []string{"show", "--property=LoadState", "--value", "--", u}, "")
		if err != nil || res.Code != 0 || strings.TrimSpace(res.Stdout) != "loaded" {
			continue
		}
		res, err = s.Runner.Run(ctx, "systemctl", []string{"is-active", "--", u}, "")
		if err != nil {
			return u, "unknown"
		}
		switch v := strings.TrimSpace(res.Stdout); v {
		case "active", "inactive", "failed":
			return u, v
		}
		return u, "unknown"
	}
	return "", "unknown"
}

func (s *System) includeLine() string { return "include = " + s.Cfg.SambaInclude }

func (s *System) hasIncludeLine(data []byte) bool {
	// Samba parameter names are case-insensitive; the path is not.
	re := regexp.MustCompile(`(?m)^[ \t]*(?i:include)[ \t]*=[ \t]*` + regexp.QuoteMeta(s.Cfg.SambaInclude) + `[ \t]*$`)
	return re.Match(data)
}

// includePresent reports whether smb.conf includes the generated file. A
// missing smb.conf includes nothing; one that cannot be read is an error.
func (s *System) includePresent() (bool, error) {
	data, err := s.readFile(s.Cfg.SambaMain)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot read %s: %w", s.Cfg.SambaMain, err)
	}
	return s.hasIncludeLine(data), nil
}

var sectionRe = regexp.MustCompile(`^[ \t]*\[([^\]]*)\]`)

// HandWrittenSection returns the name of a section in smb.conf that matches
// name, ignoring case, or "" when there is none. Only smb.conf itself is
// read, not files it includes: the generated file is reached through an
// include, and following arbitrary includes would mean parsing Samba's config
// language, which diskyard deliberately does not do.
func (s *System) HandWrittenSection(name string) (string, error) {
	data, err := s.readFile(s.Cfg.SambaMain)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot read %s to check for clashing share names: %w", s.Cfg.SambaMain, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if t := strings.TrimLeft(line, " \t"); strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") {
			continue
		}
		if m := sectionRe.FindStringSubmatch(line); m != nil && strings.EqualFold(strings.TrimSpace(m[1]), name) {
			return strings.TrimSpace(m[1]), nil
		}
	}
	return "", nil
}

// onDisk compares a generated file with what it should contain. A file that is
// absent matches when the protocol is not used at all; a file that cannot be
// read never matches, because nobody can say what is in it.
func (s *System) onDisk(path, want string, used bool) bool {
	data, err := s.readFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return !used
	}
	if err != nil {
		return false
	}
	return string(data) == want
}

func (s *System) Status(ctx context.Context, st *model.State) Status {
	out := Status{
		Samba:       s.serviceStatus(ctx, ServiceSMB, sambaUnits),
		NFS:         s.serviceStatus(ctx, ServiceNFS, nfsUnits),
		IncludeLine: s.includeLine(),
		Drift:       []string{},
	}
	present, err := s.includePresent()
	out.IncludePresent = present
	if err != nil {
		out.IncludeError = err.Error()
	}
	out.Duplicates = s.duplicates(st)
	if !s.onDisk(s.Cfg.SambaInclude, render.Samba(st), render.HasSMB(st)) {
		out.Drift = append(out.Drift, s.Cfg.SambaInclude)
	}
	if !s.onDisk(s.Cfg.NFSExports, render.NFS(st), render.HasNFS(st)) {
		out.Drift = append(out.Drift, s.Cfg.NFSExports)
	}
	out.InSync = len(out.Drift) == 0
	return out
}

// minimalSmbConf is written only where there is no smb.conf at all, as on
// Arch, which ships none. Guests are mapped so public and secure shares work.
const minimalSmbConf = `# Written by "diskyard setup" because there was no smb.conf.
[global]
	server role = standalone server
	map to guest = Bad User
`

// Setup adds the include line to the main smb.conf if it is not there. It only
// ever appends; nothing already in the file is changed. Where there is no
// smb.conf, it creates a minimal one.
//
// When smb.conf is a symbolic link, the file it points to is the one changed:
// replacing it atomically would otherwise turn the link into a regular file
// and silently detach it from wherever the admin keeps the real config.
func (s *System) Setup() (changed bool, err error) {
	main := s.Cfg.SambaMain
	if fi, err := s.lstat(main); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		var outside bool
		if main, outside, err = s.evalSymlinks(main); err != nil {
			return false, fmt.Errorf("%s is a symbolic link that cannot be followed: %w", s.Cfg.SambaMain, err)
		}
		if outside {
			return false, fmt.Errorf("%s is a symbolic link that leads outside the host's files", s.Cfg.SambaMain)
		}
	}
	if !s.exists(s.Cfg.SambaInclude) {
		if err := s.writeAtomic(s.Cfg.SambaInclude, []byte(render.Samba(&model.State{})), 0o644); err != nil {
			return false, err
		}
	}
	data, err := s.readFile(main)
	if errors.Is(err, os.ErrNotExist) {
		conf := minimalSmbConf + "\n# Shares managed by diskyard\n" + s.includeLine() + "\n"
		return true, s.writeAtomic(main, []byte(conf), 0o644)
	}
	if err != nil {
		return false, fmt.Errorf("cannot read %s: %w", main, err)
	}
	if s.hasIncludeLine(data) {
		return false, nil
	}
	fi, err := s.stat(main)
	if err != nil {
		return false, err
	}
	add := "\n# Shares managed by diskyard\n" + s.includeLine() + "\n"
	if len(data) > 0 && data[len(data)-1] != '\n' {
		add = "\n" + add
	}
	return true, s.writeAtomic(main, append(data, add...), fi.Mode().Perm())
}
