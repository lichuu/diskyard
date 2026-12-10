package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// FakeRemotes pretends remote folders on the fake host (dev and demo mode):
// systemctl reads the unit diskyard wrote under the fake host and "mounts"
// it by recording it in File, from which the mount table is made up. What
// fails is fixed, so the browser recipes can count on it:
//
//   - a server whose first label is "offline" (offline.example.com) cannot
//     be reached;
//   - an SMB password containing "wrong" is refused;
//   - an SMB share called "missing" does not exist;
//   - an NFS export containing "denied" refuses this server.
//
// Nothing here ever runs a command.
type FakeRemotes struct {
	// Root is the fake host's directory; File keeps the fake mounts.
	Root, File string
	mu         sync.Mutex
}

// fakeMounts is File.
type fakeMounts struct {
	// Mounts maps a folder, as on the host, to what is mounted there.
	Mounts map[string]fakeMount `json:"mounts"`
	// Enabled lists the enabled units.
	Enabled []string `json:"enabled"`
	// Said keeps what the last failed start of each unit said, for the
	// journal.
	Said map[string]string `json:"said"`
	// Missing lists mount helpers (cifs, nfs) to report as not installed.
	Missing []string `json:"missing"`
}

type fakeMount struct {
	What   string `json:"what"`
	Type   string `json:"type"`
	Autofs bool   `json:"autofs"`
	// Mounted is set while the remote filesystem itself is mounted (on
	// top of the automount, if there is one).
	Mounted bool `json:"mounted"`
}

func (f *FakeRemotes) load() (fakeMounts, error) {
	m := fakeMounts{Mounts: map[string]fakeMount{}, Said: map[string]string{}}
	data, err := os.ReadFile(f.File)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("the fake mounts file is damaged: %w", err)
	}
	if m.Mounts == nil {
		m.Mounts = map[string]fakeMount{}
	}
	if m.Said == nil {
		m.Said = map[string]string{}
	}
	return m, nil
}

func (f *FakeRemotes) save(m fakeMounts) error {
	sort.Strings(m.Enabled)
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(f.File, data, 0o600)
}

// SetFakeMounts writes the fake mounts file: the demo's seed. mounted
// maps a folder to its source and type; down lists folders whose last
// start failed with what it said.
func SetFakeMounts(file string, mounted map[string][2]string, enabled []string, said map[string]string) error {
	m := fakeMounts{Mounts: map[string]fakeMount{}, Enabled: enabled, Said: said}
	for where, w := range mounted {
		m.Mounts[where] = fakeMount{What: w[0], Type: w[1], Mounted: true}
	}
	return (&FakeRemotes{File: file}).save(m)
}

// unitFields reads What, Where, Type and Options from a unit file.
func unitFields(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok && !strings.HasPrefix(k, "#") {
			out[k] = v
		}
	}
	return out
}

func (f *FakeRemotes) Systemctl(_ context.Context, args ...string) (Result, error) {
	if err := CheckRemoteCommand("systemctl", args); err != nil {
		return Result{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	m, err := f.load()
	if err != nil {
		return Result{Stderr: err.Error(), Code: 1}, nil
	}
	if args[0] == "daemon-reload" {
		return Result{}, nil
	}
	for _, unit := range args[2:] {
		text, err := os.ReadFile(filepath.Join(f.Root, RemoteUnitDir, unit))
		if err != nil {
			return Result{Stderr: fmt.Sprintf("Failed to %s %s: Unit %s not found.", args[0], unit, unit), Code: 5}, nil
		}
		u := unitFields(string(text))
		where := u["Where"]
		cur := m.Mounts[where]
		switch args[0] {
		case "enable":
			if !containsString(m.Enabled, unit) {
				m.Enabled = append(m.Enabled, unit)
			}
		case "disable":
			var keep []string
			for _, e := range m.Enabled {
				if e != unit {
					keep = append(keep, e)
				}
			}
			m.Enabled = keep
		case "stop":
			if strings.HasSuffix(unit, ".automount") {
				cur.Autofs = false
			} else {
				cur.Mounted = false
			}
		case "start":
			if strings.HasSuffix(unit, ".automount") {
				if cur.Mounted {
					return Result{Stderr: "Job for " + unit + " failed.", Code: 1}, nil
				}
				cur.Autofs = true
				break
			}
			if msg := fakeMountError(u); msg != "" {
				m.Said[unit] = msg
				if err := f.save(m); err != nil {
					return Result{Stderr: err.Error(), Code: 1}, nil
				}
				return Result{Stderr: "Job for " + unit + " failed because the control process exited with error code.", Code: 1}, nil
			}
			delete(m.Said, unit)
			cur.What, cur.Type, cur.Mounted = u["What"], u["Type"], true
		}
		if cur.Autofs || cur.Mounted {
			m.Mounts[where] = cur
		} else {
			delete(m.Mounts, where)
		}
	}
	if err := f.save(m); err != nil {
		return Result{Stderr: err.Error(), Code: 1}, nil
	}
	return Result{}, nil
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// fakeMountError is what the mount helper would say, "" for a mount that
// works.
func fakeMountError(u map[string]string) string {
	what := u["What"]
	server := what
	if strings.HasPrefix(what, "//") {
		server, _, _ = strings.Cut(strings.TrimPrefix(what, "//"), "/")
	} else if i := strings.LastIndex(what, ":"); i > 0 {
		server = strings.Trim(what[:i], "[]")
	}
	first, _, _ := strings.Cut(server, ".")
	cifs := u["Type"] == "cifs"
	switch {
	case first == "offline" && cifs:
		return "mount error(113): could not connect to " + server + "\nUnable to find suitable address."
	case first == "offline":
		return "mount.nfs: Connection timed out"
	case cifs:
		for _, o := range strings.Split(u["Options"], ",") {
			if p, ok := strings.CutPrefix(o, "credentials="); ok {
				data, err := os.ReadFile(p)
				if err != nil {
					return "mount error(2): No such file or directory (the credentials file could not be read)"
				}
				for _, line := range strings.Split(string(data), "\n") {
					if pw, ok := strings.CutPrefix(line, "password="); ok && strings.Contains(pw, "wrong") {
						return "mount error(13): Permission denied\nRefer to the mount.cifs(8) manual page (e.g. man mount.cifs) and kernel log messages (dmesg)"
					}
				}
			}
		}
		if share := strings.SplitN(strings.TrimPrefix(what, "//"), "/", 3); len(share) > 1 && share[1] == "missing" {
			return "mount error(2): No such file or directory"
		}
	case strings.Contains(what, "denied"):
		return "mount.nfs: access denied by server while mounting " + what
	}
	return ""
}

func (f *FakeRemotes) Journal(_ context.Context, unit string, _ time.Time) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, err := f.load()
	if err != nil {
		return ""
	}
	return m.Said[unit]
}

// Mountinfo makes up the mount table: the fake host's root, then each
// fake mount, an automount below the remote filesystem when there is one.
// Paths are as on the host.
func (f *FakeRemotes) Mountinfo() ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, err := f.load()
	if err != nil {
		return nil, err
	}
	where := make([]string, 0, len(m.Mounts))
	for w := range m.Mounts {
		where = append(where, w)
	}
	sort.Strings(where)
	var b strings.Builder
	b.WriteString("1 0 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n")
	id := 100
	for _, w := range where {
		e := m.Mounts[w]
		parent := 1
		if e.Autofs {
			fmt.Fprintf(&b, "%d %d 0:%d / %s rw,relatime shared:%d - autofs systemd-1 rw,fd=50,pgrp=1\n", id, parent, id, escapeMount(w), id)
			parent = id
			id++
		}
		if e.Mounted {
			fmt.Fprintf(&b, "%d %d 0:%d / %s rw,nosuid,nodev,noexec,relatime shared:%d - %s %s rw\n", id, parent, id, escapeMount(w), id, e.Type, escapeMount(e.What))
			id++
		}
	}
	return []byte(b.String()), nil
}

// escapeMount writes a field as the kernel does in the mount table.
func escapeMount(s string) string {
	return strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`).Replace(s)
}

// Statfs answers with a fixed size for a folder that is mounted.
func (f *FakeRemotes) Statfs(path string) (RemoteSpace, error) {
	return RemoteSpace{Size: 4 << 40, Free: 1600 << 30, Avail: 1500 << 30}, nil
}

func (f *FakeRemotes) Helper(fstype string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, err := f.load()
	return err == nil && !containsString(m.Missing, fstype)
}
