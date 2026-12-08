package system

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// testparm accepts "vfs objects = recycle" whether or not recycle.so exists,
// and smbd then refuses the share when a client connects. So before a share
// that needs a vfs module is saved, the module file is looked for in the
// directories Samba's packages put them in:
//
//	/usr/lib/<triplet>/samba/vfs   Debian, Ubuntu (multiarch)
//	/usr/lib/samba/vfs             Arch
//	/usr/lib64/samba/vfs           Fedora and the like, not supported but harmless
var vfsDirGlobs = []string{"/usr/lib/*/samba/vfs", "/usr/lib/samba/vfs", "/usr/lib64/samba/vfs"}

// missingVFSModules returns the modules with no <module>.so in any of the
// directories matching globs under root, and the directories that exist.
func missingVFSModules(root string, globs, mods []string) (missing, dirs []string) {
	for _, g := range globs {
		matches, _ := filepath.Glob(filepath.Join(root, g)) // the patterns are fixed and valid
		for _, m := range matches {
			if fi, err := os.Stat(m); err == nil && fi.IsDir() {
				dirs = append(dirs, m)
			}
		}
	}
	for _, mod := range mods {
		found := false
		for _, d := range dirs {
			if _, err := os.Stat(filepath.Join(d, mod+".so")); err == nil {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, mod)
		}
	}
	for i, d := range dirs {
		dirs[i] = strings.TrimPrefix(d, root)
	}
	return missing, dirs
}

// CheckVFSModules refuses, with a sentence naming the package to install,
// when one of mods is not installed. On the fake host they count as present.
func (s *System) CheckVFSModules(mods []string) error {
	if len(mods) == 0 {
		return nil
	}
	if _, fake := s.Runner.(*DevRunner); fake {
		return nil
	}
	missing, dirs := missingVFSModules(s.Root, vfsDirGlobs, mods)
	if len(missing) == 0 {
		return nil
	}
	n := len(missing)
	where := "no Samba module directory was found"
	if len(dirs) > 0 {
		where = plural(n, "it is", "they are") + " not in " + strings.Join(dirs, " or ")
	}
	files := make([]string, n)
	for i, m := range missing {
		files[i] = m + ".so"
	}
	return &InputError{fmt.Sprintf("Samba's %s %s %s needed for this share (%s). %s",
		plural(n, "module", "modules"), strings.Join(files, ", "), plural(n, "is", "are"), where, s.vfsPackageHint())}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// vfsPackageHint says where the modules come from on this host, from the
// ID and ID_LIKE of /etc/os-release. Only the Debian family keeps them in a
// package of their own; elsewhere they come with Samba.
func (s *System) vfsPackageHint() string {
	data, _ := s.ReadLimited("/etc/os-release", 16<<10) // a missing file just means no hint
	ids := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && (k == "ID" || k == "ID_LIKE") {
			for _, id := range strings.Fields(strings.Trim(v, `"'`)) {
				ids[strings.ToLower(id)] = true
			}
		}
	}
	switch {
	case ids["debian"] || ids["ubuntu"]:
		return "Install the samba-vfs-modules package (apt install samba-vfs-modules); on releases where it no longer exists the modules are part of the samba package, so reinstall that."
	case ids["arch"]:
		return "These modules normally come with Samba itself; reinstall the samba package (pacman -S samba)."
	}
	return "These modules normally come with Samba itself; reinstall Samba, or check that its package includes them."
}
