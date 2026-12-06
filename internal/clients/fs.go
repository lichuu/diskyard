package clients

import (
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
)

// FS is the little of the file system Probe reads. Errors for a missing file
// or directory must satisfy errors.Is(err, fs.ErrNotExist).
type FS interface {
	// ReadDir returns the names in a directory, sorted.
	ReadDir(name string) ([]string, error)
	// ReadFile returns at most limit bytes of a file.
	ReadFile(name string, limit int64) ([]byte, error)
}

// OSFS reads the real file system.
type OSFS struct{}

func (OSFS) ReadDir(name string) ([]string, error) {
	ents, err := os.ReadDir(name)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names, nil
}

func (OSFS) ReadFile(name string, limit int64) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, limit))
}

// MapFS is an in-memory FS for tests. Files maps a slash path to its content;
// a key ending in "/" is an (empty) directory. Errs maps a path to the error
// reading it returns. A directory exists when any key lies below it.
type MapFS struct {
	Files map[string]string
	Errs  map[string]error
}

func (m MapFS) ReadDir(name string) ([]string, error) {
	if err, ok := m.Errs[name]; ok {
		return nil, err
	}
	prefix := strings.TrimSuffix(name, "/") + "/"
	seen := map[string]bool{}
	found := false
	add := func(k string) {
		if !strings.HasPrefix(k, prefix) {
			return
		}
		found = true
		rest := strings.TrimPrefix(k, prefix)
		if first, _, _ := strings.Cut(rest, "/"); first != "" {
			seen[first] = true
		}
	}
	for k := range m.Files {
		add(k)
	}
	for k := range m.Errs {
		add(k)
	}
	if !found {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}

func (m MapFS) ReadFile(name string, limit int64) ([]byte, error) {
	name = path.Clean(name)
	if err, ok := m.Errs[name]; ok {
		return nil, err
	}
	s, ok := m.Files[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	if int64(len(s)) > limit {
		s = s[:limit]
	}
	return []byte(s), nil
}
