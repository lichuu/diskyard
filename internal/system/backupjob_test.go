package system

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestJobValidation loads configs whose one backup has a job, each changed
// in one way from a valid one, and checks the message names the problem.
func TestJobValidation(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{
			"name": "offsite", "kind": "restic", "repository": "/srv/repo", "env_file": "/etc/diskyard/offsite.env",
			"job": map[string]any{
				"schedule": map[string]any{"at": "02:30"},
				"sources": []any{
					map[string]any{"path": "/srv/documents", "require_content": true},
					map[string]any{"lvm_snapshot": "vg0/data"},
					map[string]any{"pull": "backup@router.example.com:/etc/config/"},
				},
				"retention": map[string]any{"keep_daily": 7, "prune_on": "sun", "max_unused": "5%"},
				"verify":    map[string]any{"schedule": map[string]any{"at": "12:00", "day_of_month": 1}, "read_data_subset": "1/5", "restore_sample": true},
				"heartbeat": map[string]any{"kind": "gatus", "url_env": "GATUS_URL", "token_env": "GATUS_TOKEN", "endpoint": "backups_offsite"},
				"before":    []any{[]any{"/usr/bin/systemctl", "stop", "app.service"}},
			},
		}
	}
	job := func(b map[string]any) map[string]any { return b["job"].(map[string]any) }
	src := func(b map[string]any, i int) map[string]any { return job(b)["sources"].([]any)[i].(map[string]any) }
	cases := []struct {
		name   string
		change func(b map[string]any)
		want   string // "" means valid
	}{
		{"valid", func(map[string]any) {}, ""},
		{"days", func(b map[string]any) {
			job(b)["schedule"] = map[string]any{"at": "23:00", "days": []any{"mon", "fri"}}
		}, ""},
		{"healthchecks", func(b map[string]any) {
			job(b)["heartbeat"] = map[string]any{"kind": "healthchecks", "url_env": "HC_URL", "verify_url_env": "HC_VERIFY_URL"}
		}, ""},
		{"pick latest", func(b map[string]any) {
			job(b)["sources"] = append(job(b)["sources"].([]any), map[string]any{"pull": "192.0.2.4:/var/backups/db-*", "pick": "latest", "into": "/var/lib/staging/db"})
		}, ""},
		{"not restic", func(b map[string]any) { b["kind"] = "borg" }, "jobs can only run restic backups for now"},
		{"bad time", func(b map[string]any) { job(b)["schedule"] = map[string]any{"at": "24:00"} }, "HH:MM"},
		{"days and day", func(b map[string]any) {
			job(b)["schedule"] = map[string]any{"at": "01:00", "days": []any{"mon"}, "day_of_month": 2}
		}, "not both"},
		{"day 31", func(b map[string]any) { job(b)["schedule"] = map[string]any{"at": "01:00", "day_of_month": 31} }, "1 to 28"},
		{"bad weekday", func(b map[string]any) { job(b)["schedule"] = map[string]any{"at": "01:00", "days": []any{"monday"}} }, "mon, tue"},
		{"no sources", func(b map[string]any) { job(b)["sources"] = []any{} }, "at least one"},
		{"two kinds", func(b map[string]any) { src(b, 0)["lvm_snapshot"] = "vg0/x" }, "exactly one"},
		{"relative path", func(b map[string]any) { src(b, 0)["path"] = "srv/x" }, "clean absolute"},
		{"bad lv", func(b map[string]any) { src(b, 1)["lvm_snapshot"] = "vg0/snapshot1" }, "valid LVM name"},
		{"into on path", func(b map[string]any) { src(b, 0)["into"] = "/x" }, "apply only to"},
		{"shell in pull", func(b map[string]any) { src(b, 2)["pull"] = "router.example.com:/etc/$(id)" }, "no spaces or shell"},
		{"pull option host", func(b map[string]any) { src(b, 2)["pull"] = "-oProxyCommand=x:/etc" }, "pull must be"},
		{"pattern without pick", func(b map[string]any) { src(b, 2)["pull"] = "router.example.com:/etc/c*" }, "set pick"},
		{"into in a path", func(b map[string]any) { src(b, 2)["into"] = "/srv/documents/router" }, "overlaps"},
		{"mount on a path", func(b map[string]any) { src(b, 1)["mount"] = "/srv/documents" }, "overlaps"},
		{"into holds a path", func(b map[string]any) { src(b, 2)["into"] = "/srv" }, "overlaps"},
		{"mount in into", func(b map[string]any) { src(b, 2)["into"] = "/var/stage"; src(b, 1)["mount"] = "/var/stage/snap" }, "is inside"},
		{"limit", func(b map[string]any) { job(b)["limit_upload_kib"] = -1 }, "limit_upload_kib"},
		{"keeps nothing", func(b map[string]any) { job(b)["retention"] = map[string]any{"prune_on": "sun"} }, "must keep something"},
		{"bad prune day", func(b map[string]any) { job(b)["retention"].(map[string]any)["prune_on"] = "sunday" }, "prune_on"},
		{"max unused alone", func(b map[string]any) { job(b)["retention"] = map[string]any{"keep_last": 3, "max_unused": "5%"} }, "only with prune_on"},
		{"bad subset", func(b map[string]any) { job(b)["verify"].(map[string]any)["read_data_subset"] = "lots" }, "read_data_subset"},
		{"sample under alone", func(b map[string]any) {
			job(b)["verify"] = map[string]any{"schedule": map[string]any{"at": "12:00"}, "sample_under": []any{"/srv"}}
		}, "only with restore_sample"},
		{"no token", func(b map[string]any) { delete(job(b)["heartbeat"].(map[string]any), "token_env") }, "token_env"},
		{"bad env name", func(b map[string]any) { job(b)["heartbeat"].(map[string]any)["url_env"] = "gatus url" }, "capital letters"},
		{"heartbeat kind", func(b map[string]any) { job(b)["heartbeat"].(map[string]any)["kind"] = "ntfy" }, "gatus, healthchecks or uptime-kuma"},
		{"heartbeat needs env", func(b map[string]any) { delete(b, "env_file") }, "needs env_file"},
		{"relative hook", func(b map[string]any) { job(b)["before"] = []any{[]any{"systemctl", "stop", "x"}} }, "absolute path"},
		{"empty hook", func(b map[string]any) { job(b)["after"] = []any{[]any{}} }, "must not be empty"},
		{"unknown key", func(b map[string]any) { job(b)["scedule"] = map[string]any{} }, "scedule"},
	}
	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := base()
			tc.change(b)
			data, err := json.Marshal(map[string]any{"backups": []any{b}})
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, "c.json")
			if err := os.WriteFile(p, data, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = LoadConfig(p)
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("rejected: %v", err)
			case tc.want != "" && err == nil:
				t.Errorf("accepted")
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Errorf("error %q does not say %q", err, tc.want)
			}
		})
	}
}

func TestJobSourceHelpers(t *testing.T) {
	if SnapshotLVName("offsite", "data") != "diskyard-offsite-data" {
		t.Error(SnapshotLVName("offsite", "data"))
	}
	if vg, lv := SplitLV("vg0/data"); vg != "vg0" || lv != "data" {
		t.Error(vg, lv)
	}
	if d, p := SplitPull("u@h.example.com:/x/y"); d != "u@h.example.com" || p != "/x/y" {
		t.Error(d, p)
	}
	for s, k := range map[JobSource]string{{Path: "/a"}: SourcePath, {LVMSnapshot: "a/b"}: SourceLVM, {Pull: "h:/a"}: SourcePull} {
		if s.Kind() != k {
			t.Errorf("%+v: %s", s, s.Kind())
		}
	}
	var h *JobHeartbeat
	if h.Env() != nil {
		t.Error("nil heartbeat has variables")
	}
}
