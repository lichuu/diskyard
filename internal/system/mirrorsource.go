package system

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// MirrorSourceWait is how long a source folder has to answer a read.
var MirrorSourceWait = 30 * time.Second

// CheckMirrorSourceReady refuses a mirror's source folder that could make
// the destination lose files: one that is missing, not reached from / without
// a symbolic link, empty, slow to answer (a hung network mount), or under a
// mount point /etc/fstab names that is not mounted now. An unmounted ZFS
// dataset or disk not in fstab leaves an empty or missing folder, which the
// first checks catch. Errors are sentences a person can act on.
func (s *System) CheckMirrorSourceReady(ctx context.Context, path string) error {
	if err := CheckMirrorSource(path); err != nil {
		return &InputError{err.Error()}
	}
	if mp, err := s.unmountedFstab(path); err != nil {
		return err
	} else if mp != "" {
		return &InputError{fmt.Sprintf("%s is under %s, which /etc/fstab mounts but is not mounted now; mount it, then run the mirror again", path, mp)}
	}
	type answer struct{ err error }
	done := make(chan answer, 1)
	go func() {
		fd, err := s.openDir(path)
		if err != nil {
			done <- answer{err}
			return
		}
		f := os.NewFile(uintptr(fd), path)
		defer func() { _ = f.Close() }()
		names, err := f.Readdirnames(1)
		switch {
		case errors.Is(err, io.EOF) || (err == nil && len(names) == 0):
			done <- answer{&InputError{fmt.Sprintf("%s is empty, so mirroring it could empty the copy too; if it should be empty, mirror another folder", path)}}
		case err != nil:
			done <- answer{s.scrub(fmt.Errorf("%s cannot be read: %w", path, err))}
		default:
			done <- answer{nil}
		}
	}()
	t := time.NewTimer(MirrorSourceWait)
	defer t.Stop()
	select {
	case a := <-done:
		return a.err
	case <-t.C:
		return &InputError{fmt.Sprintf("%s did not answer within %s (a network share or disk that hangs?); fix it, then run the mirror again", path, MirrorSourceWait)}
	case <-ctx.Done():
		return ctx.Err()
	}
}

// unmountedFstab returns the mount point in /etc/fstab that holds path (path
// itself or a folder above it, not /) and is not in /proc/self/mountinfo, or
// "" when there is none. Without an fstab or a mountinfo (the fake host)
// there is nothing to compare.
func (s *System) unmountedFstab(path string) (string, error) {
	fstab, err := os.ReadFile(s.HostPath("/etc/fstab"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", s.scrub(fmt.Errorf("/etc/fstab cannot be read: %w", err))
	}
	info, err := os.ReadFile(s.HostPath("/proc/self/mountinfo"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", s.scrub(fmt.Errorf("/proc/self/mountinfo cannot be read: %w", err))
	}
	return UnmountedFstab(path, fstab, info), nil
}

// UnmountedFstab is unmountedFstab on the two files' text.
func UnmountedFstab(path string, fstab, mountinfo []byte) string {
	mounted := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(mountinfo))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) > 4 {
			mounted[unescapeMount(f[4])] = true
		}
	}
	best := ""
	sc = bufio.NewScanner(bytes.NewReader(fstab))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 || f[2] == "swap" {
			continue
		}
		mp := strings.TrimSuffix(unescapeMount(f[1]), "/")
		if mp == "" || mp == "none" || !strings.HasPrefix(mp, "/") {
			continue
		}
		if (path == mp || strings.HasPrefix(path, mp+"/")) && !mounted[mp] && len(mp) > len(best) {
			best = mp
		}
	}
	return best
}
