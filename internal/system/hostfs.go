package system

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The host's files are reached only through the methods below. On a real
// host Root is empty and each is exactly the os call it wraps. On the fake
// host (dev and demo mode) Root is the fake host's directory: every path a
// person sees, types or finds stored stays as it would be on a real host
// (/mnt/media, /etc/samba/diskyard.conf), and the root is joined on only here,
// at the moment a file is opened, stat'ed, written, renamed or removed.
//
// What is guaranteed with a Root:
//   - Lexically, every path opened is Root or below it: the path is made
//     absolute and cleaned before joining, so ".." cannot climb out.
//   - CheckPath refuses a share path with any symbolic link below Root, and
//     Root itself is resolved when the fake host is made, so a share can never
//     name a directory outside the fake host.
//   - Writes replace files by rename, which never follows a link.
//   - Not guaranteed: reading smb.conf or a generated file follows a link
//     someone placed inside the fake host. Its directory belongs to the
//     developer, or to the demo process alone.
//   - Error messages have Root removed, so the directory never shows.

// HostPath returns the path to open for path as seen on the host.
func (s *System) HostPath(path string) string {
	if s.Root == "" {
		return path
	}
	return filepath.Join(s.Root, filepath.Clean("/"+path))
}

// shown turns a path opened on the fake host back into the path as seen on
// the host; ok is false when it lies outside Root.
func (s *System) shown(real string) (string, bool) {
	switch {
	case s.Root == "":
		return real, true
	case real == s.Root:
		return "/", true
	case strings.HasPrefix(real, s.Root+"/"):
		return strings.TrimPrefix(real, s.Root), true
	}
	return "", false
}

// Scrub removes Root from a message, so an error that quotes a path opened
// on the fake host shows the path as seen on the host.
func (s *System) Scrub(msg string) string {
	if s.Root == "" {
		return msg
	}
	return strings.ReplaceAll(msg, s.Root, "")
}

// scrubbedError keeps the wrapped error for errors.Is while showing the
// scrubbed message.
type scrubbedError struct {
	msg string
	err error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.err }

func (s *System) scrub(err error) error {
	if err == nil || s.Root == "" {
		return err
	}
	return &scrubbedError{msg: s.Scrub(err.Error()), err: err}
}

func (s *System) exists(path string) bool {
	_, err := os.Lstat(s.HostPath(path))
	return err == nil
}

func (s *System) readFile(path string) ([]byte, error) {
	data, err := os.ReadFile(s.HostPath(path))
	return data, s.scrub(err)
}

func (s *System) stat(path string) (os.FileInfo, error) {
	fi, err := os.Stat(s.HostPath(path))
	return fi, s.scrub(err)
}

func (s *System) lstat(path string) (os.FileInfo, error) {
	fi, err := os.Lstat(s.HostPath(path))
	return fi, s.scrub(err)
}

// evalSymlinks resolves path and returns the result as seen on the host. A
// link that leads outside Root gives outside true.
func (s *System) evalSymlinks(path string) (resolved string, outside bool, err error) {
	real, err := filepath.EvalSymlinks(s.HostPath(path))
	if err != nil {
		return "", false, s.scrub(err)
	}
	shown, ok := s.shown(real)
	return shown, !ok, nil
}

func (s *System) mkdirAll(path string, perm os.FileMode) error {
	return s.scrub(os.MkdirAll(s.HostPath(path), perm))
}

func (s *System) writeFile(path string, data []byte, perm os.FileMode) error {
	return s.scrub(os.WriteFile(s.HostPath(path), data, perm))
}

func (s *System) chmod(path string, perm os.FileMode) error {
	return s.scrub(os.Chmod(s.HostPath(path), perm))
}

func (s *System) remove(path string) error {
	return s.scrub(os.Remove(s.HostPath(path)))
}

func (s *System) rename(from, to string) error {
	return s.scrub(os.Rename(s.HostPath(from), s.HostPath(to)))
}

func (s *System) writeAtomic(path string, data []byte, perm os.FileMode) error {
	return s.scrub(WriteAtomic(s.HostPath(path), data, perm))
}

// ReadLimited reads at most limit+1 bytes of path on the host, so a caller
// can tell a file was longer than limit. /proc files report a size of 0, so
// it reads until EOF. Errors have Root removed and still satisfy errors.Is.
func (s *System) ReadLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(s.HostPath(path))
	if err != nil {
		return nil, s.scrub(err)
	}
	defer func() { _ = f.Close() }() // read-only; nothing to lose on close
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	return data, s.scrub(err)
}

// ReadInto reads a whole file on the host into buf, growing it when it is
// too small, and returns the filled part; for the performance history,
// which reads the same few /proc files every 10 seconds and should not
// allocate each time. At most 4 MiB is read. Errors have Root removed.
func (s *System) ReadInto(path string, buf []byte) ([]byte, error) {
	f, err := os.Open(s.HostPath(path))
	if err != nil {
		return nil, s.scrub(err)
	}
	defer func() { _ = f.Close() }() // read-only; nothing to lose on close
	buf = buf[:0]
	if cap(buf) == 0 {
		buf = make([]byte, 0, 4096)
	}
	for {
		if len(buf) == cap(buf) {
			if len(buf) >= 4<<20 {
				return nil, s.scrub(&os.PathError{Op: "read", Path: s.HostPath(path), Err: errors.New("file larger than 4 MiB")})
			}
			buf = append(buf, 0)[:len(buf)]
		}
		n, err := f.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return nil, s.scrub(err)
		}
	}
}

// Exists reports whether path exists on the host, without following a
// final symbolic link.
func (s *System) Exists(path string) bool { return s.exists(path) }

// ReadDirNames lists a directory on the host, sorted. Errors have Root
// removed and still satisfy errors.Is.
func (s *System) ReadDirNames(path string) ([]string, error) {
	ents, err := os.ReadDir(s.HostPath(path))
	if err != nil {
		return nil, s.scrub(err)
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names, nil
}
