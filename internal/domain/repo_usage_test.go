package domain

import (
	"math"
	"strings"
	"testing"
)

func TestRepoWithoutLogin(t *testing.T) {
	for in, want := range map[string]string{
		" s3:https://h.example/b/r/ ":            "s3:https://h.example/b/r",
		"rest:https://user:pa55word@h:8000/nas":  "rest:https://h:8000/nas",
		"rest:https://user:pa/55word@h:8000/nas": "rest:https://h:8000/nas",
		"rest:https://user:pa@55word@h/nas":      "rest:https://h/nas",
		"rest:https://h:8000/a@b":                "rest:https://h:8000/a@b",
		"sftp://bob:pa55word@h:22//srv/r":        "sftp://bob@h:22//srv/r",
		"sftp:bob@h:/srv/r":                      "sftp:bob@h:/srv/r",
		"b2:bucket:nas":                          "b2:bucket:nas",
		"/":                                      "/",
	} {
		if got := RepoWithoutLogin(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if RepoID("rest:https://u:one@h/r") != RepoID("rest:https://u:two@h/r/") || RepoID("/srv/a") == RepoID("/srv/b") {
		t.Error("a repository's ID follows its address without the login")
	}
}

func TestHideRepoLogin(t *testing.T) {
	for in, want := range map[string]string{
		"rest:https://user:pa55word@h:8000/nas":    "rest:https://***@h:8000/nas",
		"rest:https://user:fir@SEC@h/nas":          "rest:https://***@h/nas",
		"rest:https://user:fir/SEC@h:8000/nas":     "rest:https://***@h:8000/nas",
		"rest:https://user:fir/S@EC@h:8000/nas":    "rest:https://***@h:8000/nas",
		"rest:https://user:fir SEC#?%@h:8000/nas/": "rest:https://***@h:8000/nas/",
		"rest:https://h:8000/a@b":                  "rest:https://h:8000/a@b",
		"s3:s3.amazonaws.com/bucket":               "s3:s3.amazonaws.com/bucket",
		"sftp:bob@h:/srv/r":                        "sftp:bob@h:/srv/r",
		"/mnt/a@b":                                 "/mnt/a@b",
		"sftp//u:fir/S@EC@h/dir":                   "sftp//***@h/dir",
		"sftp:/u:SEC@h/dir":                        "sftp:/***@h/dir",
		"s3:https:/u:SEC@h/b":                      "s3:https:/***@h/b",
		"rest:https//u:SEC@h/b":                    "rest:https//***@h/b",
		"rest:http:u:SEC@h/b":                      "rest:http:***@h/b",
		"https/u:SEC@h/b":                          "https/***@h/b",
		"sftp:h:backup@home":                       "sftp:h:backup@home",
		"sftp:bob@h:/srv/a@b":                      "sftp:bob@h:/srv/a@b",
		"sftp://h:22/a:b@c":                        "sftp://h:22/a:b@c",
		"rest:https://h:80/a@c":                    "rest:https://h:80/a@c",
		"rclone:remote:a@b":                        "rclone:remote:a@b",
		"":                                         "",
	} {
		if got := HideRepoLogin(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	repo := "rest:https://user:fir/SEC RET@h:8000/nas/"
	text := "open " + repo + ": no\nand rest:https://a:one@TWO@x.example/b, rest:https://c:three@y.example/d"
	want := "open rest:https://***@h:8000/nas/: no\nand rest:https://***@x.example/b, rest:https://***@y.example/d"
	if got := HideRepoLoginIn(text, repo); got != want {
		t.Errorf("%q, want %q", got, want)
	}
	for _, repo := range []string{"", "/", "/srv/r"} {
		if got := HideRepoLoginIn("a /srv/r b", repo); got != "a /srv/r b" {
			t.Errorf("%q: %q", repo, got)
		}
	}
}

func TestRepoCost(t *testing.T) {
	for repo, known := range map[string]bool{
		"b2:bucket:nas": true, "s3:https://s3.us-west-004.backblazeb2.com/b/r": true, "s3:s3.eu-central-003.backblazeb2.com/b": true,
		"s3://s3.us-west-004.backblazeb2.com/b": true, "s3:s3.amazonaws.com/b": false, "s3:https://backblazeb2.com.example.net/b": false,
		"/srv/backblazeb2.com": false, "rclone:b2:nas": false,
	} {
		p := DefaultRepoPrice(repo)
		if (p.PerTB != nil) != known || known && (*p.PerTB != 6.95 || p.FreeGB != 10) || !known && p.FreeGB != 0 {
			t.Errorf("%s: %+v", repo, p)
		}
	}
	p := DefaultRepoPrice("b2:bucket")
	for bytes, want := range map[int64]string{
		136_400_000_000 + 15_000_000_000: "about $0.98 a month", 4_200_000_000_000: "about $29 a month",
		9_000_000_000: "$0 a month", 10_100_000_000: "under $0.01 a month",
	} {
		if got := MonthlyWords(*p.Monthly(bytes)); got != want {
			t.Errorf("%d: %s, want %s", bytes, got, want)
		}
	}
	if (RepoPrice{}).Monthly(1) != nil {
		t.Error("a cost without a price")
	}
	n, neg, nan := 5.0, -1.0, math.NaN()
	for _, bad := range []RepoPrice{{PerTB: &neg}, {PerTB: &nan}, {PerTB: &n, FreeGB: -1}, {FreeGB: 10}} {
		if bad.Validate() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if err := (RepoPrice{PerTB: &n, FreeGB: 10}).Validate(); err != nil {
		t.Error(err)
	}
}

func TestDecimalSize(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 999: "999 B", 1000: "1.0 kB", 999_949: "999.9 kB", 999_950: "1.0 MB", 136_400_000_000: "136.4 GB", 4_200_000_000_000: "4.2 TB"} {
		if got := DecimalSize(n); got != want {
			t.Errorf("%d: %s, want %s", n, got, want)
		}
	}
	old := int64(15_000_000_000)
	s := RepoSize{CurrentBytes: 136_400_000_000, OldBytes: &old}
	if s.String() != "136.4 GB, and 15.0 GB in old versions" {
		t.Error(s)
	}
	if s.OldBytes = nil; !strings.Contains(s.String(), "unknown") {
		t.Error(s)
	}
}
