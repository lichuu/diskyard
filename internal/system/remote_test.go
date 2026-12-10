package system

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/model"
	"diskyard/internal/render"
)

func TestParseMountinfoAwkward(t *testing.T) {
	data := strings.Join([]string{
		// The root, with optional fields.
		"22 1 8:1 / / rw,relatime shared:1 master:2 - ext4 /dev/sda1 rw",
		// A folder with a space and a backslash, from a share with a space.
		`100 22 0:50 / /srv/Team\040Files rw,nosuid shared:50 - cifs //nas.example.com/Team\040Files rw,vers=3.1.1`,
		// A bind mount: root is not "/".
		"101 22 8:1 /data/photos /srv/photos-bind rw - ext4 /dev/sda1 rw",
		// The same source mounted twice.
		"102 22 0:51 / /srv/a rw - nfs4 192.0.2.10:/export rw",
		"103 22 0:52 / /srv/b rw - nfs4 192.0.2.10:/export rw",
		// An automount with the real mount on top of it.
		"104 22 0:53 / /srv/auto rw - autofs systemd-1 rw,fd=50",
		"105 104 0:54 / /srv/auto rw - nfs [2001:db8::10]:/archive rw",
		// No optional fields at all, and a tab and a newline escaped.
		`106 22 0:55 / /srv/odd\011name\012x rw - nfs 192.0.2.11:/x rw`,
		// Lines that are not mounts are skipped, not fatal.
		"",
		"garbage",
		"x 22 0:1 / /srv/bad rw - nfs a:/b rw",
		"107 22 0:1 / /srv/no-separator rw nfs a:/b rw",
	}, "\n")
	got := ParseMountinfo(data)
	want := []Mount{
		{ID: 22, Parent: 1, Root: "/", MountPoint: "/", FSType: "ext4", Source: "/dev/sda1"},
		{ID: 100, Parent: 22, Root: "/", MountPoint: "/srv/Team Files", FSType: "cifs", Source: "//nas.example.com/Team Files"},
		{ID: 101, Parent: 22, Root: "/data/photos", MountPoint: "/srv/photos-bind", FSType: "ext4", Source: "/dev/sda1"},
		{ID: 102, Parent: 22, Root: "/", MountPoint: "/srv/a", FSType: "nfs4", Source: "192.0.2.10:/export"},
		{ID: 103, Parent: 22, Root: "/", MountPoint: "/srv/b", FSType: "nfs4", Source: "192.0.2.10:/export"},
		{ID: 104, Parent: 22, Root: "/", MountPoint: "/srv/auto", FSType: "autofs", Source: "systemd-1"},
		{ID: 105, Parent: 104, Root: "/", MountPoint: "/srv/auto", FSType: "nfs", Source: "[2001:db8::10]:/archive"},
		{ID: 106, Parent: 22, Root: "/", MountPoint: "/srv/odd\tname\nx", FSType: "nfs", Source: "192.0.2.11:/x"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d mounts: %+v", len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: %+v, want %+v", i, got[i], want[i])
		}
	}
	// The one a person sees at /srv/auto is the NFS mount on the automount.
	if m, ok := topAt(got, "/srv/auto"); !ok || m.ID != 105 {
		t.Errorf("top at /srv/auto: %+v %v", m, ok)
	}
	// The same source at two places: each place is its own.
	r := model.Remote{Protocol: model.RemoteNFS, Server: "192.0.2.10", Export: "/export", MountPoint: "/srv/b"}
	if m, ok := topAt(got, "/srv/b"); !ok || m.ID != 103 || !sameSource(r, m) {
		t.Errorf("top at /srv/b: %+v %v", m, ok)
	}
	smb := model.Remote{Protocol: model.RemoteSMB, Server: "NAS.example.com", Share: "Team Files", MountPoint: "/srv/Team Files"}
	if m, _ := topAt(got, "/srv/Team Files"); !sameSource(smb, m) {
		t.Errorf("the server's name in another case is the same source: %+v", m)
	}
	if m, _ := topAt(got, "/srv/a"); sameSource(smb, m) {
		t.Error("an NFS mount is not an SMB folder's source")
	}
}

func TestCheckRemoteCommand(t *testing.T) {
	ok := [][]string{
		{"systemctl", "daemon-reload"},
		{"systemctl", "start", "--", "srv-media.mount"},
		{"systemctl", "stop", "--", "srv-media.automount", "srv-media.mount"},
		{"systemctl", "enable", "--", `srv-off\x2dsite.mount`},
		{"systemctl", "disable", "--", "srv-media.mount"},
		{"journalctl", "--unit", "srv-media.mount", "--since", "@1700000000", "--lines", "8", "--no-pager", "--quiet", "--output", "cat"},
	}
	for _, c := range ok {
		if err := CheckRemoteCommand(c[0], c[1:]); err != nil {
			t.Errorf("%q: %v", c, err)
		}
	}
	bad := [][]string{
		{"systemctl", "start", "srv-media.mount"},
		{"systemctl", "start", "--"},
		{"systemctl", "restart", "--", "srv-media.mount"},
		{"systemctl", "start", "--", "diskyard.service"},
		{"systemctl", "start", "--", "-.mount"},
		{"systemctl", "start", "--", "srv-media.mount", "sshd.service"},
		{"systemctl", "mask", "--", "srv-media.mount"},
		{"systemctl", "start", "--", "srv/../etc.mount"},
		{"systemctl", "start", "--", `srv-a\X2Db.mount`},
		{"systemctl", "daemon-reload", "--now"},
		{"journalctl", "--unit", "srv-media.mount", "--since", "yesterday", "--lines", "8", "--no-pager", "--quiet", "--output", "cat"},
		{"journalctl", "--unit", "sshd.service", "--since", "@1", "--lines", "8", "--no-pager", "--quiet", "--output", "cat"},
		{"journalctl", "--unit", "srv-media.mount", "--since", "@1", "--lines", "800", "--no-pager", "--quiet", "--output", "cat"},
		{"mount", "-t", "cifs"},
	}
	for _, c := range bad {
		if err := CheckRemoteCommand(c[0], c[1:]); err == nil {
			t.Errorf("%q allowed", c)
		}
	}
}

// remoteHost is a fake host with a credentials file holding password.
func remoteHost(t *testing.T, password string) (*System, string) {
	t.Helper()
	sys := folderHost(t)
	creds := filepath.Join(sys.Root, "creds")
	if err := os.WriteFile(creds, []byte(render.RemoteCredentials("alice", password, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	return sys, creds
}

func smbRequest(creds, where string) RemoteRequest {
	return RemoteRequest{
		Remote: model.Remote{Protocol: model.RemoteSMB, Server: "nas.example.com", Share: "Photos", MountPoint: where,
			User: "alice", Owner: "alice", Group: "users"},
		Spec: render.RemoteMountSpec{UID: 1001, GID: 100, Credentials: creds},
	}
}

func unitText(t *testing.T, sys *System, unit string) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(sys.HostPath(remoteUnitPath(unit)))
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data), true
}

func state(t *testing.T, sys *System, r model.Remote) RemoteState {
	t.Helper()
	st, err := sys.RemoteStates(context.Background(), []model.Remote{r})
	if err != nil {
		t.Fatal(err)
	}
	return st[0]
}

func TestRemoteAddChangeRemove(t *testing.T) {
	sys, creds := remoteHost(t, "a good password")
	ctx := context.Background()
	req := smbRequest(creds, "/mnt/old-photos")
	made, err := sys.AddRemote(ctx, req)
	if err != nil || !made {
		t.Fatalf("add: %v made %v", err, made)
	}
	name := req.Remote.UnitName()
	text, ok := unitText(t, sys, name+".mount")
	if !ok || text != render.RemoteMountUnit(&req.Remote, req.Spec) {
		t.Fatalf("unit:\n%s", text)
	}
	if fi, err := os.Stat(sys.HostPath("/mnt/old-photos")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("folder: %v %v", fi, err)
	}
	if st := state(t, sys, req.Remote); st.State != RemoteConnected || st.Space == nil || st.Problem != "" {
		t.Fatalf("state %+v", st)
	}
	// Adding it again is refused: its unit is there.
	if _, err := sys.AddRemote(ctx, req); err == nil || !strings.Contains(err.Error(), "not in its list") {
		t.Errorf("add twice: %v", err)
	}

	// A change that works: read-only now, and on demand.
	next := req
	next.Remote.ReadOnly, next.Remote.OnDemand = true, true
	if err := sys.ChangeRemote(ctx, req, next); err != nil {
		t.Fatal(err)
	}
	if text, _ := unitText(t, sys, name+".mount"); !strings.Contains(text, ",ro,") || strings.Contains(text, "[Install]") {
		t.Errorf("changed unit:\n%s", text)
	}
	if _, ok := unitText(t, sys, name+".automount"); !ok {
		t.Error("no automount unit")
	}
	if st := state(t, sys, next.Remote); st.State != RemoteWaiting {
		t.Errorf("on demand: %+v", st)
	}

	// A change that fails puts the old settings back and connects them.
	broken := next
	broken.Remote.Server = "offline.example.com"
	err = sys.ChangeRemote(ctx, next, broken)
	var mf *MountFailure
	if !errors.As(err, &mf) || !strings.Contains(mf.Hint, "could not be reached") {
		t.Fatalf("broken change: %v", err)
	}
	if text, _ := unitText(t, sys, name+".mount"); !strings.Contains(text, "What=//nas.example.com/Photos") {
		t.Errorf("old unit not put back:\n%s", text)
	}
	if st := state(t, sys, next.Remote); st.State != RemoteWaiting {
		t.Errorf("after a failed change: %+v", st)
	}

	// Back to connected at start-up: the automount unit goes.
	if err := sys.ChangeRemote(ctx, next, req); err != nil {
		t.Fatal(err)
	}
	if _, ok := unitText(t, sys, name+".automount"); ok {
		t.Error("automount unit left behind")
	}

	// Remove: units, mount and the folder diskyard made all go.
	req.MadeFolder = true
	if err := sys.RemoveRemote(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, ok := unitText(t, sys, name+".mount"); ok {
		t.Error("unit left behind")
	}
	if _, err := os.Stat(sys.HostPath("/mnt/old-photos")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("folder left behind: %v", err)
	}
	if out, err := sys.OutsideRemotes(nil); err != nil || len(out) != 0 {
		t.Errorf("still mounted: %+v %v", out, err)
	}
}

// A mount that fails leaves nothing: no unit, no folder made for it, no
// mount; the error carries what the helper said and a hint.
func TestRemoteAddRollsBack(t *testing.T) {
	for _, c := range []struct {
		name, password, share, server, hint string
	}{
		{"wrong password", "a wrong password", "Photos", "nas.example.com", "refused the user name or password"},
		{"no such share", "fine", "missing", "nas.example.com", "has no share called missing"},
		{"server off", "fine", "Photos", "offline.example.com", "could not be reached"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sys, creds := remoteHost(t, c.password)
			req := smbRequest(creds, "/mnt/new")
			req.Remote.Share, req.Remote.Server = c.share, c.server
			_, err := sys.AddRemote(context.Background(), req)
			var mf *MountFailure
			if !errors.As(err, &mf) || !strings.Contains(mf.Hint, c.hint) {
				t.Fatalf("%v", err)
			}
			if strings.Contains(err.Error(), c.password) {
				t.Errorf("the password is in the error: %v", err)
			}
			if _, ok := unitText(t, sys, req.Remote.UnitName()+".mount"); ok {
				t.Error("unit left behind")
			}
			if _, err := os.Stat(sys.HostPath("/mnt/new")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("folder left behind: %v", err)
			}
		})
	}
	// An existing empty folder is used and kept after a failure.
	sys, creds := remoteHost(t, "a wrong one")
	if err := os.Mkdir(sys.HostPath("/mnt/kept"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.AddRemote(context.Background(), smbRequest(creds, "/mnt/kept")); err == nil {
		t.Fatal("added with a wrong password")
	}
	if fi, err := os.Stat(sys.HostPath("/mnt/kept")); err != nil || fi.Mode().Perm() != 0o750 {
		t.Errorf("the folder that was there: %v %v", fi, err)
	}
}

func TestRemoteNFSAddAndState(t *testing.T) {
	sys := folderHost(t)
	ctx := context.Background()
	r := model.Remote{Protocol: model.RemoteNFS, Server: "2001:db8::10", Export: "/archive", MountPoint: "/srv/archive", ReadOnly: true}
	if _, err := sys.AddRemote(ctx, RemoteRequest{Remote: r}); err != nil {
		t.Fatal(err)
	}
	if st := state(t, sys, r); st.State != RemoteConnected {
		t.Fatalf("%+v", st)
	}
	denied := model.Remote{Protocol: model.RemoteNFS, Server: "192.0.2.10", Export: "/denied", MountPoint: "/srv/denied"}
	_, err := sys.AddRemote(ctx, RemoteRequest{Remote: denied})
	var mf *MountFailure
	if !errors.As(err, &mf) || !strings.Contains(mf.Hint, "add this server's address to that export") {
		t.Fatalf("%v", err)
	}
	// Stopped by hand: down, saying why from the journal.
	if err := sys.systemctl(ctx, "stop", "--", r.UnitName()+".mount"); err != nil {
		t.Fatal(err)
	}
	if st := state(t, sys, r); st.State != RemoteDown || !strings.Contains(st.Problem, "is not connected to 2001:db8::10") {
		t.Errorf("%+v", st)
	}
	if err := sys.ConnectRemote(ctx, RemoteRequest{Remote: r}); err != nil {
		t.Fatal(err)
	}
	if st := state(t, sys, r); st.State != RemoteConnected {
		t.Errorf("after connect: %+v", st)
	}
}

func TestRemoteRefusals(t *testing.T) {
	sys, creds := remoteHost(t, "fine")
	ctx := context.Background()
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(sys.HostPath(path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sys.HostPath(path), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(sys.HostPath("/mnt/real/sub/file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	write("/etc/systemd/system/mnt-byhand.mount", "[Mount]\nWhat=//x/y\nWhere=/mnt/byhand\n")
	write("/usr/lib/systemd/system/mnt-packaged.mount", "[Mount]\nWhere=/mnt/packaged\n")
	write("/etc/systemd/system/mnt-left.mount", render.RemoteHeader+"\n[Mount]\nWhere=/mnt/left\n")
	write("/etc/fstab", "# a comment\nUUID=abc / ext4 defaults 0 1\n//nas.example.com/x /mnt/in\\040fstab cifs credentials=/root/c 0 0\n")
	for where, want := range map[string]string{
		"/mnt/real/sub":     "is not empty",
		"/mnt/link":         "link",
		"/mnt/file":         "",
		"/mnt":              "share root itself",
		"/outside/x":        "",
		"/mnt/byhand":       "/etc/systemd/system/mnt-byhand.mount already mounts something at /mnt/byhand, and diskyard did not write it",
		"/mnt/packaged":     "/usr/lib/systemd/system/mnt-packaged.mount already mounts something",
		"/mnt/left":         "left from an interrupted change",
		"/mnt/in fstab":     "line 3 of /etc/fstab already mounts something at /mnt/in fstab",
		"/mnt/real/sub/x/y": "",
	} {
		_, err := sys.AddRemote(ctx, smbRequest(creds, where))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", where, err, want)
		}
	}
	// Nothing was made or mounted on the way.
	if out, err := sys.OutsideRemotes(nil); err != nil || len(out) != 0 {
		t.Errorf("mounted: %+v %v", out, err)
	}
	// Bad requests never reach the host.
	bad := smbRequest(creds, "/mnt/new")
	bad.Spec.UID = 0
	if _, err := sys.AddRemote(ctx, bad); err == nil {
		t.Error("uid 0 accepted")
	}
	bad = smbRequest("relative/creds", "/mnt/new")
	if _, err := sys.AddRemote(ctx, bad); err == nil {
		t.Error("a relative credentials path accepted")
	}
	bad = smbRequest(creds+",uid=0", "/mnt/new")
	if _, err := sys.AddRemote(ctx, bad); err == nil {
		t.Error("an option in the credentials path accepted")
	}
	if _, err := os.Stat(sys.HostPath("/mnt/new")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused request made its folder: %v", err)
	}
}

// What is mounted outside diskyard is listed, and only that.
func TestOutsideRemotes(t *testing.T) {
	sys := folderHost(t)
	fake := sys.Remotes.(*FakeRemotes)
	ours := model.Remote{Protocol: model.RemoteNFS, Server: "192.0.2.10", Export: "/a", MountPoint: "/srv/ours"}
	err := SetFakeMounts(fake.File, map[string][2]string{
		"/srv/ours":       {"192.0.2.10:/a", "nfs"},
		"/srv/by hand":    {"//files.example.com/old", "cifs"},
		"/srv/elsewhere2": {"192.0.2.12:/b", "nfs4"},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := sys.OutsideRemotes([]model.Remote{ours})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].MountPoint != "/srv/by hand" || out[0].Source != "//files.example.com/old" || out[1].FSType != "nfs4" {
		t.Errorf("%+v", out)
	}
}

// blockingStatfs is a host whose size read blocks until released.
type blockingStatfs struct {
	*FakeRemotes
	calls   chan string
	release chan struct{}
}

func (b blockingStatfs) Statfs(path string) (RemoteSpace, error) {
	b.calls <- path
	<-b.release
	return RemoteSpace{}, nil
}

// A server that does not answer is not answering after the wait, and a
// second look while the first is stuck does not start another read. No
// sleep: the wait is zero and the read is held until released.
func TestStatfsBounded(t *testing.T) {
	sys := folderHost(t)
	r := model.Remote{Protocol: model.RemoteNFS, Server: "192.0.2.10", Export: "/a", MountPoint: "/srv/stuck"}
	if _, err := sys.AddRemote(context.Background(), RemoteRequest{Remote: r}); err != nil {
		t.Fatal(err)
	}
	b := blockingStatfs{FakeRemotes: sys.Remotes.(*FakeRemotes), calls: make(chan string, 4), release: make(chan struct{})}
	sys.Remotes = b
	old := statfsWait
	defer func() { statfsWait = old }()
	statfsWait = 0
	if st := state(t, sys, r); st.State != RemoteNotAnswering || !strings.Contains(st.Problem, "does not answer") {
		t.Fatalf("%+v", st)
	}
	<-b.calls
	if st := state(t, sys, r); st.State != RemoteNotAnswering {
		t.Fatalf("%+v", st)
	}
	select {
	case p := <-b.calls:
		t.Errorf("a second read of %s started while the first was stuck", p)
	default:
	}
	close(b.release)
}

func TestMountHint(t *testing.T) {
	smb := model.Remote{Protocol: model.RemoteSMB, Server: "nas.example.com", Share: "x"}
	nfs := model.Remote{Protocol: model.RemoteNFS, Server: "nas.example.com", Export: "/x"}
	for said, want := range map[string]string{
		"mount error(13): Permission denied":               "refused the user name or password",
		"mount error(2): No such file or directory":        "has no share called x",
		"mount error(113): could not connect":              "could not be reached",
		"mount error(95): Operation not supported":         "leave the version automatic",
		"mount: wrong fs type, bad option, bad superblock": "install cifs-utils",
		"something nobody has seen":                        "",
	} {
		if got := mountHint(smb, said); !strings.Contains(got, want) || (want == "" && got != "") {
			t.Errorf("smb %q: %q", said, got)
		}
	}
	for said, want := range map[string]string{
		"mount.nfs: access denied by server while mounting x":                     "add this server's address",
		"mount.nfs: Connection timed out":                                         "could not be reached",
		"mount.nfs: requested NFS version or transport protocol is not supported": "leave the version automatic",
		"mount: unknown filesystem type 'nfs'":                                    "nfs-common",
	} {
		if got := mountHint(nfs, said); !strings.Contains(got, want) {
			t.Errorf("nfs %q: %q", said, got)
		}
	}
}
