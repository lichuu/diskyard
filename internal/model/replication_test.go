package model

import (
	"strings"
	"testing"
)

func TestValidateReplHost(t *testing.T) {
	for _, ok := range []string{"backup.example.com", "backup", "192.0.2.10", "2001:db8::1", "backup.example.com."} {
		if err := ValidateReplHost(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-oProxyCommand=x", "-p", "a b", "host;id", "host$(id)", "`id`", "a'b", "a\"b",
		"host\nother", "fe80::1%eth0", "user@host", "host:22", "[2001:db8::1]", "-", "a_b.example.com", strings.Repeat("a", 254)} {
		if err := ValidateReplHost(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateSSHUser(t *testing.T) {
	for _, ok := range []string{"diskyard", "_backup", "zfs-recv", "root"} {
		if err := ValidateSSHUser(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-l", "Root", "a b", "a;b", "$(id)", "a'b", "9user", "user@host", strings.Repeat("a", 33)} {
		if err := ValidateSSHUser(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateZFSDataset(t *testing.T) {
	for _, ok := range []string{"tank/copies", "tank/copies/media", "backup/a b/c", "tank/x:y.z_w-v", "tank/-odd"} {
		if err := ValidateZFSDataset(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "tank", "-tank/x", "1tank/x", "mirror/x", "c0/x", "tank//x", "tank/x/", "tank/../x",
		"tank/x@snap", "tank/x#bm", "tank/x;id", "tank/$(id)", "tank/`id`", "tank/a'b", "tank/a\nb", "tank/ x", "tank/x ",
		"tank/" + strings.Repeat("a", 260)} {
		if err := ValidateZFSDataset(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateBtrfsTarget(t *testing.T) {
	for _, ok := range []string{"/srv/copies/media", "/mnt/back up/x", "/srv/it's"} {
		if err := ValidateBtrfsTarget(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "/", "relative/x", "/srv/../etc", "/srv/x/", "/srv/a\nb", "/srv/a\x00b"} {
		if err := ValidateBtrfsTarget(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"plain":       "'plain'",
		"it's":        `'it'\''s'`,
		"$(id)":       "'$(id)'",
		"a b;c":       "'a b;c'",
		"`x`":         "'`x`'",
		"":            "''",
		"'":           `''\'''`,
		`"q"\`:        `'"q"\'`,
		"-oProxy=x y": "'-oProxy=x y'",
	}
	for in, want := range cases {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %s, want %s", in, got, want)
		}
	}
	if got := ShellJoin([]string{"zfs", "receive", "-u", "tank/a b"}); got != "'zfs' 'receive' '-u' 'tank/a b'" {
		t.Errorf("ShellJoin = %s", got)
	}
}
