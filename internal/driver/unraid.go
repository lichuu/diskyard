package driver

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/unraid"
)

// InspectUnraidShares reads an Unraid config folder and maps its shares and
// users, marking shares whose folder does not exist yet as unsupported.
// Read-only: it changes nothing on the server.
func (h *LinuxHost) InspectUnraidShares(ctx context.Context, dir, root string) (domain.UnraidImport, error) {
	imp, err := inspectUnraidShares(dir, root)
	if err != nil {
		return imp, err
	}
	if imp.Ownership, err = h.currentUnraidOwnership(ctx); err != nil {
		return domain.UnraidImport{}, err
	}
	imp.Ownership.Unwritable = unraidUnwritable(imp.Shares, imp.Ownership.UID, imp.Ownership.GID, statFolderOwner)
	return imp, nil
}

// ImportUserHash gives a share user the password hash from an
// smbpasswd-format file, so their password keeps working: the Unix account
// is created when missing (keeping the Unraid UID when it is free) and the
// hash is imported with pdbedit. found is false when the file holds no
// password for the user. The hash itself is never logged.
func (h *LinuxHost) ImportUserHash(ctx context.Context, file, name string, uid int) (bool, error) {
	if !domain.UserNameRe.MatchString(name) {
		return false, fmt.Errorf("invalid username %q", name)
	}
	if err := refuseShareUser(name); err != nil {
		return false, err
	}
	entry, err := findSMBPasswdEntry(file, name)
	if err != nil {
		return false, err
	}
	if entry == nil || !unraid.ValidNTHash(entry.NTHash) {
		// No usable password for this user: the preview already noted a
		// broken hash; treat it as none and let the user set one later.
		return false, nil
	}

	// pdbedit will not import a hash for an account that does not exist,
	// and it checks the file's UID against passwd.
	uids := readPasswdUIDs()
	actualUID, exists := uids[name]
	if !exists {
		args := []string{"--no-create-home", "--shell", "/usr/sbin/nologin", "--comment", managedUserComment}
		if uid > 0 {
			if _, taken := invertMap(uids)[uid]; !taken {
				args = append(args, "--uid", strconv.Itoa(uid))
			}
		}
		args = append(args, "--", name)
		_, stderr, code, err := runTool(ctx, "useradd", args, "")
		if err != nil || code != 0 {
			return false, fmt.Errorf("useradd %s: %s %v", name, strings.TrimSpace(stderr), err)
		}
		actualUID = readPasswdUIDs()[name]
	}

	// pdbedit -i reads the line from a file; /dev/stdin proved unreliable
	// on the test VM. The file is private to this run and goes away with it.
	f, err := os.CreateTemp("", "diskyard-smbpasswd-")
	if err != nil {
		return false, fmt.Errorf("the password hash cannot be staged: %w", err)
	}
	defer os.Remove(f.Name())
	// The last-change time is now: Samba reads a zero as "never set" and
	// refuses the login with NT_STATUS_PASSWORD_MUST_CHANGE.
	if _, err := f.WriteString(smbpasswdLine(name, actualUID, *entry, time.Now())); err != nil {
		f.Close()
		return false, fmt.Errorf("the password hash cannot be staged: %w", err)
	}
	if err := f.Close(); err != nil {
		return false, fmt.Errorf("the password hash cannot be staged: %w", err)
	}
	_, stderr, code, err := runTool(ctx, "pdbedit", []string{"-i", "smbpasswd:" + f.Name()}, "")
	if err != nil || code != 0 {
		return false, fmt.Errorf("pdbedit -i %s: %s %v", name, strings.TrimSpace(stderr), err)
	}
	return true, nil
}

// smbpasswdLine is the line pdbedit imports for one account.
func smbpasswdLine(name string, uid int, entry unraid.SMBPasswdEntry, changed time.Time) string {
	return fmt.Sprintf("%s:%d:%s:%s:%s:LCT-%08X:\n", name, uid, entry.LMHash, entry.NTHash, entry.Flags, changed.Unix())
}

// inspectUnraidShares is the shared body of the mock and Linux hosts.
func inspectUnraidShares(dir, root string) (domain.UnraidImport, error) {
	cfg, err := unraid.Read(dir)
	if err != nil {
		return domain.UnraidImport{}, err
	}
	imp := unraid.Map(cfg, root)
	unraid.CheckFolders(imp.Shares, func(path string) error {
		_, err := os.Stat(path)
		return err
	})
	return imp, nil
}

// findSMBPasswdEntry returns the file's line for name, or nil when the file
// holds no password for them.
func findSMBPasswdEntry(file, name string) (*unraid.SMBPasswdEntry, error) {
	text, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("the passwords file %s cannot be read: %w", file, err)
	}
	entries := unraid.ParseSMBPasswd(string(text))
	for i := range entries {
		if entries[i].Name == name {
			return &entries[i], nil
		}
	}
	return nil, nil
}
