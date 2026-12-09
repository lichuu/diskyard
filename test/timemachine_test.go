//go:build integration

package integration

import (
	"bytes"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/render"
	"diskyard/internal/system"
)

func timeMachineSMB(maxGB int) model.SMB {
	return model.SMB{Enabled: true, Browseable: true, Access: model.AccessPrivate,
		Users: map[string]string{"alice": "rw"}, TimeMachine: true, TimeMachineMaxGB: maxGB}
}

// TestTestparmAcceptsTimeMachine: real Samba accepts Time Machine shares
// (without and with a size cap, and one with every switch that combines
// with it) beside ordinary ones in one file; testparm -s shows each with
// its fruit settings and one vfs objects line, and the ordinary shares
// with none.
func TestTestparmAcceptsTimeMachine(t *testing.T) {
	requireTool(t, "testparm")
	all := timeMachineSMB(0)
	all.Audit, all.WindowsACLs = true, true
	all.PreviousVersions, all.PreviousVersionsFrom = true, model.VersionsBtrfs
	st := &model.State{Shares: []model.Share{
		{Name: "timemachine", Path: "/srv/timemachine", SMB: timeMachineSMB(0)},
		{Name: "capped", Path: "/srv/capped", SMB: timeMachineSMB(2000)},
		{Name: "everything", Path: "/srv/everything", SMB: all},
		{Name: "plain", Path: "/srv/plain", SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic}},
	}}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "diskyard.conf")
	if err := os.WriteFile(file, []byte(render.Samba(st)), 0o644); err != nil {
		t.Fatal(err)
	}
	res := testparm(t, "-s", file)
	if res.Code != 0 {
		t.Fatalf("testparm exited %d:\n%s", res.Code, res.Stderr)
	}
	if strings.Contains(strings.ToLower(res.Stderr), "unknown parameter") {
		t.Errorf("testparm warned:\n%s", res.Stderr)
	}
	if got := sections(res.Stdout); !slices.Equal(got, []string{"capped", "everything", "plain", "timemachine"}) {
		t.Fatalf("sections %q\n%s", got, res.Stdout)
	}
	lower := strings.ToLower(res.Stdout)
	fruit := []string{"fruit:metadata = stream\n", "fruit:veto_appledouble = no\n", "fruit:wipe_intentionally_left_blank_rfork = yes\n",
		"fruit:delete_empty_adfiles = yes\n", "fruit:time machine = yes\n"}
	for name, want := range map[string][]string{
		"timemachine": append([]string{"vfs objects = fruit streams_xattr\n"}, fruit...),
		"capped":      append([]string{"vfs objects = fruit streams_xattr\n", "fruit:time machine max size = 2000g\n"}, fruit...),
		"everything":  append([]string{"vfs objects = full_audit shadow_copy2 fruit streams_xattr acl_xattr\n"}, fruit...),
	} {
		sec := sectionText(lower, name)
		if n := strings.Count(sec, "vfs objects"); n != 1 {
			t.Errorf("[%s] has %d vfs objects lines:\n%s", name, n, sec)
		}
		for _, w := range want {
			if !strings.Contains(sec, w) {
				t.Errorf("[%s] lacks %q in testparm -s:\n%s", name, w, sec)
			}
		}
	}
	if sec := sectionText(lower, "plain"); strings.Contains(sec, "vfs objects") || strings.Contains(sec, "fruit") {
		t.Errorf("[plain] got vfs settings:\n%s", sec)
	}
	// diskyard refuses a share whose modules are missing; logged, not
	// asserted, since what each image ships differs (Debian 13 has fruit
	// and streams_xattr in samba itself, Ubuntu 24.04 only with
	// samba-vfs-modules).
	sys := &system.System{Runner: runner}
	t.Logf("vfs module check for %v: %v", model.TimeMachineModules, sys.CheckVFSModules(model.TimeMachineModules))
}

// smbdBin is where the distribution put smbd.
func smbdBin(t *testing.T) string {
	t.Helper()
	for _, p := range []string{"/usr/sbin/smbd", "/usr/bin/smbd"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Fatal("smbd is not installed")
	return ""
}

// startSmbd runs smbd in the foreground and waits until it takes
// connections; the returned function stops it.
func startSmbd(t *testing.T) func() {
	t.Helper()
	if err := os.MkdirAll("/run/samba", 0o755); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	cmd := exec.Command(smbdBin(t), "--foreground", "--no-process-group")
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	for i := 0; i < 100; i++ {
		if c, err := net.DialTimeout("tcp", "127.0.0.1:445", 200*time.Millisecond); err == nil {
			_ = c.Close()
			return stop
		}
		time.Sleep(100 * time.Millisecond)
	}
	stop()
	t.Fatalf("smbd did not start listening:\n%s", log.String())
	return nil
}

// smbclient runs one smbclient command line against a share as user.
func smbclient(t *testing.T, share, user, password, commands string) (string, error) {
	t.Helper()
	out, err := exec.Command("smbclient", "//127.0.0.1/"+share, "-U", user+"%"+password, "-c", commands).CombinedOutput()
	return string(out), err
}

// announced reads what this host announces as _adisk._tcp, through the same
// avahi-browse call and parser diskyard uses.
func announced(t *testing.T) []string {
	t.Helper()
	res, err := runner.Run(ctx, "avahi-browse", []string{"--resolve", "--parsable", "--terminate", "--no-db-lookup", "_adisk._tcp"}, "")
	if err != nil || res.Code != 0 {
		t.Fatalf("avahi-browse: %v %d %s", err, res.Code, res.Stderr)
	}
	host, _ := os.Hostname()
	short, _, _ := strings.Cut(host, ".")
	names := []string{short}
	if len(short) > 15 {
		names = append(names, short[:15]) // the NetBIOS name Samba announces under
	}
	return system.AnnouncedShares(res.Stdout, names)
}

// waitAnnounced polls until what is announced is want, or gives up after a
// few seconds and returns what it last saw.
func waitAnnounced(t *testing.T, want []string) []string {
	t.Helper()
	var got []string
	for i := 0; i < 40; i++ {
		if got = announced(t); slices.Equal(got, want) {
			return got
		}
		time.Sleep(250 * time.Millisecond)
	}
	return got
}

// TestTimeMachineOverSMB runs real smbd on the generated file, as
// integration.sh sets the container up (avahi-daemon running over a
// private system bus, smbclient and avahi-utils installed):
//
//   - a share user signs in to the Time Machine share and writes a file;
//   - streams_xattr is loaded: a named stream is stored and listed;
//   - fruit is loaded: it refuses an AFP_AfpInfo stream that is not one,
//     which streams_xattr alone would store;
//   - the size cap is what the share reports as its size;
//   - smbd -b says Samba was built with Avahi, and Samba announces the
//     share as _adisk._tcp (read with avahi-browse through diskyard's own
//     parser);
//   - a share made a Time Machine share while smbd runs is not announced
//     after the reload diskyard does, only after smbd restarts, which is why
//     diskyard tells people to restart Samba.
func TestTimeMachineOverSMB(t *testing.T) {
	if os.Getenv("DISKYARD_INTEGRATION_ACCOUNTS") != "1" {
		t.Skip("creates real accounts and runs smbd; set DISKYARD_INTEGRATION_ACCOUNTS=1 on a disposable machine")
	}
	for _, tool := range []string{"testparm", "smbcontrol", "smbclient", "avahi-browse"} {
		if _, err := exec.LookPath(tool); err != nil && !runner.Has(tool) {
			t.Fatalf("%s is not installed; integration.sh installs it", tool)
		}
	}
	sys := &system.System{Cfg: system.DefaultConfig(), Runner: runner}
	if _, err := sys.Setup(); err != nil {
		t.Fatal(err)
	}
	const user, password = "tmtest", "tm password 1"
	if err := sys.AddUser(ctx, user, password); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sys.DeleteUser(ctx, user) })
	for _, d := range []string{"/srv/tm", "/srv/tm2"} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	tm := model.SMB{Enabled: true, Browseable: true, Access: model.AccessPrivate, Users: map[string]string{user: "rw"},
		TimeMachine: true, TimeMachineMaxGB: 5}
	plain := tm
	plain.TimeMachine, plain.TimeMachineMaxGB = false, 0
	st := &model.State{Shares: []model.Share{{Name: "tm", Path: "/srv/tm", SMB: tm}, {Name: "tm2", Path: "/srv/tm2", SMB: plain}}}
	if err := sys.CheckVFSModules(st.Shares[0].SMB.VFSModules()); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	stop := startSmbd(t)
	defer func() { stop() }()

	up := filepath.Join(t.TempDir(), "up.txt")
	if err := os.WriteFile(up, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := smbclient(t, "tm", user, password, "put "+up+" a.txt; ls")
	if err != nil || !strings.Contains(out, "a.txt") {
		t.Fatalf("sign in and write: %v\n%s", err, out)
	}
	// The cap is 5 GiB as Samba counts it: 5 * 1024 * 1024 blocks of 1 KiB.
	if !strings.Contains(out, "5242880 blocks of size 1024") {
		t.Errorf("the share does not report the 5G cap as its size:\n%s", out)
	}
	if _, err := smbclient(t, "tm", "nobody", "wrong", "ls"); err == nil {
		t.Error("a wrong user signed in")
	}
	out, err = smbclient(t, "tm", user, password, "put "+up+" a.txt:extra; allinfo a.txt")
	if err != nil || !strings.Contains(out, "[:extra:$DATA]") {
		t.Errorf("named stream (streams_xattr): %v\n%s", err, out)
	}
	bad := filepath.Join(t.TempDir(), "bad")
	if err := os.WriteFile(bad, bytes.Repeat([]byte("x"), 60), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _ = smbclient(t, "tm", user, password, "put "+bad+" a.txt:AFP_AfpInfo")
	if !strings.Contains(out, "NT_STATUS_INVALID_PARAMETER") {
		t.Errorf("fruit did not check the AFP_AfpInfo stream, so it is not loaded:\n%s", out)
	}
	// A share without Time Machine has no streams at all: the same name is
	// refused for another reason, so the answer above came from fruit.
	out, _ = smbclient(t, "tm2", user, password, "put "+up+" b.txt; put "+bad+" b.txt:AFP_AfpInfo")
	if !strings.Contains(out, "NT_STATUS_OBJECT_NAME_INVALID") {
		t.Errorf("a share without Time Machine took a stream:\n%s", out)
	}

	res, err := runner.Run(ctx, "smbd", []string{"-b"}, "")
	if err != nil || !strings.Contains(res.Stdout, "WITH_AVAHI_SUPPORT") {
		t.Fatalf("smbd -b does not say WITH_AVAHI_SUPPORT: %v\n%s", err, res.Stdout)
	}
	if got := waitAnnounced(t, []string{"tm"}); !slices.Equal(got, []string{"tm"}) {
		t.Fatalf("announced %q, want [tm]", got)
	}

	// Turn Time Machine on for tm2 while smbd runs: Apply reloads Samba,
	// which does not announce it.
	st.Shares[1].SMB.TimeMachine = true
	if _, err := sys.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if got := announced(t); !slices.Equal(got, []string{"tm"}) {
		t.Errorf("after a reload announced %q; Samba was expected to announce only tm until it restarts", got)
	}
	out, err = smbclient(t, "tm2", user, password, "put "+bad+" c.txt:AFP_AfpInfo")
	if !strings.Contains(out, "NT_STATUS_INVALID_PARAMETER") {
		t.Errorf("after the reload, new connections to tm2 do not load fruit: %v\n%s", err, out)
	}
	stop()
	stop = startSmbd(t)
	if got := waitAnnounced(t, []string{"tm", "tm2"}); !slices.Equal(got, []string{"tm", "tm2"}) {
		t.Errorf("after a restart announced %q, want [tm tm2]", got)
	}
}
