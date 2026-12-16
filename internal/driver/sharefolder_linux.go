package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"diskyard/internal/domain"

	"golang.org/x/sys/unix"
)

var fsTypeNames = map[int64]string{
	0x2fc12fc1: "zfs",
	0x9123683e: "btrfs",
	0xef53:     "ext4",
	0x58465342: "xfs",
	0x01021994: "tmpfs",
	0x65735546: "fuse",
	0x794c7630: "overlay",
}

// btrfsSubvolRootIno is the inode number of every Btrfs subvolume's root.
const btrfsSubvolRootIno = 256

func (h *LinuxHost) InspectShareFolder(_ context.Context, roots []string, path string) (domain.ShareFolder, error) {
	if err := ensureInsideRoots(roots, path); err != nil {
		return domain.ShareFolder{}, err
	}
	return inspectShareFolder(path)
}

func inspectShareFolder(path string) (domain.ShareFolder, error) {
	fd, err := openDirNoFollow(path)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return domain.ShareFolder{}, fmt.Errorf("folder %s does not exist", path)
		}
		return domain.ShareFolder{}, err
	}
	defer unix.Close(fd)
	var sfs unix.Statfs_t
	var st, parent unix.Stat_t
	if err := unix.Fstatfs(fd, &sfs); err != nil {
		return domain.ShareFolder{}, err
	}
	if err := unix.Fstat(fd, &st); err != nil {
		return domain.ShareFolder{}, err
	}
	out := domain.ShareFolder{Path: path, FSType: fsTypeNames[int64(sfs.Type)]}
	if out.FSType == "" {
		out.FSType = fmt.Sprintf("0x%x", sfs.Type)
	}
	switch out.FSType {
	case "zfs":
		// A dataset is mounted at its folder: the folder is on another
		// device than the folder holding it.
		if err := unix.Fstatat(fd, "..", &parent, 0); err == nil {
			out.OwnDataset = parent.Dev != st.Dev
		}
	case "btrfs":
		out.OwnDataset = st.Ino == btrfsSubvolRootIno
	}
	return out, nil
}

// linuxShareFacts reads the host as checkSharesOnHost needs it.
func linuxShareFacts(ctx context.Context, roots []string) shareHostFacts {
	var passwd, groups map[string]int
	return shareHostFacts{
		insideRoots: func(p string) error { return ensureInsideRoots(roots, p) },
		folder: func(p string) error {
			// Samba and NFS follow links, so the folder is judged by where
			// it really is.
			real, err := filepath.EvalSymlinks(p)
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("folder %s does not exist", p)
			}
			if err != nil {
				return err
			}
			if !inRoots(roots, real) {
				return fmt.Errorf("%s links to a folder outside the allowed share roots", p)
			}
			fi, err := os.Stat(real)
			if err != nil {
				return err
			}
			if !fi.IsDir() {
				return fmt.Errorf("%s is not a folder", p)
			}
			return nil
		},
		shareUsers: func() (map[string]bool, error) {
			if findTool("pdbedit") == "" {
				return nil, errors.New("pdbedit is not installed (install samba)")
			}
			out, stderr, code, err := runTool(ctx, "pdbedit", []string{"-L"}, "")
			if err != nil {
				return nil, err
			}
			if code != 0 {
				return nil, fmt.Errorf("pdbedit -L: %s", strings.TrimSpace(stderr))
			}
			users := map[string]bool{}
			for _, line := range strings.Split(out, "\n") {
				if name, _, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && name != "" {
					users[name] = true
				}
			}
			return users, nil
		},
		sysUser: func(name string) bool {
			if passwd == nil {
				passwd = readPasswdUIDs()
			}
			_, ok := passwd[name]
			return ok
		},
		sysGroup: func(name string) bool {
			if groups == nil {
				groups = readGroupGIDs()
			}
			_, ok := groups[name]
			return ok
		},
	}
}
