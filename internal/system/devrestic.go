package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The fake host's restic for getting files back from a backup (dev and
// demo): "restic ls" and "restic restore" answered from a folder of files
// that stands for the repository's content,
//
//	restic-<backup>.files/   the files every snapshot of that backup holds,
//	                         laid out under the paths they were backed up
//	                         from (mnt/documents/report.docx)
//
// beside restic-<backup>.json, whose snapshot ids it accepts (a prefix of 8
// or more hex digits too). Nothing runs: ls walks the folder and prints
// what restic would; a restore copies into the private folder it is given,
// as restic does, never through a link.

// fakeResticBackup finds the backup whose fake files answer for the
// repository on restic's command line, and the snapshot named by id.
// Called with r.mu held.
func (r *DevRunner) fakeResticBackup(args []string, id string) (name string, snap map[string]any, res Result, ok bool) {
	repo := ""
	if len(args) > 1 {
		repo = args[1]
	}
	name, known := r.RepoNames["restic "+repo]
	if !known {
		return "", nil, Result{Code: 10, Stderr: "Fatal: repository does not exist: unable to open config file\n"}, false
	}
	file, found, err := r.fakeFile("restic-" + name + ".json")
	if err != nil || !found || file.Code != 0 {
		return "", nil, Result{Code: 1, Stderr: "Fatal: unable to open the repository\n"}, false
	}
	var list []map[string]any
	if json.Unmarshal([]byte(file.Stdout), &list) != nil {
		return "", nil, Result{Code: 1, Stderr: "Fatal: dev file fake/restic-" + name + ".json is not a snapshot list\n"}, false
	}
	for _, s := range list {
		if full, _ := s["id"].(string); full != "" && strings.HasPrefix(full, id) {
			return name, s, Result{}, true
		}
	}
	return "", nil, Result{Code: 1, Stderr: fmt.Sprintf("Fatal: no matching ID found for prefix %q\n", id)}, false
}

// SetResticPace sets ResticPace while restores may be running.
func (r *DevRunner) SetResticPace(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ResticPace = d
}

func (r *DevRunner) fakeResticFiles(name string) string {
	return filepath.Join(r.FakeDir, "restic-"+name+".files")
}

// fakeNode is one line of restic ls --json for a file of the fake tree.
func fakeNode(p string, fi fs.FileInfo) string {
	typ := "file"
	switch {
	case fi.IsDir():
		typ = "dir"
	case fi.Mode()&fs.ModeSymlink != 0:
		typ = "symlink"
	case !fi.Mode().IsRegular():
		typ = "fifo"
	}
	n := map[string]any{"name": path.Base(p), "type": typ, "path": p, "uid": 0, "gid": 0,
		"mode": uint32(fi.Mode()), "permissions": fi.Mode().String(), "mtime": fi.ModTime().UTC().Format(time.RFC3339Nano),
		"atime": fi.ModTime().UTC().Format(time.RFC3339Nano), "ctime": fi.ModTime().UTC().Format(time.RFC3339Nano),
		"struct_type": "node", "message_type": "node"}
	if typ == "file" {
		n["size"] = fi.Size()
	}
	b, _ := json.Marshal(n) // only plain values
	return string(b)
}

// fakeResticLs answers restic ls: the snapshot, then the folder dir and what
// is directly in it (everything below it with --recursive). A path that is
// not in the snapshot prints the snapshot alone, as restic does.
func (r *DevRunner) fakeResticLs(args []string, out func(string)) Result {
	id, dir := args[len(args)-2], args[len(args)-1]
	recursive := len(args) == 9
	name, snap, res, ok := r.fakeResticBackup(args, id)
	if !ok {
		return res
	}
	s := map[string]any{"struct_type": "snapshot", "message_type": "snapshot"}
	for _, k := range []string{"time", "tree", "paths", "hostname", "username", "id", "short_id", "tags"} {
		if v, ok := snap[k]; ok {
			s[k] = v
		}
	}
	b, _ := json.Marshal(s) // only plain values
	out(string(b))
	top := r.fakeResticFiles(name)
	host := filepath.Join(top, filepath.FromSlash(dir))
	fi, err := os.Lstat(host)
	if err != nil {
		return Result{}
	}
	if dir != "/" {
		out(fakeNode(dir, fi))
	}
	if !fi.IsDir() {
		return Result{}
	}
	var lines []string
	_ = filepath.WalkDir(host, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == host {
			return err
		}
		rel, _ := filepath.Rel(top, p) // p is under top
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		lines = append(lines, fakeNode("/"+filepath.ToSlash(rel), info))
		if d.IsDir() && !recursive {
			return filepath.SkipDir
		}
		return nil
	})
	sort.Strings(lines)
	for _, l := range lines {
		out(l)
	}
	return Result{}
}

// resticStream is ResticStream on the fake host.
func (r *DevRunner) resticStream(ctx context.Context, args, env []string, extra []*os.File, stdout, stderr func(string)) (int, error) {
	for _, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" || name == "LC_ALL" || name == "PATH" || strings.HasPrefix(name, "LD_") || strings.ContainsRune(kv, 0) {
			return -1, fmt.Errorf("refusing to run restic with environment variable %q", name)
		}
	}
	if stdout == nil {
		stdout = func(string) {}
	}
	if stderr == nil {
		stderr = func(string) {}
	}
	r.mu.Lock()
	if !r.Has("restic") {
		r.mu.Unlock()
		return -1, errors.New("restic is not installed on this server")
	}
	r.record("restic", args)
	if msg, ok := r.Fail["restic"]; ok {
		r.mu.Unlock()
		stderr(strings.TrimSpace(msg))
		return 1, nil
	}
	var res Result
	switch args[4] {
	case "ls":
		var lines []string
		res = r.fakeResticLs(args, func(l string) { lines = append(lines, l) })
		r.mu.Unlock()
		for _, l := range lines {
			stdout(l)
		}
	case "restore":
		id := args[len(args)-1]
		name, _, failed, ok := r.fakeResticBackup(args, id)
		pace := r.ResticPace
		r.mu.Unlock()
		if !ok {
			res = failed
			break
		}
		if len(extra) == 0 {
			return -1, errors.New("no folder to restore into")
		}
		p := unescapeInclude(strings.TrimPrefix(args[7], "--include="))
		code, err := fakeResticRestore(ctx, r.fakeResticFiles(name), p, fdPath(int(extra[0].Fd()))+strings.TrimPrefix(args[6], "/proc/self/fd/3"), pace, stdout)
		if err != nil || code != 0 {
			return code, err
		}
	default:
		r.mu.Unlock()
		return -1, fmt.Errorf("the fake restic answers only ls and restore here")
	}
	for _, l := range strings.Split(strings.TrimRight(res.Stderr, "\n"), "\n") {
		if l != "" {
			stderr(l)
		}
	}
	return res.Code, nil
}

// fakeResticRestore copies p out of the fake repository's files (top) into
// target under its full path, as restic restores, printing restic's JSON
// status lines, one file at a time, pace apart.
func fakeResticRestore(ctx context.Context, top, p, target string, pace time.Duration, out func(string)) (int, error) {
	src := filepath.Join(top, filepath.FromSlash(p))
	if _, err := os.Lstat(src); err != nil {
		// Nothing matched the include: restic restores nothing.
		out(`{"message_type":"summary","total_files":0,"files_restored":0,"total_bytes":0,"bytes_restored":0}`)
		return 0, nil
	}
	var files, total int64
	_ = filepath.WalkDir(src, func(_ string, d fs.DirEntry, err error) error {
		if err == nil {
			files++
			if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() {
				total += fi.Size()
			}
		}
		return nil
	})
	parent := filepath.Join(target, filepath.FromSlash(path.Dir(p)))
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return -1, err
	}
	steps := max(files, 1)
	for i := int64(1); i <= steps && pace > 0; i++ {
		status, _ := json.Marshal(map[string]any{"message_type": "status", "percent_done": float64(i-1) / float64(steps),
			"total_files": files, "files_restored": i - 1, "total_bytes": total, "bytes_restored": total * (i - 1) / steps})
		out(string(status))
		select {
		case <-ctx.Done():
			return -1, errors.New("restic was stopped")
		case <-time.After(pace):
		}
	}
	if err := copyTree(ctx, src, filepath.Join(target, filepath.FromSlash(p))); err != nil {
		if ctx.Err() != nil {
			return -1, errors.New("restic was stopped")
		}
		return 1, err
	}
	summary, _ := json.Marshal(map[string]any{"message_type": "summary", "total_files": files, "files_restored": files, "total_bytes": total, "bytes_restored": total})
	out(string(summary))
	return 0, nil
}
