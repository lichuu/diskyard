package driver

import (
	"os"
	"path/filepath"
)

// RealPath resolves every link in path, the last component included. What
// does not exist yet keeps its name below the deepest folder that does, since
// making it would follow the links above it. A link that leads nowhere is an
// error: creating something there would create it at the link's target.
func RealPath(path string) (string, error) {
	cur, rest := filepath.Clean(path), ""
	for {
		// A component that cannot be looked at is no link: those can always
		// be. It may be the mount point of a server that went away.
		if _, err := os.Lstat(cur); err == nil {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			return filepath.Join(real, rest), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Join(cur, rest), nil
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}
