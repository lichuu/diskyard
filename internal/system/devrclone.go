package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The fake host's rclone for cloud mirrors (dev and demo). It is installed
// when FakeDir holds rclone-remotes.txt, which is what "rclone listremotes"
// prints for root's rclone config (one "name:" a line). A remote set on the
// page is known by its RCLONE_CONFIG_<NAME>_TYPE variable, as rclone knows
// it. Every remote is a folder, FakeDir/rclone/<name>/, and copy and sync
// really copy the source's files into it (with RclonePace per file, so a
// run can be watched and stopped), print rclone's JSON log lines, and keep
// --dry-run and --max-delete as rclone does: a dry run changes nothing, and
// a sync deletes up to the limit, refuses the rest and fails with exit 7.
//
// A remote with a file FakeDir/rclone/<name>.fail fails every run with the
// lines of that file as rclone's errors, for the failure case.

// devRcloneVersion is what the fake rclone says it is.
const devRcloneVersion = "rclone v1.68.2"

func (r *DevRunner) rcloneInstalled() bool {
	if r.FakeDir == "" || r.Missing["rclone"] {
		return false
	}
	_, err := os.Stat(filepath.Join(r.FakeDir, "rclone-remotes.txt"))
	return err == nil
}

// SetRclonePace sets RclonePace while runs may be going on.
func (r *DevRunner) SetRclonePace(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.RclonePace = d
}

func jsonLine(level, msg string, extra map[string]any) string {
	m := map[string]any{"time": time.Now().UTC().Format(time.RFC3339Nano), "level": level, "msg": msg}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m) // strings and numbers always marshal
	return string(b)
}

// rclone is Rclone on the fake host. args passed CheckRcloneArgs.
func (r *DevRunner) rclone(ctx context.Context, args, env []string, stdout, stderr func(string)) (int, error) {
	if stdout == nil {
		stdout = func(string) {}
	}
	if stderr == nil {
		stderr = func(string) {}
	}
	r.mu.Lock()
	if !r.rcloneInstalled() {
		r.mu.Unlock()
		return -1, errors.New("rclone is not installed on this server")
	}
	r.record("rclone", args)
	pace := r.RclonePace
	r.mu.Unlock()
	remotesText, err := os.ReadFile(filepath.Join(r.FakeDir, "rclone-remotes.txt"))
	if err != nil {
		return -1, fmt.Errorf("cannot read dev file fake/rclone-remotes.txt")
	}
	switch args[0] {
	case "version":
		stdout(devRcloneVersion)
		stdout("- os/type: linux")
		return 0, nil
	case "listremotes":
		for _, l := range strings.Split(strings.TrimSpace(string(remotesText)), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				stdout(l)
			}
		}
		return 0, nil
	}
	// copy or sync: read the arguments back.
	sync := args[0] == "sync"
	var dry bool
	maxDelete := -1
	var excludes []string
	i := 1
	for ; i < len(args) && args[i] != "--"; i++ {
		switch a := args[i]; {
		case a == "--dry-run":
			dry = true
		case a == "--max-delete":
			maxDelete, _ = strconv.Atoi(args[i+1])
			i++
		case strings.HasPrefix(a, "--exclude="):
			excludes = append(excludes, strings.TrimPrefix(a, "--exclude="))
		case a == "--log-level", a == "--stats", a == "--stats-log-level", a == "--bwlimit", a == "--config":
			i++
		}
	}
	src, dst := args[i+1], args[i+2]
	remote, rpath, _ := strings.Cut(dst, ":")
	known := false
	for _, l := range strings.Split(string(remotesText), "\n") {
		if strings.TrimSpace(l) == remote+":" {
			known = true
		}
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, RemoteEnvName(remote, "TYPE")+"=") {
			known = true
		}
	}
	if !known {
		stderr(fmt.Sprintf("%s Failed to create file system for %q: didn't find section in config file", time.Now().Format("2006/01/02 15:04:05"), dst))
		return 1, nil
	}
	if fail, err := os.ReadFile(filepath.Join(r.FakeDir, "rclone", remote+".fail")); err == nil {
		lines := strings.Split(strings.TrimSpace(string(fail)), "\n")
		for _, l := range lines {
			stderr(jsonLine("error", l, map[string]any{"source": "fake"}))
		}
		stderr(fmt.Sprintf("%s Failed to %s: %s", time.Now().Format("2006/01/02 15:04:05"), args[0], lines[0]))
		return 7, nil
	}
	root := filepath.Dir(r.FakeDir)
	from := filepath.Join(root, filepath.Clean("/"+src))
	to := filepath.Join(r.FakeDir, "rclone", remote, filepath.FromSlash(rpath))
	excluded := func(rel string) bool {
		for _, e := range excludes {
			pat := strings.TrimPrefix(e, "/")
			if ok, _ := path.Match(pat, path.Base(rel)); ok {
				return true
			}
			if ok, _ := path.Match(pat, rel); ok {
				return true
			}
		}
		return false
	}
	type file struct {
		size int64
		mod  time.Time
	}
	walk := func(top string) (map[string]file, error) {
		out := map[string]file{}
		err := filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) && p == top {
					return fs.SkipAll
				}
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			rel, _ := filepath.Rel(top, p)
			rel = filepath.ToSlash(rel)
			if excluded(rel) {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			out[rel] = file{fi.Size(), fi.ModTime()}
			return nil
		})
		return out, err
	}
	have, err := walk(from)
	if err != nil {
		stderr(jsonLine("error", "error reading source directory: "+err.Error(), nil))
		return 1, nil
	}
	there, err := walk(to)
	if err != nil {
		stderr(jsonLine("error", "error listing destination: "+err.Error(), nil))
		return 1, nil
	}
	names := make([]string, 0, len(have))
	var total int64
	for n, f := range have {
		if d, ok := there[n]; !ok || d.size != f.size || !d.mod.Equal(f.mod) {
			names = append(names, n)
			total += f.size
		}
	}
	sort.Strings(names)
	var gone []string
	if sync {
		for n := range there {
			if _, ok := have[n]; !ok {
				gone = append(gone, n)
			}
		}
		sort.Strings(gone)
	}
	start := time.Now()
	var done int64
	var transfers, deletes, errs int
	stats := func(level string) {
		el := time.Since(start).Seconds()
		stderr(jsonLine(level, "\nTransferred: ...\n", map[string]any{"stats": map[string]any{
			"bytes": done, "totalBytes": total, "transfers": transfers, "totalTransfers": len(names),
			"checks": len(have), "totalChecks": len(have), "deletes": deletes, "errors": errs,
			"elapsedTime": el, "speed": float64(done) / max(el, 0.001)}}))
	}
	lastStats := time.Now()
	for _, n := range names {
		f := have[n]
		_, existed := there[n]
		if existed {
			stderr(jsonLine("debug", "Sizes differ", map[string]any{"object": n}))
		}
		if dry {
			stderr(jsonLine("notice", fmt.Sprintf("Skipped copy as --dry-run is set (size %d)", f.size), map[string]any{"object": n, "skipped": "copy", "size": f.size}))
			continue
		}
		if pace > 0 {
			select {
			case <-ctx.Done():
				return -1, errors.New("rclone was stopped")
			case <-time.After(pace):
			}
		}
		if err := devCopyFile(filepath.Join(from, filepath.FromSlash(n)), filepath.Join(to, filepath.FromSlash(n)), f.mod); err != nil {
			errs++
			stderr(jsonLine("error", "Failed to copy: "+err.Error(), map[string]any{"object": n}))
			continue
		}
		done += f.size
		transfers++
		msg := "Copied (new)"
		if existed {
			msg = "Copied (replaced existing)"
		}
		stderr(jsonLine("info", msg, map[string]any{"object": n, "size": f.size}))
		if time.Since(lastStats) >= time.Second {
			stats("notice")
			lastStats = time.Now()
		}
	}
	refused := 0
	for _, n := range gone {
		if dry {
			stderr(jsonLine("notice", fmt.Sprintf("Skipped delete as --dry-run is set (size %d)", there[n].size), map[string]any{"object": n, "skipped": "delete", "size": there[n].size}))
			continue
		}
		if errs > 0 {
			break
		}
		if maxDelete >= 0 && deletes >= maxDelete {
			refused++
			stderr(jsonLine("error", "Got fatal error on delete: --max-delete threshold reached", nil))
			break // rclone gives up at the first deletion past the limit
		}
		if err := os.Remove(filepath.Join(to, filepath.FromSlash(n))); err != nil {
			errs++
			continue
		}
		deletes++
		stderr(jsonLine("info", "Deleted", map[string]any{"object": n}))
	}
	if errs > 0 && sync && len(gone) > 0 && !dry {
		stderr(jsonLine("error", "not deleting files as there were IO errors", nil))
	}
	if refused > 0 {
		errs += refused + 1
		stderr(jsonLine("error", fmt.Sprintf("Cancelling sync due to fatal error: failed to delete %d files", refused), nil))
		stats("notice")
		stderr(fmt.Sprintf("%s Failed to sync with %d errors: last error was: failed to delete %d files", time.Now().Format("2006/01/02 15:04:05"), errs, refused))
		return 7, nil
	}
	stats("notice")
	if errs > 0 {
		stderr(fmt.Sprintf("%s Failed to %s with %d errors", time.Now().Format("2006/01/02 15:04:05"), args[0], errs))
		return 1, nil
	}
	return 0, nil
}

// devCopyFile copies one file of the fake run, keeping its time.
func devCopyFile(from, to string, mod time.Time) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(to, mod, mod)
}
