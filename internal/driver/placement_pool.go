package driver

// The stable pool a placement directory sits on: the one identity every
// folder on a pool shares, however many filesystems or devices the pool is
// built from. Folder placement budgets hang on it, so two folders on one pool
// fold into one budget and folders on two pools never do.

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"diskyard/internal/domain"
)

// PlacementPoolID names the stable pool a directory sits on, read-only: the
// pool's own id where the filesystem belongs to a pool (a Btrfs filesystem, a
// ZFS pool, an md array, an LVM volume group), and the filesystem's UUID where
// a single filesystem is the whole pool. It returns "" when the machine cannot
// place the directory — not there, not readable, or on storage it cannot name
// — which the caller reads as "this tier proposes no budget".
func (h *LinuxHost) PlacementPoolID(ctx context.Context, dirPath string) (string, error) {
	obs, err := observeAssignment(ctx, dirPath, linuxIdentityEnv())
	if err != nil {
		return "", err
	}
	if obs.Problem != "" || !obs.Found {
		return "", nil
	}
	return placementPoolIdentity(obs.ApprovedAssignment), nil
}

// PlacementPoolID is the demo machine's answer: the pool the directory's demo
// mount belongs to, by the same stable ids the demo machine gives it.
func (m *MockHost) PlacementPoolID(_ context.Context, dirPath string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obs, err := m.storageEnv().observePlacementDir(dirPath)
	if err != nil {
		return "", err
	}
	if obs.Problem != "" || !obs.Found {
		return "", nil
	}
	return placementPoolIdentity(obs.ApprovedAssignment), nil
}

// placementPoolIdentity folds what the machine named under a directory into
// one pool id: the pool's own id when the filesystem belongs to a pool, else
// the filesystem's UUID, else "" when neither can be named.
func placementPoolIdentity(a domain.ApprovedAssignment) string {
	if a.PoolID != "" {
		return a.PoolID
	}
	return a.FSUUID
}

// placementPool is a mergerfs mount, other than a rule's own view, that
// shows some of a rule's directories: typically one pool over every data
// disk, which shows each disk's folders too.
type placementPool struct {
	Mount string `json:"mount"`
	Dev   uint64 `json:"dev"`
	// Dirs are the rule's directories it shows, and Shown where each of them
	// appears in it.
	Dirs  []string `json:"dirs"`
	Shown []string `json:"shown"`
	// Open are the rule's directories that are one of its branches or hold
	// one. A pool with any cannot be kept out of the folder (see
	// placement_cover_linux.go).
	Open []string `json:"open,omitempty"`
}

// poolOver says which of dirs a mergerfs mount at mount over branches shows;
// ok is false when it shows none.
func poolOver(mount string, branches, dirs []string) (p placementPool, ok bool) {
	p.Mount = mount
	for _, d := range dirs {
		d = filepath.Clean(d)
		shown, open := "", false
		for _, b := range branches {
			b = filepath.Clean("/" + b)
			switch {
			case underPath(b, d):
				open = true
			case shown == "" && underPath(d, b):
				shown = filepath.Join(mount, strings.TrimPrefix(d, b))
			}
		}
		if open {
			p.Open = append(p.Open, d)
			shown = mount
		}
		if shown != "" {
			p.Dirs, p.Shown = append(p.Dirs, d), append(p.Shown, shown)
		}
	}
	return p, len(p.Dirs) > 0
}

func underPath(child, parent string) bool {
	c, p := filepath.Clean(child), filepath.Clean(parent)
	switch {
	case c == p:
		return true
	case p == "/":
		return strings.HasPrefix(c, "/")
	default:
		return strings.HasPrefix(c, p+"/")
	}
}

// placementPoolWarnings says what other pools over a rule's directories mean
// for it. activating adds what they mean for scheduled moves; checkOnly is a
// run that may not close the folder, which such a pool always reaches.
func placementPoolWarnings(pools []placementPool, activating, checkOnly bool) []string {
	out := []string{}
	kept := 0
	for _, p := range pools {
		if len(p.Open) > 0 {
			out = append(out, fmt.Sprintf("The pool at %s is built on %s itself, so files cannot move while it is mounted. Use a folder inside its disks.", p.Mount, joinWords(p.Open)))
			continue
		}
		kept++
		switch {
		case checkOnly:
			out = append(out, fmt.Sprintf("The pool at %s also shows %s, so this run is skipped unless it may close the folder.", p.Mount, joinWords(p.Dirs)))
		case len(p.Dirs) == 1:
			out = append(out, fmt.Sprintf("The pool at %s also shows %s. While files move, that folder is empty and read-only in the pool too.", p.Mount, p.Dirs[0]))
		default:
			out = append(out, fmt.Sprintf("The pool at %s also shows %s. While files move, those folders are empty and read-only in the pool too.", p.Mount, joinWords(p.Dirs)))
		}
	}
	if activating && kept == 1 {
		out = append(out, "Because of that pool, scheduled moves have to close the folder.")
	} else if activating && kept > 1 {
		out = append(out, "Because of those pools, scheduled moves have to close the folder.")
	}
	return out
}

// placementRuleDirs are a rule's directories, primary tier first.
func placementRuleDirs(rule domain.PlacementRule) []string {
	dirs := slices.Clone(rule.Primary.Directories)
	if rule.Secondary != nil {
		dirs = append(dirs, rule.Secondary.Directories...)
	}
	return dirs
}

// joinWords is "a", "a and b", "a, b and c".
func joinWords(w []string) string {
	if len(w) < 2 {
		return strings.Join(w, "")
	}
	return strings.Join(w[:len(w)-1], ", ") + " and " + w[len(w)-1]
}
