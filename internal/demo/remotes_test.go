package demo

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"diskyard/internal/app"
)

// The demo shows one connected and one down folder from another server
// and refuses every change with its sentence, before touching anything.
func TestDemoRemotes(t *testing.T) {
	a, _ := open(t)
	v, err := a.Remotes(ctx, true)
	if err != nil || v.Error != "" {
		t.Fatalf("%v %q", err, v.Error)
	}
	if len(v.Remotes) != 2 {
		t.Fatalf("%d remotes", len(v.Remotes))
	}
	states := map[string]string{}
	for _, r := range v.Remotes {
		states[r.Source] = r.State
		if r.State == "connected" && (r.SizeBytes == nil || r.FreeBytes == nil) {
			t.Errorf("%s: no space", r.Source)
		}
		if r.State == "down" && !strings.Contains(r.Problem, "Connection timed out") {
			t.Errorf("%s: problem %q", r.Source, r.Problem)
		}
	}
	if states["//oldnas.example.com/Photos"] != "connected" || states["offline-archive.example.com:/export/archive"] != "down" {
		t.Fatalf("states %v", states)
	}
	const refusal = "This demo connects to no other server"
	pw := "a password"
	in := app.RemoteInput{Remote: v.Remotes[0].Remote, Password: &pw}
	in.MountPoint = "/mnt/elsewhere"
	if _, err := a.AddRemote(ctx, in); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("add: %v", err)
	}
	if _, err := a.SetRemote(ctx, v.Remotes[0].ID, app.RemoteInput{Remote: v.Remotes[0].Remote}); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("set: %v", err)
	}
	if err := a.RemoveRemote(ctx, v.Remotes[1].ID); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("remove: %v", err)
	}
	if _, err := a.ConnectRemote(ctx, v.Remotes[1].ID); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("connect: %v", err)
	}
	if _, err := os.Stat(a.Sys.HostPath("/mnt/elsewhere")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused add made its folder: %v", err)
	}
	h, err := a.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, p := range h.Problems {
		if p.Source == "remotes" && p.Level == app.HealthDegraded {
			keys = append(keys, p.Key)
		}
	}
	if strings.Join(keys, ",") != `remote:mnt-archive\x2dserver:down` {
		t.Errorf("health problems %+v", h.Problems)
	}
}
