package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The read-only status tools DevRunner answers from files in FakeDir, so dev
// mode and the demo go through the real parsers of internal/storage and
// internal/backup. A tool whose files are absent is not installed.
//
//	lsblk.json              lsblk
//	smartctl-<disk>.json    smartctl for /dev/<disk>, e.g. smartctl-sda.json
//	zpool-list.txt          zpool list (zpool counts as installed with it)
//	zpool-status.txt        zpool status -p
//	restic-<backup>.json    restic snapshots for the backup of that name
//	borg-<backup>.json      borg list
//	pbs-<backup>.json       proxmox-backup-client snapshot list
//	kopia-<backup>.json     kopia snapshot list
//	smbstatus.json          smbstatus --json
//	journal-smbd_audit.json journalctl -o json -t smbd_audit (the audit log)
//	btrfs-device-stats.json btrfs --format json device stats MOUNT: an
//	                        object from mount point to that output
//	vgs.json, pvs.json,     vgs, pvs and lvs --reportformat json (each is
//	lvs.json                installed with its file)
//
// testparm-smb.conf.txt, when present, is what testparm -s prints for a
// copy of smb.conf (the import reads it; testparm stays installed without
// it).
//
// A file may start with a line "# exit N": the tool then exits with status
// N, and the rest of the file is its output. <file>.stderr, when present, is
// what the tool prints on stderr.
var fakeTools = map[string]string{
	"lsblk": "lsblk.json", "smartctl": "smartctl-*.json", "zpool": "zpool-list.txt",
	"restic": "restic-*.json", "borg": "borg-*.json", "proxmox-backup-client": "pbs-*.json",
	"kopia": "kopia-*.json", "smbstatus": "smbstatus.json", "journalctl": "journal-smbd_audit.json",
	// smbd -b and avahi-browse (Time Machine): fake/avahi-browse.txt may
	// write the host's name as @HOST@.
	"smbd": "smbd-b.txt", "avahi-browse": "avahi-browse.txt",
	"btrfs": "btrfs-device-stats.json", "vgs": "vgs.json", "pvs": "pvs.json", "lvs": "lvs.json",
}

// The backup tools, the file name prefix of each, and the flag the
// repository follows on its command line.
var fakeBackupTools = map[string]struct{ prefix, repoFlag string }{
	"restic":                {"restic", "--repo"},
	"borg":                  {"borg", "--"},
	"proxmox-backup-client": {"pbs", "--repository"},
	"kopia":                 {"kopia", "--config-file"},
}

var (
	fakeExitRe = regexp.MustCompile(`^# exit (\d{1,3})\r?\n`)
	fakeNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// hasFake reports whether the files for a fake tool are present.
func (r *DevRunner) hasFake(tool string) bool {
	if r.FakeDir == "" {
		return false
	}
	matches, err := filepath.Glob(filepath.Join(r.FakeDir, fakeTools[tool]))
	return err == nil && len(matches) > 0
}

// fakeFile answers with FakeDir/name; ok is false when there is no such file.
func (r *DevRunner) fakeFile(name string) (res Result, ok bool, err error) {
	if !fakeNameRe.MatchString(name) {
		return Result{}, false, nil
	}
	data, err := os.ReadFile(filepath.Join(r.FakeDir, name))
	if errors.Is(err, os.ErrNotExist) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, fmt.Errorf("cannot read dev file fake/%s", name)
	}
	out := string(data)
	if m := fakeExitRe.FindStringSubmatch(out); m != nil {
		res.Code, _ = strconv.Atoi(m[1])
		out = out[len(m[0]):]
	}
	res.Stdout = out
	if e, err := os.ReadFile(filepath.Join(r.FakeDir, name+".stderr")); err == nil {
		res.Stderr = string(e)
	}
	return res, true, nil
}

// runFake answers lsblk, smartctl, zpool and smbstatus. Called with r.mu held.
func (r *DevRunner) runFake(tool string, args []string) (Result, error) {
	last := ""
	if len(args) > 0 {
		last = args[len(args)-1]
	}
	switch tool {
	case "lsblk", "smbstatus", "journalctl", "smbd", "vgs", "pvs", "lvs":
		res, _, err := r.fakeFile(fakeTools[tool])
		return res, err
	case "avahi-browse":
		res, _, err := r.fakeFile(fakeTools[tool])
		host, _ := hostname()
		short, _, _ := strings.Cut(host, ".")
		res.Stdout = strings.ReplaceAll(res.Stdout, "@HOST@", strings.ToUpper(short))
		return res, err
	case "btrfs":
		// btrfs-device-stats.json maps each mount point to what btrfs
		// --format json device stats prints for it.
		res, _, err := r.fakeFile(fakeTools[tool])
		if err != nil || res.Code != 0 {
			return res, err
		}
		var byMount map[string]json.RawMessage
		if json.Unmarshal([]byte(res.Stdout), &byMount) != nil {
			return Result{Code: 1, Stderr: "ERROR: dev file fake/btrfs-device-stats.json is not a JSON object\n"}, nil
		}
		out, ok := byMount[last]
		if !ok {
			return Result{Code: 1, Stderr: "ERROR: not a btrfs filesystem: " + last + "\n"}, nil
		}
		return Result{Stdout: string(out) + "\n"}, nil
	case "smartctl":
		disk := strings.TrimPrefix(last, "/dev/")
		res, ok, err := r.fakeFile("smartctl-" + disk + ".json")
		if err != nil || ok {
			return res, err
		}
		msg, _ := json.Marshal("Smartctl open device: " + last + " failed: No such device")
		return Result{Code: 2, Stdout: `{"smartctl":{"messages":[{"string":` + string(msg) + `,"severity":"error"}],"exit_status":2}}`}, nil
	case "zpool":
		name := "zpool-list.txt"
		if len(args) > 0 && args[0] == "status" {
			name = "zpool-status.txt"
		}
		res, ok, err := r.fakeFile(name)
		if err != nil || ok {
			return res, err
		}
		return Result{Code: 1, Stderr: "no pools available\n"}, nil
	}
	return Result{}, fmt.Errorf("%s is not installed", tool)
}

// RunEnv answers the backup tools from FakeDir. The repository on the
// command line is looked up in RepoNames to find the backup's file. Like
// ExecRunner.RunEnv it refuses entries that would override the base
// environment; the environment is never recorded, only the arguments.
func (r *DevRunner) RunEnv(_ context.Context, tool string, args []string, env []string, _ time.Duration) (Result, error) {
	for _, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			return Result{}, fmt.Errorf("refusing to run %s: an environment entry has no name", tool)
		}
		if name == "LC_ALL" || name == "PATH" || strings.HasPrefix(name, "LD_") || strings.ContainsRune(kv, 0) {
			return Result{}, fmt.Errorf("refusing to run %s with environment variable %q", tool, name)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	bt, ok := fakeBackupTools[tool]
	if !ok || !r.Has(tool) {
		return Result{}, fmt.Errorf("%s is not installed", tool)
	}
	r.record(tool, args)
	if msg, ok := r.Fail[tool]; ok {
		return Result{Stderr: msg, Code: 1}, nil
	}
	if tool == "restic" && len(args) > 4 && args[4] == "ls" {
		// Getting files back from a backup (devrestic.go).
		if err := CheckResticFilesArgs(args); err != nil {
			return Result{}, err
		}
		var out strings.Builder
		res := r.fakeResticLs(args, func(l string) { out.WriteString(l + "\n") })
		res.Stdout = out.String()
		return res, nil
	}
	repo := ""
	for i, a := range args {
		if a == bt.repoFlag && i+1 < len(args) {
			repo = args[i+1]
			break
		}
	}
	if name, ok := r.RepoNames[tool+" "+repo]; ok {
		res, found, err := r.fakeFile(bt.prefix + "-" + name + ".json")
		if err != nil || found {
			return res, err
		}
	}
	switch tool {
	case "restic":
		return Result{Code: 10, Stderr: "Fatal: repository does not exist: unable to open config file\n"}, nil
	case "borg":
		return Result{Code: 2, Stderr: "Repository " + repo + " does not exist.\n"}, nil
	case "kopia":
		return Result{Code: 1, Stderr: "open repository: repository is not connected. See https://kopia.io/docs/repositories/\n"}, nil
	}
	return Result{Code: 255, Stderr: "Error: unable to connect to the repository\n"}, nil
}

// AddRepo makes the fake backup tool of kind answer for repository from the
// file of the backup called name (restic-<name>.json, ...), as DevHost does
// for the backups in DIR/backups.json; for a backup set up on the page. The
// first backup on a repository keeps it.
func (r *DevRunner) AddRepo(kind, repository, name string) {
	tool, ok := backupTool[kind]
	if !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.RepoNames == nil {
		r.RepoNames = map[string]string{}
	}
	if _, dup := r.RepoNames[tool+" "+repository]; !dup {
		r.RepoNames[tool+" "+repository] = name
	}
}

// CallList returns a copy of Calls, safe to read while commands run.
func (r *DevRunner) CallList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.Calls...)
}

// record keeps the command's arguments, never its stdin or environment.
// Called with r.mu held.
func (r *DevRunner) record(tool string, args []string) {
	r.Calls = append(r.Calls, tool+" "+strings.Join(args, " "))
	if len(r.Calls) > maxCalls {
		r.Calls = append([]string(nil), r.Calls[len(r.Calls)-maxCalls:]...)
	}
}
