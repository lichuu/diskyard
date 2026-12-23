package driver

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"diskyard/internal/domain"
)

// On NixOS the files in /etc are made from the system's configuration: links
// into the read-only Nix store, put back by every nixos-rebuild. Writing one
// atomically would replace the link by a file that the next rebuild throws
// away, so Diskyard refuses before it changes anything.

// Variables so tests can point them elsewhere.
var (
	nixosTag = "/etc/NIXOS"
	nixStore = "/nix/store"
)

// nixosFiles are the files NixOS always makes itself, also when one was
// replaced by a plain file, with where their content belongs.
var nixosFiles = map[string]string{
	"/etc/fstab":            "set the mounts in fileSystems",
	"/etc/mdadm.conf":       "set the arrays in boot.swraid.mdadmConf",
	"/etc/mdadm/mdadm.conf": "set the arrays in boot.swraid.mdadmConf",
	"/etc/samba/smb.conf":   "set Samba's options in services.samba.settings",
	"/etc/exports":          "set the exports in services.nfs.server.exports",
}

func onNixOS() bool { return fileExists(nixosTag) }

// nixManaged reports whether path is made by the NixOS configuration.
func nixManaged(path string) bool {
	path = filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(path); err == nil && strings.HasPrefix(real, nixStore+"/") {
		return true
	}
	_, made := nixosFiles[path]
	return made && onNixOS()
}

// refuseNixManaged says why path cannot be written and what to do instead,
// or nil when Diskyard may write it.
func refuseNixManaged(path string) error {
	if !nixManaged(path) {
		return nil
	}
	path = filepath.Clean(path)
	todo := nixosFiles[path]
	if path == snapRAIDConfPath {
		todo = `set the array in environment.etc."snapraid.conf"`
	}
	if todo == "" {
		todo = "change it"
	}
	return fmt.Errorf("%s is made by the NixOS configuration, so Diskyard does not change it: %s there and run nixos-rebuild switch", path, todo)
}

// checkPlanFiles refuses a plan with a step, or an undo step, that writes a
// file the NixOS configuration makes.
func checkPlanFiles(env storageEnv, plan domain.StoragePlan) error {
	for _, steps := range [][]domain.StorageStep{plan.Steps, plan.Undo} {
		for _, st := range steps {
			switch st.Op {
			case "append", "remove", "replace", "copy":
				if err := env.CheckWrite(st.File); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// nologinShell is the shell of accounts nobody logs in to: the first nologin
// this machine has.
func nologinShell() string {
	return firstNologin([]string{"/usr/sbin/nologin", "/usr/bin/nologin", "/sbin/nologin", "/run/current-system/sw/bin/nologin"})
}

func firstNologin(paths []string) string {
	for _, p := range paths {
		if fileExists(p) {
			return p
		}
	}
	return paths[0]
}

// accountsDeclared reports whether the accounts come from the machine's
// configuration alone. NixOS installs no useradd then (users.mutableUsers).
func (h *LinuxHost) accountsDeclared() bool {
	return h.DeclarativeUsers || onNixOS() && findTool("useradd") == ""
}

// refuseNewAccount says how to add the account name where Diskyard cannot
// create it. attrs are the settings it needs.
func (h *LinuxHost) refuseNewAccount(name, attrs string) error {
	if !h.accountsDeclared() {
		return nil
	}
	return fmt.Errorf("the accounts on this machine are made by the NixOS configuration (users.mutableUsers is false), so Diskyard cannot create %s: add users.users.%q = { %s }; there, run nixos-rebuild switch and try again", name, name, attrs)
}

// addAccount runs useradd for name, unless the accounts are declared.
func (h *LinuxHost) addAccount(ctx context.Context, name, attrs string, args []string) error {
	if err := h.refuseNewAccount(name, attrs); err != nil {
		return err
	}
	_, stderr, code, err := runTool(ctx, "useradd", args, "")
	if err != nil || code != 0 {
		return fmt.Errorf("useradd %s: %s %v", name, strings.TrimSpace(stderr), err)
	}
	return nil
}

// shareUserAttrs are the NixOS settings of a share user's account. It must be
// a normal user: Diskyard gives no Samba password to a system account.
const shareUserAttrs = "isNormalUser = true; createHome = false;"

// unraidOwnerAttrs are those of the account for Unraid's user 99.
func unraidOwnerAttrs() string {
	return fmt.Sprintf("isSystemUser = true; uid = %d; group = \"users\";", domain.UnraidOwnerUID)
}

// missingAccounts is why an import that needs an account for each of users
// cannot make them on this machine, or "".
func (h *LinuxHost) missingAccounts(users []domain.UnraidUser, have map[string]int) string {
	if !h.accountsDeclared() {
		return ""
	}
	var missing []string
	for _, u := range users {
		if _, ok := have[u.Name]; ok {
			continue
		}
		attrs := shareUserAttrs
		if u.UID > 0 {
			attrs = fmt.Sprintf("%s uid = %d;", attrs, u.UID)
		}
		missing = append(missing, fmt.Sprintf("users.users.%q = { %s };", u.Name, attrs))
	}
	if len(missing) == 0 {
		return ""
	}
	return "the accounts on this machine are made by the NixOS configuration (users.mutableUsers is false), so Diskyard cannot create the share users: add " + strings.Join(missing, " ") + " there, run nixos-rebuild switch and import again"
}
