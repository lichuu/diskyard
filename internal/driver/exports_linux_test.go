package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// An exportfs that replaces its state file only when the exports differ, as
// the real one does, and complains when told to.
const fakeExportfs = `#!/bin/sh
echo run >>"$D/runs"
[ -e "$D/complain" ] && cat "$D/complain" >&2
[ -e "$D/fail" ] && exit 1
[ -e "$D/hang" ] && { cat "$D"/etc/exports.d/*.exports >"$D/etab"; rm "$D/hang"; exec sleep 60; }
cat "$D"/etc/exports.d/*.exports >"$D/etab.tmp"
if cmp -s "$D/etab.tmp" "$D/etab"; then rm "$D/etab.tmp"; else mv "$D/etab.tmp" "$D/etab"; fi
`

func TestSavingAnSMBShareLeavesUnchangedExportsAlone(t *testing.T) {
	nfs := func(host string) domain.NFSConfig {
		return domain.NFSConfig{Enabled: true, Clients: []domain.NFSClient{{Host: host, Squash: "root"}}}
	}
	type env struct {
		dir    string
		shares []domain.Share
		h      *LinuxHost
		t      *testing.T
	}
	write := func(e *env, name, text string) {
		if err := os.WriteFile(filepath.Join(e.dir, name), []byte(text), 0o644); err != nil {
			e.t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		// before the first save, between the two, and whether the second runs exportfs
		first, change func(*env)
		runs          bool
	}{
		{name: "SMB comment", change: func(e *env) {}},
		{name: "SMB part of a share that has both", first: func(e *env) { e.shares[1].SMB = e.shares[0].SMB }, change: func(e *env) {
			e.shares[0].Comment, e.shares[1].SMB.Access = "", "readonly"
		}},
		{name: "NFS part of a share that has both", first: func(e *env) { e.shares[1].SMB = e.shares[0].SMB }, change: func(e *env) {
			e.shares[1].NFS.Clients = []domain.NFSClient{{Host: "desk.example", Squash: "root", ReadOnly: true}}
		}, runs: true},
		{name: "same shares applied again", change: func(e *env) { e.shares[0].Comment = "" }, runs: true},
		{name: "NFS client changed", change: func(e *env) { e.shares[1].NFS = nfs("other.example") }, runs: true},
		{name: "NFS share deleted", change: func(e *env) { e.shares = e.shares[:1] }, runs: true},
		{name: "NFS turned off", change: func(e *env) { e.shares[1].NFS.Enabled, e.shares[1].SMB = false, e.shares[0].SMB }, runs: true},
		{name: "NFS share moved", change: func(e *env) {
			p := filepath.Join(e.dir, "srv", "moved")
			if err := os.Mkdir(p, 0o755); err != nil {
				e.t.Fatal(err)
			}
			e.shares[1].Path = p
		}, runs: true},
		{name: "our file edited by hand", change: func(e *env) { write(e, "etc/exports.d/diskyard.exports", "# gone\n") }, runs: true},
		{name: "/etc/exports edited", change: func(e *env) { write(e, "etc/exports", "/x *(ro)\n") }, runs: true},
		{name: "another file in exports.d", change: func(e *env) { write(e, "etc/exports.d/x.exports", "/x *(ro)\n") }, runs: true},
		{name: "NFS settings edited", change: func(e *env) { write(e, "etc/nfs.conf", "[nfsd]\nthreads=2\n") }, runs: true},
		{name: "live exports changed by someone else", change: func(e *env) { write(e, "etab", "") }, runs: true},
		{name: "exports withdrawn with exportfs -u and put back", change: func(e *env) {
			live := filepath.Join(e.dir, "etab")
			data, err := os.ReadFile(live)
			if err != nil {
				e.t.Fatal(err)
			}
			write(e, "etab.other", string(data))
			if err := os.Rename(filepath.Join(e.dir, "etab.other"), live); err != nil {
				e.t.Fatal(err)
			}
		}, runs: true},
		{name: "live exports gone", change: func(e *env) { _ = os.Remove(filepath.Join(e.dir, "etab")) }, runs: true},
		{name: "a client name was not found", first: func(e *env) { write(e, "complain", "exportfs: Failed to resolve desk.example\n") }, change: func(e *env) {}, runs: true},
		{name: "live exports kept elsewhere", first: func(e *env) { write(e, "etc/nfs.conf", "[exportd]\n State-directory-path = /x\n") }, change: func(e *env) {}, runs: true},
		{name: "the agent restarted", change: func(e *env) { e.h = NewLinux() }, runs: true},
		{name: "a save failed in between", change: func(e *env) {
			shares := []domain.Share{e.shares[0], e.shares[1]}
			shares[1].NFS = nfs("bad.example")
			write(e, "fail", "")
			if _, err := e.h.applyShares(e.t.Context(), exportsTestConfig(e.dir), shares); err == nil {
				e.t.Fatal("a refused exportfs was accepted")
			}
			_ = os.Remove(filepath.Join(e.dir, "fail"))
		}, runs: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, d := range []string{"bin", "etc/exports.d", "srv/a", "srv/b"} {
				if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "bin/exportfs"), []byte(strings.ReplaceAll(fakeExportfs, "$D", dir)), 0o755); err != nil {
				t.Fatal(err)
			}
			tools, etc, live := toolDirs, nfsEtcDir, nfsLiveFile
			t.Cleanup(func() { toolDirs, nfsEtcDir, nfsLiveFile = tools, etc, live })
			toolDirs, nfsEtcDir, nfsLiveFile = []string{filepath.Join(dir, "bin")}, filepath.Join(dir, "etc"), filepath.Join(dir, "etab")

			e := &env{dir: dir, h: NewLinux(), t: t, shares: []domain.Share{
				{ID: "sh_a", Name: "a", Path: filepath.Join(dir, "srv/a"), SMB: domain.SMBConfig{Enabled: true, Access: "public"}},
				{ID: "sh_b", Name: "b", Path: filepath.Join(dir, "srv/b"), NFS: nfs("desk.example")},
			}}
			save := func() {
				t.Helper()
				if _, err := e.h.ApplyShares(t.Context(), exportsTestConfig(dir), e.shares); err != nil {
					t.Fatal(err)
				}
			}
			runs := func() int {
				data, _ := os.ReadFile(filepath.Join(dir, "runs"))
				return strings.Count(string(data), "run")
			}
			if tc.first != nil {
				tc.first(e)
			}
			save()
			if runs() != 1 {
				t.Fatalf("the first save ran exportfs %d times, want once", runs())
			}
			e.shares[0].Comment = "changed"
			tc.change(e)
			before := runs()
			save()
			if got := runs() > before; got != tc.runs {
				t.Fatalf("exportfs ran: %v, want %v", got, tc.runs)
			}
			text, _ := os.ReadFile(filepath.Join(dir, "smb.conf"))
			if e.shares[0].Comment != "" && !strings.Contains(string(text), "changed") {
				t.Fatal("the SMB change was not written")
			}
		})
	}
}

func exportsTestConfig(dir string) domain.SystemConfig {
	return domain.SystemConfig{
		SambaInclude: filepath.Join(dir, "smb.conf"),
		NFSExports:   filepath.Join(dir, "etc/exports.d/diskyard.exports"),
		ShareRoots:   []string{filepath.Join(dir, "srv")},
	}
}

// A change that exportfs refused is tried again by the next save.
func TestRefusedExportsAreTriedAgain(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"bin", "etc/exports.d", "srv/a"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "bin/exportfs"), []byte(strings.ReplaceAll(fakeExportfs, "$D", dir)), 0o755); err != nil {
		t.Fatal(err)
	}
	tools, etc, live := toolDirs, nfsEtcDir, nfsLiveFile
	t.Cleanup(func() { toolDirs, nfsEtcDir, nfsLiveFile = tools, etc, live })
	toolDirs, nfsEtcDir, nfsLiveFile = []string{filepath.Join(dir, "bin")}, filepath.Join(dir, "etc"), filepath.Join(dir, "etab")
	sh := domain.Share{ID: "sh_a", Name: "a", Path: filepath.Join(dir, "srv/a"), SMB: domain.SMBConfig{Enabled: true, Access: "public"}}
	h := NewLinux()
	if _, err := h.ApplyShares(t.Context(), exportsTestConfig(dir), []domain.Share{sh}); err != nil {
		t.Fatal(err)
	}
	sh.NFS = domain.NFSConfig{Enabled: true, Clients: []domain.NFSClient{{Host: "desk.example", Squash: "root"}}}
	fail := filepath.Join(dir, "fail")
	if err := os.WriteFile(fail, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := h.ApplyShares(t.Context(), exportsTestConfig(dir), []domain.Share{sh}); err == nil {
			t.Fatal("a refused exportfs was accepted")
		}
	}
	_ = os.Remove(fail)
	sh.Comment = "changed"
	if _, err := h.ApplyShares(t.Context(), exportsTestConfig(dir), []domain.Share{sh}); err != nil {
		t.Fatal(err)
	}
	if text, _ := os.ReadFile(nfsLiveFile); !strings.Contains(string(text), "desk.example") {
		t.Fatalf("the export is not live after the retry: %q", text)
	}
}

// The old exports are served again when the caller leaves while exportfs takes over new ones.
func TestExportsAreTakenBackWhenTheCallerLeaves(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"bin", "etc/exports.d", "srv/a"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "bin/exportfs"), []byte(strings.ReplaceAll(fakeExportfs, "$D", dir)), 0o755); err != nil {
		t.Fatal(err)
	}
	tools, etc, live := toolDirs, nfsEtcDir, nfsLiveFile
	t.Cleanup(func() { toolDirs, nfsEtcDir, nfsLiveFile = tools, etc, live })
	toolDirs, nfsEtcDir, nfsLiveFile = []string{filepath.Join(dir, "bin")}, filepath.Join(dir, "etc"), filepath.Join(dir, "etab")
	sh := domain.Share{ID: "sh_a", Name: "a", Path: filepath.Join(dir, "srv/a"), NFS: domain.NFSConfig{Enabled: true, Clients: []domain.NFSClient{{Host: "desk.example", Squash: "root"}}}}
	h := NewLinux()
	if _, err := h.ApplyShares(t.Context(), exportsTestConfig(dir), []domain.Share{sh}); err != nil {
		t.Fatal(err)
	}
	hang := filepath.Join(dir, "hang")
	if err := os.WriteFile(hang, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	go func() {
		for fileExists(hang) {
			time.Sleep(time.Millisecond)
		}
		leave()
	}()
	sh.NFS.Clients[0].Host = "stranger.example"
	if _, err := h.ApplyShares(ctx, exportsTestConfig(dir), []domain.Share{sh}); err == nil {
		t.Fatal("an exportfs that was stopped was accepted")
	}
	if text, _ := os.ReadFile(nfsLiveFile); !strings.Contains(string(text), "desk.example") || strings.Contains(string(text), "stranger.example") {
		t.Fatalf("live after the caller left: %q", text)
	}
}
