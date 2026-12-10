package repl

import (
	"reflect"
	"strings"
	"testing"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

var testKeys = Keys{Dir: "/var/lib/diskyard/secrets"}

const snapA = "diskyard-daily_2026-12-01_00.00.00Z"
const snapB = "diskyard-hourly_2026-12-02_13.00.00Z"

func TestShellSplitRoundTrip(t *testing.T) {
	for _, argv := range [][]string{
		{"env", FarPath, "zfs", "receive", "-u", "-s", "tank/copies/media"},
		{"a b", "it's", "$(id)", "`id`", "x;y", "\"q\"", "", "'", "''", "a'b'c", "-oProxyCommand=sh", "\\"},
	} {
		s := model.ShellJoin(argv)
		got, err := ShellSplit(s)
		if err != nil || !reflect.DeepEqual(got, argv) {
			t.Errorf("round trip of %q: %q, %v", argv, got, err)
		}
	}
	for _, bad := range []string{"zfs list", "'a' b", "'a'  'b'", "'a", "'a''b'", "'a' ;'b'", "'a'\n'b'"} {
		if _, err := ShellSplit(bad); err == nil {
			t.Errorf("%q split without an error", bad)
		}
	}
}

func TestFarCommand(t *testing.T) {
	tg := system.ReplicationTarget{Host: "backup.example.com", Port: 2222, User: "diskyard", Dataset: "backup/copies/my media"}
	c := Far(tg, testKeys, FarZFSReceive(tg.Dataset))
	if c.Tool != "ssh" {
		t.Fatalf("tool %s", c.Tool)
	}
	tail := c.Args[len(c.Args)-7:]
	want := []string{"-p", "2222", "-l", "diskyard", "--", "backup.example.com",
		"'env' '" + FarPath + "' 'zfs' 'receive' '-u' '-s' 'backup/copies/my media'"}
	if !reflect.DeepEqual(tail, want) {
		t.Errorf("ssh tail %q\nwant %q", tail, want)
	}
	for _, o := range []string{"BatchMode=yes", "StrictHostKeyChecking=yes", "UserKnownHostsFile=/var/lib/diskyard/secrets/replication_known_hosts", "IdentitiesOnly=yes"} {
		if !strings.Contains(strings.Join(c.Args, " "), "-o "+o) {
			t.Errorf("missing -o %s", o)
		}
	}
	if err := CheckCommand(c, testKeys); err != nil {
		t.Errorf("check: %v", err)
	}
	local := system.ReplicationTarget{Dataset: "backup/copies/media"}
	if c := Far(local, testKeys, FarZFSReceive(local.Dataset)); c.Tool != "zfs" || strings.Join(c.Args, " ") != "receive -u -s backup/copies/media" {
		t.Errorf("local %v", c)
	}
}

func TestCheckCommandAllows(t *testing.T) {
	tg := system.ReplicationTarget{Host: "192.0.2.10", User: "diskyard", Dataset: "tank/copies/media"}
	bt := system.ReplicationTarget{Host: "backup.example.com", User: "root", Path: "/srv/copies/it's here"}
	for _, c := range []Cmd{
		ZFSDataset("tank/media"),
		ZFSSourceList("tank/media"),
		ZFSSend(false, "", "tank/media@"+snapA, false),
		ZFSSend(false, "tank/media@"+snapA, "tank/media@"+snapB, true),
		ZFSSend(true, "tank/media#"+snapA, "tank/media@"+snapB, false),
		ZFSResume("1-abc123-def0-789", false),
		ZFSResume("fake-eyJhIjoxfQ", true),
		ZFSBookmark("tank/media@" + snapA),
		ZFSDestroy("tank/media#" + snapA),
		BtrfsShow("/srv/archive/.snapshots/" + snapA),
		BtrfsSend("", "/srv/archive/.snapshots/"+snapA),
		BtrfsSend("/srv/archive/.snapshots/"+snapA, "/srv/archive/.snapshots/"+snapB),
		Far(tg, testKeys, FarZFSProbe(tg.Dataset)),
		Far(tg, testKeys, FarZFSList(tg.Dataset)),
		Far(tg, testKeys, FarZFSAbort(tg.Dataset)),
		Far(tg, testKeys, FarZFSDestroy(tg.Dataset+"@"+snapA)),
		Far(bt, testKeys, FarBtrfsShow(bt.Path)),
		Far(bt, testKeys, FarBtrfsShow(bt.Path+"/"+snapA)),
		Far(bt, testKeys, FarBtrfsReceive(bt.Path)),
		Far(bt, testKeys, FarBtrfsDelete(bt.Path+"/"+snapA)),
		SSHTest(tg, testKeys),
		SSHTest(bt, testKeys),
		Keyscan("backup.example.com", 0),
		Keyscan("2001:db8::1", 2222),
		Keygen(testKeys),
		{"zfs", []string{"receive", "-u", "-s", "tank/copies/media"}},
		{"zfs", []string{"destroy", "tank/copies/media@" + snapA}},
	} {
		if err := CheckCommand(c, testKeys); err != nil {
			t.Errorf("%s refused: %v", c, err)
		}
	}
}

func TestCheckCommandRefuses(t *testing.T) {
	tg := system.ReplicationTarget{Host: "backup.example.com", User: "diskyard", Dataset: "tank/copies/media"}
	good := Far(tg, testKeys, FarZFSReceive(tg.Dataset))
	withCommand := func(s string) Cmd {
		c := Cmd{"ssh", append([]string(nil), good.Args...)}
		c.Args[len(c.Args)-1] = s
		return c
	}
	withArg := func(i int, s string) Cmd {
		c := Cmd{"ssh", append([]string(nil), good.Args...)}
		c.Args[len(c.Args)-7+i] = s
		return c
	}
	for _, c := range []Cmd{
		// Destroying anything diskyard did not make, or anything recursive.
		{"zfs", []string{"destroy", "tank/media@before-upgrade"}},
		{"zfs", []string{"destroy", "tank/media"}},
		{"zfs", []string{"destroy", "-r", "tank/media@" + snapA}},
		{"zfs", []string{"destroy", "tank/copies/media@" + snapA + ";rm -rf /"}},
		{"zfs", []string{"receive", "-F", "-u", "-s", "tank/copies/media"}},
		{"zfs", []string{"receive", "-u", "-s", "tank"}},
		{"zfs", []string{"send", "-R", "tank/media@" + snapA}},
		{"zfs", []string{"send", "-L", "-e", "-c", "-I", "tank/media@" + snapA, "tank/media@" + snapB}},
		{"zfs", []string{"send", "-L", "-e", "-c", "-i", "tank/other@" + snapA, "tank/media@" + snapB}},
		{"zfs", []string{"send", "-t", "$(id)"}},
		{"zfs", []string{"send", "-L", "-e", "-c", "tank/media@-oops"}},
		{"btrfs", []string{"subvolume", "delete", "/srv/archive"}},
		{"btrfs", []string{"subvolume", "delete", "/srv/copies/notmine"}},
		{"btrfs", []string{"send", "/srv/archive/.snapshots/" + snapA}},
		{"btrfs", []string{"receive", "-e", "/srv/copies"}},
		// Smuggling through the far command string.
		withCommand("'env' '" + FarPath + "' 'zfs' 'receive' '-u' '-s' 'tank/copies/media'; rm -rf /"),
		withCommand("'env' '" + FarPath + "' 'zfs' 'receive' '-u' '-s' 'tank/copies/media$(id)'"),
		withCommand("'env' '" + FarPath + "' 'zfs' 'receive' '-u' '-s' tank/copies/media"),
		withCommand("'zfs' 'receive' '-u' '-s' 'tank/copies/media'"),
		withCommand("'env' 'PATH=/tmp' 'zfs' 'receive' '-u' '-s' 'tank/copies/media'"),
		withCommand("'env' '" + FarPath + "' 'sh' '-c' 'id'"),
		withCommand("'env' '" + FarPath + "' 'zfs' 'destroy' '-r' 'tank/copies/media'"),
		withCommand("'env' '" + FarPath + "' 'zfs' 'receive' '-u' '-s' 'tank/copies/media'\n'id'"),
		withCommand("'env' '" + FarPath + "' 'zfs' 'receive' '-u' '-s' 'tank/copies/me'\\''dia'"),
		// Smuggling through the host, user or port.
		withArg(5, "-oProxyCommand=id"),
		withArg(5, "backup.example.com id"),
		withArg(3, "root;id"),
		withArg(3, "-oProxyCommand=id"),
		withArg(1, "22 -o"),
		withArg(1, "0"),
		withArg(4, "-v"),
		{"ssh", append([]string{"-o", "ProxyCommand=id"}, good.Args...)},
		{"ssh-keyscan", []string{"-T", "10", "-t", "ed25519,ecdsa,rsa", "-p", "22", "--", "-f/etc/passwd"}},
		{"ssh-keygen", []string{"-q", "-t", "ed25519", "-N", "", "-C", KeyComment, "-f", "/root/.ssh/id_ed25519"}},
		{"sh", []string{"-c", "id"}},
	} {
		if err := CheckCommand(c, testKeys); err == nil {
			t.Errorf("%s allowed", c)
		}
	}
}

func TestHostileNamesStayOneWord(t *testing.T) {
	// Names that pass validation but look hostile still reach the far
	// shell as exactly one word each.
	for _, ds := range []string{"tank/a b", "tank/x:y", "tank/-x"} {
		tg := system.ReplicationTarget{Host: "backup.example.com", User: "diskyard", Dataset: ds}
		c := Far(tg, testKeys, FarZFSReceive(ds))
		argv, err := ShellSplit(c.Args[len(c.Args)-1])
		if err != nil || argv[len(argv)-1] != ds || len(argv) != 7 {
			t.Errorf("%q became %q (%v)", ds, argv, err)
		}
		if err := CheckCommand(c, testKeys); err != nil {
			t.Errorf("%q refused: %v", ds, err)
		}
	}
	for _, p := range []string{"/srv/it's", "/srv/$(id)", "/srv/`id`", "/srv/a;b", "/srv/a \"b\""} {
		tg := system.ReplicationTarget{Host: "backup.example.com", User: "root", Path: p}
		c := Far(tg, testKeys, FarBtrfsReceive(p))
		argv, err := ShellSplit(c.Args[len(c.Args)-1])
		if err != nil || argv[len(argv)-1] != p || len(argv) != 5 {
			t.Errorf("%q became %q (%v)", p, argv, err)
		}
	}
}

func TestTargetValidation(t *testing.T) {
	for _, bad := range []system.ReplicationTarget{
		{},
		{Dataset: "tank/a", Path: "/srv/a"},
		{Host: "backup.example.com", Dataset: "tank/a"},
		{Host: "backup.example.com", User: "x", Port: 70000, Dataset: "tank/a"},
		{User: "x", Dataset: "tank/a"},
		{Host: "-oProxyCommand=x", User: "x", Dataset: "tank/a"},
		{Host: "backup.example.com", User: "x", Dataset: "tank"},
	} {
		if err := system.ValidateTarget(bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	ok := system.ReplicationTarget{Host: "2001:db8::1", Port: 2222, User: "diskyard", Dataset: "tank/copies/media"}
	if err := system.ValidateTarget(ok); err != nil {
		t.Fatal(err)
	}
	if ok.String() != "diskyard@[2001:db8::1]:2222:tank/copies/media" {
		t.Errorf("string %s", ok.String())
	}
}
