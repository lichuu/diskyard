package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"diskyard/internal/model"
)

// Service names as the API takes them.
const (
	ServiceSMB = "smb"
	ServiceNFS = "nfs"
)

// serviceUnits are the units of a service in the order they are tried.
// The NFS server is nfs-server.service everywhere: Debian's
// nfs-kernel-server is only an alias of it, and systemctl refuses to
// enable an alias.
func serviceUnits(service string) ([]string, string, bool) {
	switch service {
	case ServiceSMB:
		return sambaUnits, "Samba", true
	case ServiceNFS:
		return nfsUnits, "The NFS server", true
	}
	return nil, "", false
}

// enabledState asks systemd whether unit starts at boot: enabled,
// disabled, static, masked and the rest of what is-enabled prints, or
// "unknown".
func (s *System) enabledState(ctx context.Context, unit string) string {
	res, err := s.Runner.Run(ctx, "systemctl", []string{"is-enabled", "--", unit}, "")
	if err != nil {
		return "unknown"
	}
	v := strings.TrimSpace(firstLines(res.Stdout, 1))
	if v == "" || len(v) > 32 || strings.ContainsAny(v, " \t") {
		return "unknown"
	}
	return v
}

// canStart says whether "systemctl enable --now" would change something
// and could work: the unit exists, is not masked, and is stopped or not
// enabled.
func canStart(st ServiceStatus) bool {
	if !st.Installed || st.Unit == "" || st.Active == "unknown" || strings.HasPrefix(st.Enabled, "masked") {
		return false
	}
	return st.Active != "active" || st.Enabled == "disabled"
}

// ServiceError is systemd refusing to start or enable a unit; its message
// says what to do.
type ServiceError struct{ Msg string }

func (e *ServiceError) Error() string { return e.Msg }

// StartService runs "systemctl enable --now UNIT" for Samba or the NFS
// server, with the unit status finds, and returns the new status.
func (s *System) StartService(ctx context.Context, service string) (ServiceStatus, error) {
	units, label, ok := serviceUnits(service)
	if !ok {
		return ServiceStatus{}, &InputError{fmt.Sprintf("There is no service %q; use smb or nfs.", service)}
	}
	st := s.serviceStatus(ctx, service, units)
	switch {
	case !st.Installed:
		return st, &InputError{fmt.Sprintf("%s is not installed, so there is nothing to start; install it first.", label)}
	case st.Unit == "":
		return st, &InputError{fmt.Sprintf("%s is installed, but systemd has no unit for it (tried %s).", label, strings.Join(units, ", "))}
	case strings.HasPrefix(st.Enabled, "masked"):
		return st, &InputError{fmt.Sprintf("The unit %s is masked, so it cannot be started; run \"systemctl unmask %s\" if that was not meant.", st.Unit, st.Unit)}
	}
	res, err := s.Runner.Run(ctx, "systemctl", []string{"enable", "--now", "--", st.Unit}, "")
	if err != nil {
		return st, fmt.Errorf("systemctl enable --now %s failed: %v", st.Unit, err)
	}
	if res.Code != 0 {
		msg := strings.Join(strings.Fields(s.Scrub(res.Stderr)), " ")
		if msg == "" {
			msg = fmt.Sprintf("exit status %d", res.Code)
		}
		if len(msg) > 300 {
			msg = msg[:300] + "..."
		}
		after := s.serviceStatus(ctx, service, units)
		return after, &ServiceError{fmt.Sprintf("systemd would not start %s: %s. \"journalctl -u %s\" shows why.", st.Unit, msg, st.Unit)}
	}
	return s.serviceStatus(ctx, service, units), nil
}

// serviceStatus is one service's line of Status.
func (s *System) serviceStatus(ctx context.Context, service string, units []string) ServiceStatus {
	tool := "testparm"
	if service == ServiceNFS {
		tool = "exportfs"
	}
	st := ServiceStatus{Installed: s.Runner.Has(tool)}
	st.Unit, st.Active = s.service(ctx, units)
	st.Enabled = "unknown"
	if st.Unit != "" {
		st.Enabled = s.enabledState(ctx, st.Unit)
	}
	st.CanStart = canStart(st)
	return st
}

// CloseShare tells smbd to close every connection to the share now
// (smbcontrol smbd close-share NAME). The clients may connect again at
// once, with the share as it is now; for a deleted share they cannot.
func (s *System) CloseShare(ctx context.Context, name string) error {
	if !model.ValidName(name) {
		return &InputError{fmt.Sprintf("%q is not a share name.", name)}
	}
	if !s.Runner.Has("smbcontrol") {
		return errors.New("smbcontrol is not installed, so connections cannot be closed")
	}
	res, err := s.Runner.Run(ctx, "smbcontrol", []string{"smbd", "close-share", name}, "")
	if err != nil {
		return fmt.Errorf("could not run smbcontrol: %v", err)
	}
	if res.Code != 0 {
		msg := firstLines(s.Scrub(res.Stderr+res.Stdout), 2)
		if msg == "" {
			msg = fmt.Sprintf("exit status %d", res.Code)
		}
		return fmt.Errorf("smbcontrol could not close the share (is smbd running?): %s", msg)
	}
	return nil
}

// AuditLine is one line of a share's audit log.
type AuditLine struct {
	Time      time.Time `json:"time"`
	User      string    `json:"user"`
	Address   string    `json:"address"`
	Operation string    `json:"operation"`
	// Result is ok or fail.
	Result string `json:"result"`
	Path   string `json:"path"`
}

const (
	// auditScan is how many of the newest smbd_audit lines are read; the
	// share's are picked from them.
	auditScan    = 5000
	maxAuditLine = 1024
)

// ShareAudit returns the newest audit lines of share name, whose folder is
// root, oldest first, at most n: journalctl --no-pager -q -o json
// --output-fields=MESSAGE -t smbd_audit -n 5000, and the lines whose share
// field is name, as ParseAudit reads them.
func (s *System) ShareAudit(ctx context.Context, name, root string, n int) ([]AuditLine, error) {
	if !model.ValidName(name) {
		return nil, &InputError{fmt.Sprintf("%q is not a share name.", name)}
	}
	if !s.Runner.Has("journalctl") {
		return nil, errors.New("journalctl is not installed, so the audit log cannot be read")
	}
	res, err := s.Runner.Run(ctx, "journalctl", []string{"--no-pager", "-q", "-o", "json", "--output-fields=MESSAGE",
		"-t", "smbd_audit", "-n", strconv.Itoa(auditScan)}, "")
	if err != nil {
		return nil, fmt.Errorf("could not run journalctl: %v", err)
	}
	if res.Code != 0 && strings.TrimSpace(res.Stdout) == "" {
		msg := firstLines(s.Scrub(res.Stderr), 2)
		if msg == "" {
			// journalctl exits 1 when nothing matches on some versions.
			return []AuditLine{}, nil
		}
		return nil, fmt.Errorf("journalctl could not read the journal: %s", msg)
	}
	return ParseAudit(res.Stdout, name, root, n), nil
}

// sambaTempDir starts the name newer Samba (4.22 has it) gives a new folder
// while it sets the folder up, when it has attributes, permissions or an
// owner to give it (mkdir_internal in source3/smbd/open.c): it makes
// ".::TMPNAME:D:..." beside it and renames it to the real name, so the
// audit log has a mkdirat and a renameat for one folder made.
const sambaTempDir = ".::TMPNAME:D:"

// ParseAudit picks the lines of share name out of journalctl's JSON output,
// keeping the newest n, oldest first. Lines that do not parse are skipped.
//
// What a person sees: paths relative to the share's folder root (full_audit
// writes them absolute; a renameat's path is "from|to", each relative), and
// a folder made through Samba's temporary name as the one mkdirat of its
// real name, the renameat from the temporary name folded into it. Every
// string is cut to 256 bytes with control characters replaced.
func ParseAudit(out, name, root string, n int) []AuditLine {
	lines := []AuditLine{}
	// made maps a temporary folder name to its mkdirat line in lines.
	made := map[string]int{}
	for _, raw := range strings.Split(out, "\n") {
		if raw == "" || len(raw) > 64<<10 {
			continue
		}
		var e struct {
			Message json.RawMessage `json:"MESSAGE"`
			Time    string          `json:"__REALTIME_TIMESTAMP"`
		}
		if json.Unmarshal([]byte(raw), &e) != nil {
			continue
		}
		var msg string
		if json.Unmarshal(e.Message, &msg) != nil || len(msg) > maxAuditLine {
			continue // journald stores a non-UTF-8 message as a byte array
		}
		// syslog lines from full_audit end in a newline; journald may keep it.
		f := strings.SplitN(strings.TrimRight(msg, "\r\n"), "|", 6)
		if len(f) != 6 || !strings.EqualFold(f[2], name) {
			continue
		}
		var t time.Time
		if us, err := strconv.ParseInt(e.Time, 10, 64); err == nil {
			t = time.UnixMicro(us).UTC()
		}
		op, result, path := f[3], f[4], f[5]
		if op == "renameat" && result == "ok" {
			if from, to, ok := strings.Cut(path, "|"); ok {
				if i, tmp := made[from]; tmp {
					delete(made, from)
					lines[i].Path = clean(sharePath(root, to))
					continue
				}
			}
		}
		if op == "mkdirat" && result == "ok" && strings.HasPrefix(filepath.Base(path), sambaTempDir) {
			made[path] = len(lines)
		}
		rel := sharePath(root, path)
		if op == "renameat" {
			if from, to, ok := strings.Cut(path, "|"); ok {
				rel = sharePath(root, from) + "|" + sharePath(root, to)
			}
		}
		lines = append(lines, AuditLine{Time: t, User: clean(f[0]), Address: clean(f[1]), Operation: clean(op), Result: clean(result), Path: clean(rel)})
	}
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// sharePath is p relative to the share's folder root, or p as it is when
// it is not inside it.
func sharePath(root, p string) string {
	if root == "" || root == "/" {
		return p
	}
	if rel, ok := strings.CutPrefix(p, strings.TrimSuffix(root, "/")+"/"); ok && rel != "" {
		return rel
	}
	return p
}

// clean cuts a string to 256 bytes and replaces control characters and
// invalid UTF-8.
func clean(s string) string {
	s = strings.ToValidUTF8(s, "�")
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 {
			r = '�'
		}
		if b.Len()+utf8.RuneLen(r) > 256 {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// TimeMachineXattrWarnings says when the filesystem under path has no
// extended attributes, where streams_xattr keeps the Mac's metadata of a
// Time Machine share. On the fake host nothing is checked.
func (s *System) TimeMachineXattrWarnings(path string) []string {
	if _, fake := s.Runner.(*DevRunner); fake {
		return nil
	}
	if _, err := syscall.Listxattr(s.HostPath(path), make([]byte, 0)); errors.Is(err, syscall.ENOTSUP) {
		return []string{fmt.Sprintf("The filesystem under %s does not support extended attributes, where a Time Machine share keeps each file's Mac metadata, so backups will fail there. On ext4, XFS and Btrfs they are on by default; on ZFS set xattr=sa.", path)}
	}
	return nil
}

// XattrWarnings says what the filesystem under path lacks for Windows
// permissions: extended attributes (where acl_xattr keeps the access list)
// and POSIX ACLs (which Samba maps the access list onto). Only warnings:
// the share still works, but Windows cannot keep the permissions it sets.
// On the fake host nothing is checked.
func (s *System) XattrWarnings(path string) []string {
	if _, fake := s.Runner.(*DevRunner); fake {
		return nil
	}
	real := s.HostPath(path)
	var out []string
	buf := make([]byte, 0)
	if _, err := syscall.Listxattr(real, buf); errors.Is(err, syscall.ENOTSUP) {
		out = append(out, fmt.Sprintf("The filesystem under %s does not support extended attributes, where Windows permissions are kept; Windows will not be able to save the permissions it sets. On ext4 and XFS they are on by default; on ZFS set xattr=sa.", path))
	}
	if _, err := syscall.Getxattr(real, "system.posix_acl_access", buf); errors.Is(err, syscall.ENOTSUP) {
		out = append(out, fmt.Sprintf("The filesystem under %s does not support POSIX ACLs, which Samba maps Windows permissions onto. On ext4 and XFS they are on by default; on ZFS set acltype=posixacl.", path))
	}
	return out
}
