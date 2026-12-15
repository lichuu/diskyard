//go:build smbcontainer

package driver

// Keeps Unraid's file ownership through a real Samba: the account for user
// 99 is created the way the agent creates it, the shares of the Unraid
// fixture are mapped, given Unraid's ownership and rendered, and real
// smbclient sessions write into them. It changes the machine it runs on
// (accounts, /srv/unraid, smbd): run it only in the throwaway container of
// test/unraid_owner_smb.sh.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/render"
	"diskyard/internal/unraid"
)

const smbRoot = "/srv/unraid"

func TestContainerUnraidOwnershipOverSMB(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root in a throwaway container")
	}
	ctx := context.Background()
	h := NewLinux()

	// The account for user 99: fixed, no login, no password, no home, not a
	// share user.
	own, err := h.CreateUnraidOwner(ctx)
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if own.User != "unraid-nobody" || own.Group != "users" || !own.UserExists {
		t.Fatalf("owner = %+v", own)
	}
	passwd := sh(t, "getent passwd unraid-nobody")
	if want := "unraid-nobody:x:99:100:" + unraidOwnerComment + ":/nonexistent:/usr/sbin/nologin"; strings.TrimSpace(passwd) != want {
		t.Errorf("passwd = %q, want %q", passwd, want)
	}
	if shadow := strings.Split(sh(t, "getent shadow unraid-nobody"), ":"); len(shadow) < 2 || (shadow[1] != "!" && shadow[1] != "*" && !strings.HasPrefix(shadow[1], "!")) {
		t.Errorf("shadow password field = %q, want locked", shadow)
	}
	if _, err := os.Stat("/nonexistent"); err == nil {
		t.Error("a home folder was created")
	}
	if strings.Contains(sh(t, "getent group unraid-nobody || true"), "unraid-nobody") {
		t.Error("a group of its own was created")
	}
	// A second call uses it and creates nothing.
	if again, err := h.CreateUnraidOwner(ctx); err != nil || again.User != "unraid-nobody" {
		t.Fatalf("second create: %+v %v", again, err)
	}

	// Share users; the owner account can never become one.
	for _, u := range []string{"ann", "sam", "kim"} {
		if err := h.CreateUser(ctx, u, u+"-Passw0rd!"); err != nil {
			t.Fatalf("create %s: %v", u, err)
		}
	}
	if err := h.CreateUser(ctx, "unraid-nobody", "x-Passw0rd!"); err == nil || !strings.Contains(err.Error(), "cannot be a share user") {
		t.Errorf("owner as share user: %v", err)
	}
	if err := h.CreateUser(ctx, "root", "x-Passw0rd!"); err == nil {
		t.Error("root became a share user")
	}
	if users, _ := h.ListUsers(ctx); len(users) != 3 {
		t.Errorf("share users = %+v", users)
	}
	// With ID 99 taken by a share-free account, the preview offers it.
	if o, err := h.currentUnraidOwnership(ctx); err != nil || o.Problem != "" || !o.UserExists {
		t.Errorf("ownership after creating = %+v %v", o, err)
	}

	// The Unraid fixture's shares, as an import keeping the ownership makes
	// them. Their folders are Unraid's: 99:100, open.
	cfg, err := unraid.Read("../unraid/testdata/basic")
	if err != nil {
		t.Fatal(err)
	}
	imp := unraid.Map(cfg, smbRoot)
	var shares []domain.Share
	for _, im := range imp.Shares {
		if im.Share.Name != "films" && im.Share.Name != "papers" {
			continue
		}
		s := im.Share
		domain.KeepUnraidOwnership(&s, own)
		s.NFS = domain.NFSConfig{}
		shares = append(shares, s)
		if err := os.MkdirAll(s.Path, 0o777); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(s.Path, 0o777)
		_ = os.Chown(s.Path, 99, 100)
	}
	if len(shares) != 2 {
		t.Fatalf("shares = %+v", shares)
	}
	// A file already there is left as it is.
	old := filepath.Join(smbRoot, "films", "old.txt")
	if err := os.WriteFile(old, []byte("old\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	_ = os.Chown(old, 1234, 1234)

	conf := "[global]\n    server role = standalone server\n    map to guest = Bad User\n    guest account = nobody\n    smb ports = 445\n    disable netbios = yes\n" + render.Samba(shares)
	if err := os.WriteFile("/etc/samba/smb.conf", []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("smb.conf:\n%s", conf)
	smbd := exec.Command("smbd", "--foreground", "--no-process-group", "--debug-stdout")
	if err := smbd.Start(); err != nil {
		t.Fatalf("smbd: %v", err)
	}
	t.Cleanup(func() { _ = smbd.Process.Kill(); _, _ = smbd.Process.Wait() })
	waitForSMB(t, func() bool { _, err := smb("films", "", "ls"); return err == nil })

	src := filepath.Join(t.TempDir(), "in.txt")
	if err := os.WriteFile(src, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	put := func(share, user, name string) error {
		_, err := smb(share, user, fmt.Sprintf("put %s %s; mkdir %s.d", src, name, name))
		return err
	}

	// A guest and a signed-in user on the public share, and the writer of
	// the private one: every new file and folder is 99:100, 0666 and 0777.
	for _, w := range []struct{ share, user, name string }{
		{"films", "", "guest"}, {"films", "ann", "ann"}, {"papers", "ann", "ann"},
	} {
		if err := put(w.share, w.user, w.name); err != nil {
			t.Errorf("%s as %q: %v", w.share, w.user, err)
			continue
		}
		checkOwner(t, filepath.Join(smbRoot, w.share, w.name), 99, 100, 0o666)
		checkOwner(t, filepath.Join(smbRoot, w.share, w.name+".d"), 99, 100, 0o777)
	}

	// Access is still the original's: sam only reads papers, kim and
	// guests may not use it at all.
	if out, err := smb("papers", "sam", "ls"); err != nil {
		t.Errorf("sam cannot read papers: %v %s", err, out)
	}
	if err := put("papers", "sam", "sam"); err == nil {
		t.Error("sam, read-only, wrote to papers")
	}
	if _, err := os.Stat(filepath.Join(smbRoot, "papers", "sam")); err == nil {
		t.Error("sam's file exists")
	}
	for _, u := range []string{"kim", ""} {
		if out, err := smb("papers", u, "ls"); err == nil {
			t.Errorf("%q reached the private share: %s", u, out)
		}
	}

	// The file that was there keeps its owner and mode.
	checkOwner(t, old, 1234, 1234, 0o640)
}

// smb runs smbclient against a share as user ("" is a guest).
func smb(share, user, cmds string) (string, error) {
	args := []string{"//127.0.0.1/" + share, "-m", "SMB3", "-c", cmds}
	if user == "" {
		args = append(args, "-N")
	} else {
		args = append(args, "-U", user+"%"+user+"-Passw0rd!")
	}
	out, err := exec.Command("smbclient", args...).CombinedOutput()
	if err == nil && strings.Contains(string(out), "NT_STATUS_") {
		err = fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	return string(out), err
}

func checkOwner(t *testing.T, path string, uid, gid int, mode os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Errorf("%s: %v", path, err)
		return
	}
	st := fi.Sys().(*syscall.Stat_t)
	if int(st.Uid) != uid || int(st.Gid) != gid || fi.Mode().Perm() != mode {
		t.Errorf("%s is %d:%d %04o, want %d:%d %04o", path, st.Uid, st.Gid, fi.Mode().Perm(), uid, gid, mode)
	}
}

func sh(t *testing.T, cmd string) string {
	t.Helper()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
	return string(out)
}

func waitForSMB(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("smbd did not start")
}
