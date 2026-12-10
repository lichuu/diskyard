package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/model"
	"diskyard/internal/render"
)

var ctx = context.Background()

func newSys(t *testing.T) (*System, *DevRunner, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"mnt/media", "etc/samba"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := NewDevRunner()
	s := &System{Cfg: DevConfig(dir), Runner: r}
	writeFile(t, s.Cfg.SambaMain, "[global]\n")
	return s, r, dir
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s should not exist (err=%v)", path, err)
	}
}

func bothState(dir string) *model.State {
	return &model.State{Shares: []model.Share{{
		Name: "media", Path: filepath.Join(dir, "mnt/media"),
		SMB: model.SMB{Enabled: true, Access: model.AccessPublic},
		NFS: model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "*", Squash: model.SquashRoot}}},
	}}}
}

func calledTool(r *DevRunner, tool string) int {
	n := 0
	for _, c := range r.Calls {
		if c == tool || strings.HasPrefix(c, tool+" ") {
			n++
		}
	}
	return n
}

func TestApplySuccess(t *testing.T) {
	s, r, dir := newSys(t)
	st := bothState(dir)
	warnings, err := s.Apply(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings %v", warnings)
	}
	if got := readFile(t, s.Cfg.SambaInclude); got != render.Samba(st) {
		t.Fatalf("include file:\n%s", got)
	}
	if got := readFile(t, s.Cfg.NFSExports); got != render.NFS(st) {
		t.Fatalf("exports file:\n%s", got)
	}
	assertMissing(t, s.Cfg.SambaInclude+".new")
	want := []string{
		"testparm -s " + s.Cfg.SambaInclude + ".new",
		"exportfs -ra",
		"smbcontrol all reload-config",
	}
	if !slices.Equal(r.Calls, want) {
		t.Fatalf("calls %q, want %q", r.Calls, want)
	}
	for _, p := range []string{s.Cfg.SambaInclude, s.Cfg.NFSExports} {
		fi, _ := os.Stat(p)
		if fi.Mode().Perm() != 0o644 {
			t.Fatalf("%s has mode %v", p, fi.Mode().Perm())
		}
	}
	if status := s.Status(ctx, st); !status.InSync || len(status.Drift) != 0 {
		t.Fatalf("status after apply: %+v", status)
	}
}

func TestApplyRefusesInvalidState(t *testing.T) {
	s, r, dir := newSys(t)
	st := bothState(dir)
	st.Shares[0].Path = "/mnt/x\n[evil]"
	_, err := s.Apply(ctx, st)
	var in *InputError
	if !errors.As(err, &in) {
		t.Fatalf("want InputError, got %v", err)
	}
	assertMissing(t, s.Cfg.SambaInclude)
	assertMissing(t, s.Cfg.NFSExports)
	if len(r.Calls) != 0 {
		t.Fatalf("ran commands for an invalid state: %q", r.Calls)
	}
}

func TestApplyTestparmFailureChangesNothing(t *testing.T) {
	s, r, dir := newSys(t)
	const oldSamba = "# old samba\n[old]\n\tpath = /mnt/old\n"
	const oldNFS = "# old exports\n"
	writeFile(t, s.Cfg.SambaInclude, oldSamba)
	writeFile(t, s.Cfg.NFSExports, oldNFS)
	r.Fail = map[string]string{"testparm": "Unknown parameter encountered: \"bogus\"\nline two\n"}

	_, err := s.Apply(ctx, bothState(dir))
	if err == nil || !strings.Contains(err.Error(), "Samba rejected") || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("got %v", err)
	}
	if got := readFile(t, s.Cfg.SambaInclude); got != oldSamba {
		t.Fatalf("include file changed:\n%s", got)
	}
	if got := readFile(t, s.Cfg.NFSExports); got != oldNFS {
		t.Fatalf("exports file changed:\n%s", got)
	}
	assertMissing(t, s.Cfg.SambaInclude+".new")
	if calledTool(r, "exportfs") != 0 || calledTool(r, "smbcontrol") != 0 {
		t.Fatalf("services touched after testparm failed: %q", r.Calls)
	}
}

func TestApplyExportfsFailureRestoresPrevious(t *testing.T) {
	s, r, dir := newSys(t)
	const oldSamba = "# old samba\n"
	const oldNFS = "# old exports\n/mnt/old *(ro)\n"
	writeFile(t, s.Cfg.SambaInclude, oldSamba)
	writeFile(t, s.Cfg.NFSExports, oldNFS)
	// The change's reload fails and the old file's does not, so the
	// change brought the problem.
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" && n == 1 {
			return Result{Code: 1, Stderr: "exportfs: bad option"}, true
		}
		return Result{}, false
	}}

	_, err := s.Apply(ctx, bothState(dir))
	if err == nil || !strings.Contains(err.Error(), "NFS server rejected") {
		t.Fatalf("got %v", err)
	}
	if got := readFile(t, s.Cfg.NFSExports); got != oldNFS {
		t.Fatalf("exports not restored:\n%s", got)
	}
	if got := readFile(t, s.Cfg.SambaInclude); got != oldSamba {
		t.Fatalf("include changed although the change failed:\n%s", got)
	}
	assertMissing(t, s.Cfg.SambaInclude+".new")
	if n := s.Runner.(*hookRunner).counts["exportfs"]; n != 2 {
		t.Fatalf("want exportfs run for the change and the rollback, got %d: %q", n, r.Calls)
	}
}

func TestApplyExportfsFailureRemovesNewFile(t *testing.T) {
	s, r, dir := newSys(t)
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" && n == 1 {
			return Result{Code: 1, Stderr: "exportfs: bad option"}, true
		}
		return Result{}, false
	}}
	if _, err := s.Apply(ctx, bothState(dir)); err == nil {
		t.Fatal("want error")
	}
	assertMissing(t, s.Cfg.NFSExports)
	assertMissing(t, s.Cfg.SambaInclude)
	assertMissing(t, s.Cfg.SambaInclude+".new")
}

func TestApplyMissingTools(t *testing.T) {
	s, r, dir := newSys(t)
	r.Missing = map[string]bool{"testparm": true, "exportfs": true, "smbcontrol": true}

	if _, err := s.Apply(ctx, &model.State{}); err != nil {
		t.Fatalf("nothing to export with no tools should succeed, got %v", err)
	}
	assertMissing(t, s.Cfg.SambaInclude)
	assertMissing(t, s.Cfg.NFSExports)

	smbOnly := bothState(dir)
	smbOnly.Shares[0].NFS.Enabled = false
	if _, err := s.Apply(ctx, smbOnly); err == nil || !strings.Contains(err.Error(), "Samba isn't installed") {
		t.Fatalf("SMB share without Samba: got %v", err)
	}
	nfsOnly := bothState(dir)
	nfsOnly.Shares[0].SMB.Enabled = false
	if _, err := s.Apply(ctx, nfsOnly); err == nil || !strings.Contains(err.Error(), "NFS server isn't installed") {
		t.Fatalf("NFS share without exportfs: got %v", err)
	}
	assertMissing(t, s.Cfg.NFSExports)

	// Samba present, NFS absent: an SMB-only state is fine.
	r.Missing = map[string]bool{"exportfs": true}
	if _, err := s.Apply(ctx, smbOnly); err != nil {
		t.Fatalf("SMB-only without NFS server: %v", err)
	}
	assertMissing(t, s.Cfg.NFSExports)
}

func TestApplyEmptiesFilesWhenSharesRemoved(t *testing.T) {
	s, _, dir := newSys(t)
	if _, err := s.Apply(ctx, bothState(dir)); err != nil {
		t.Fatal(err)
	}
	empty := &model.State{}
	if _, err := s.Apply(ctx, empty); err != nil {
		t.Fatal(err)
	}
	if readFile(t, s.Cfg.SambaInclude) != render.Samba(empty) || readFile(t, s.Cfg.NFSExports) != render.NFS(empty) {
		t.Fatal("files not emptied")
	}
}

func TestApplyReloadFailureIsAWarning(t *testing.T) {
	s, r, dir := newSys(t)
	r.Fail = map[string]string{"smbcontrol": "Can't find pid for destination 'all'"}
	warnings, err := s.Apply(ctx, bothState(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 {
		t.Fatalf("warnings %v", warnings)
	}
	if readFile(t, s.Cfg.SambaInclude) != render.Samba(bothState(dir)) {
		t.Fatal("include not written")
	}
}

func TestStatusDrift(t *testing.T) {
	s, _, dir := newSys(t)
	st := bothState(dir)
	if status := s.Status(ctx, st); status.InSync {
		t.Fatal("in sync before anything was written")
	}
	if _, err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	writeFile(t, s.Cfg.NFSExports, "# hand edited\n")
	status := s.Status(ctx, st)
	if status.InSync || !slices.Equal(status.Drift, []string{s.Cfg.NFSExports}) {
		t.Fatalf("status %+v", status)
	}
	if !status.Samba.Installed || status.Samba.Active != "active" {
		t.Fatalf("samba status %+v", status.Samba)
	}
	if s.Status(ctx, &model.State{}).Drift == nil {
		t.Fatal("drift must be an empty list, not null")
	}
}

func TestCheckPath(t *testing.T) {
	s, _, dir := newSys(t)
	root := filepath.Join(dir, "mnt")
	writeFile(t, filepath.Join(root, "file"), "x")
	if err := os.Symlink(filepath.Join(root, "media"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "media", "sub dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "elsewhere"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "mntx"), 0o755); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		path    string
		wantErr string
	}{
		{filepath.Join(root, "media"), ""},
		{filepath.Join(root, "media", "sub dir"), ""},
		{filepath.Join(root, "missing"), "does not exist"},
		{filepath.Join(root, "file"), "isn't a directory"},
		{filepath.Join(root, "link"), "symbolic link"},
		{filepath.Join(root, "link", "sub dir"), "symbolic link"},
		{filepath.Join(root, "escape"), "symbolic link"},
		{filepath.Join(dir, "elsewhere"), "outside the allowed share roots"},
		// A sibling whose name starts with the root's name is not inside it.
		{filepath.Join(dir, "mntx"), "outside the allowed share roots"},
		{root, "share root itself"},
		{dir, "outside the allowed share roots"},
	}
	for _, tt := range tests {
		err := s.CheckPath(tt.path)
		if tt.wantErr == "" && err != nil {
			t.Errorf("%s: want ok, got %v", tt.path, err)
		}
		if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
			t.Errorf("%s: want error containing %q, got %v", tt.path, tt.wantErr, err)
		}
	}
}

func TestSetup(t *testing.T) {
	s, _, _ := newSys(t)
	const main = "[global]\n\tworkgroup = WORKGROUP"
	writeFile(t, s.Cfg.SambaMain, main)
	if err := os.Chmod(s.Cfg.SambaMain, 0o640); err != nil {
		t.Fatal(err)
	}

	changed, err := s.Setup()
	if err != nil || !changed {
		t.Fatalf("first setup: changed=%v err=%v", changed, err)
	}
	after := readFile(t, s.Cfg.SambaMain)
	if !strings.HasPrefix(after, main+"\n") {
		t.Fatalf("existing content not kept as is:\n%s", after)
	}
	if strings.Count(after, "include = "+s.Cfg.SambaInclude) != 1 {
		t.Fatalf("include line not added once:\n%s", after)
	}
	if fi, _ := os.Stat(s.Cfg.SambaMain); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode changed to %v", fi.Mode().Perm())
	}
	if readFile(t, s.Cfg.SambaInclude) != render.Samba(&model.State{}) {
		t.Fatal("include file not created empty")
	}

	changed, err = s.Setup()
	if err != nil || changed {
		t.Fatalf("second setup: changed=%v err=%v", changed, err)
	}
	if readFile(t, s.Cfg.SambaMain) != after {
		t.Fatal("second setup changed smb.conf")
	}
	if !s.Status(ctx, &model.State{}).IncludePresent {
		t.Fatal("include not reported present")
	}
}

func TestSetupRecognisesExistingLineInAnyCase(t *testing.T) {
	s, _, _ := newSys(t)
	main := "[global]\n   Include=" + s.Cfg.SambaInclude + "  \n"
	writeFile(t, s.Cfg.SambaMain, main)
	changed, err := s.Setup()
	if err != nil || changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if readFile(t, s.Cfg.SambaMain) != main {
		t.Fatal("smb.conf changed")
	}
}

func TestSetupCreatesMinimalMainWhenMissing(t *testing.T) {
	s, _, dir := newSys(t)
	// As on Arch: no smb.conf and not even /etc/samba.
	if err := os.RemoveAll(filepath.Join(dir, "etc/samba")); err != nil {
		t.Fatal(err)
	}
	changed, err := s.Setup()
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	main := readFile(t, s.Cfg.SambaMain)
	for _, want := range []string{"[global]", "server role = standalone server", "map to guest = Bad User", "include = " + s.Cfg.SambaInclude} {
		if strings.Count(main, want) != 1 {
			t.Fatalf("smb.conf lacks %q once:\n%s", want, main)
		}
	}
	if strings.Index(main, "[global]") > strings.Index(main, "include =") {
		t.Fatal("include line must come after [global]")
	}
	if fi, _ := os.Stat(s.Cfg.SambaMain); fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if !s.Status(ctx, &model.State{}).IncludePresent {
		t.Fatal("include not reported present")
	}
	changed, err = s.Setup()
	if err != nil || changed {
		t.Fatalf("second setup: changed=%v err=%v", changed, err)
	}
	if readFile(t, s.Cfg.SambaMain) != main {
		t.Fatal("second setup changed smb.conf")
	}
}

func TestStatusSambaUnitName(t *testing.T) {
	tests := []struct {
		name              string
		units             map[string]string
		wantUnit, wantSmb string
		wantNFS           string
	}{
		{"debian smbd", map[string]string{"smbd": "active", "nfs-server": "inactive"}, "smbd", "active", "inactive"},
		{"arch smb", map[string]string{"smb": "active"}, "smb", "active", "unknown"},
		{"arch smb stopped", map[string]string{"smb": "failed", "nfs-server": "active"}, "smb", "failed", "active"},
		{"none", map[string]string{}, "", "unknown", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, r, _ := newSys(t)
			r.Units = tt.units
			st := s.Status(ctx, &model.State{})
			if st.Samba.Unit != tt.wantUnit || st.Samba.Active != tt.wantSmb || st.NFS.Active != tt.wantNFS {
				t.Fatalf("got samba %+v nfs %+v", st.Samba, st.NFS)
			}
		})
	}
	s, r, _ := newSys(t)
	r.Missing = map[string]bool{"systemctl": true}
	if st := s.Status(ctx, &model.State{}); st.Samba.Active != "unknown" || st.Samba.Unit != "" {
		t.Fatalf("without systemctl: %+v", st.Samba)
	}
}

// hookRunner lets a test replace the result of one particular call, by tool
// and the number of times that tool has been called (1-based).
type hookRunner struct {
	*DevRunner
	hook   func(n int, tool string) (Result, bool)
	counts map[string]int
}

func (h *hookRunner) Run(ctx context.Context, tool string, args []string, stdin string) (Result, error) {
	if h.counts == nil {
		h.counts = map[string]int{}
	}
	h.counts[tool]++
	if res, ok := h.hook(h.counts[tool], tool); ok {
		return res, nil
	}
	return h.DevRunner.Run(ctx, tool, args, stdin)
}

func TestApplyRollbackReloadFailureIsReported(t *testing.T) {
	s, r, dir := newSys(t)
	const oldNFS = "# old exports\n"
	writeFile(t, s.Cfg.NFSExports, oldNFS)
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" {
			return Result{Stderr: fmt.Sprintf("exportfs failure %d", n), Code: 1}, true
		}
		return Result{}, false
	}}
	_, err := s.Apply(ctx, bothState(dir))
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	for _, want := range []string{"rejected the exports: exportfs failure 1", "restoring the previous state also failed", "couldn't reload it", "exportfs failure 2"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q does not say %q", msg, want)
		}
	}
	if readFile(t, s.Cfg.NFSExports) != oldNFS {
		t.Fatal("old exports not put back")
	}
}

func TestApplyRollbackWriteFailureIsReported(t *testing.T) {
	s, r, dir := newSys(t)
	writeFile(t, s.Cfg.NFSExports, "# old exports\n")
	exportsDir := filepath.Dir(s.Cfg.NFSExports)
	t.Cleanup(func() { _ = os.Chmod(exportsDir, 0o755) })
	s.Runner = &hookRunner{DevRunner: r, hook: func(n int, tool string) (Result, bool) {
		if tool == "exportfs" && n == 1 {
			// The new file is in place; make the directory read-only so
			// putting the old one back cannot work.
			if err := os.Chmod(exportsDir, 0o555); err != nil {
				t.Error(err)
			}
			return Result{Stderr: "bad export", Code: 1}, true
		}
		return Result{}, false
	}}
	newNFS := render.NFS(bothState(dir))
	_, err := s.Apply(ctx, bothState(dir))
	if err == nil {
		t.Fatal("want error")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions, so the rollback cannot be made to fail")
	}
	msg := err.Error()
	for _, want := range []string{"rejected the exports: bad export", "restoring the previous state also failed", "couldn't be restored and was left in its new state"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q does not say %q", msg, want)
		}
	}
	if readFile(t, s.Cfg.NFSExports) != newNFS {
		t.Fatal("the error says the new file was left, but it was not")
	}
}

func TestIncludeUnreadable(t *testing.T) {
	s, _, _ := newSys(t)
	if err := os.Remove(s.Cfg.SambaMain); err != nil {
		t.Fatal(err)
	}
	st := s.Status(ctx, &model.State{})
	if st.IncludePresent || st.IncludeError != "" {
		t.Fatalf("missing smb.conf: %+v", st)
	}
	// A directory in its place cannot be read as a file.
	if err := os.Mkdir(s.Cfg.SambaMain, 0o755); err != nil {
		t.Fatal(err)
	}
	st = s.Status(ctx, &model.State{})
	if st.IncludePresent || !strings.Contains(st.IncludeError, "couldn't read") {
		t.Fatalf("unreadable smb.conf: %+v", st)
	}
	if _, err := s.Setup(); err == nil || !strings.Contains(err.Error(), "couldn't read") {
		t.Fatalf("setup on unreadable smb.conf: %v", err)
	}
}

func TestSetupFollowsSymlink(t *testing.T) {
	s, _, dir := newSys(t)
	real := filepath.Join(dir, "real", "smb.conf")
	writeFile(t, real, "[global]\n")
	if err := os.Remove(s.Cfg.SambaMain); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, s.Cfg.SambaMain); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.Setup(); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	fi, err := os.Lstat(s.Cfg.SambaMain)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("smb.conf is no longer a symbolic link")
	}
	if !strings.Contains(readFile(t, real), "include = "+s.Cfg.SambaInclude) {
		t.Fatal("the link target was not changed")
	}
	if changed, err := s.Setup(); err != nil || changed {
		t.Fatalf("second setup: changed=%v err=%v", changed, err)
	}

	if err := os.Remove(real); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Setup(); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("dangling link: %v", err)
	}
	if fi, err := os.Lstat(s.Cfg.SambaMain); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("a dangling link was replaced")
	}
}

func TestHandWrittenSection(t *testing.T) {
	s, _, _ := newSys(t)
	writeFile(t, s.Cfg.SambaMain, "[global]\n#[media]\n  ;[media]\n[homes]\n\t[My Files] # trailing\n[ Photos ]\n")
	for name, want := range map[string]string{"media": "", "HOMES": "homes", "my files": "My Files", "photos": "Photos", "other": ""} {
		got, err := s.HandWrittenSection(name)
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, want)
		}
	}
}
