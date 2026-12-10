package demo

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/mirror"
	"diskyard/internal/system"
)

// The demo's cloud mirror is healthy, a check finds nothing to copy, its
// settings cannot be changed, and a reset puts its history back.
func TestDemoMirror(t *testing.T) {
	a, _ := open(t)
	a.Sys.Runner.(*system.DevRunner).SetRclonePace(0)
	v, err := a.Mirrors()
	if err != nil || len(v.Mirrors) != 1 || len(v.Problems) != 0 || !v.Rclone.Installed || len(v.Rclone.Remotes) != 1 {
		t.Fatalf("%+v %v", v, err)
	}
	m := v.Mirrors[0]
	if m.LastRun == nil || m.LastRun.Outcome != mirror.OutcomeOK || m.Stale || m.Origin != app.SourceConfig {
		t.Fatalf("%+v", m)
	}
	if _, err := a.CheckMirror(ctx, m.Name, ""); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		v, _ = a.Mirrors()
		if c := v.Mirrors[0].LastCheck; c != nil && c.Outcome != mirror.OutcomeRunning && !v.Mirrors[0].Running {
			if c.Outcome != mirror.OutcomeOK || c.Counts.New+c.Counts.Updated+c.Counts.Deleted != 0 {
				t.Fatalf("check %+v %+v", c, c.Counts)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the check did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := a.SaveMirrorRemote(ctx, "", app.MirrorRemoteInput{Name: "s3", Kind: "b2", Keys: map[string]string{"keyId": "1", "applicationKey": "2"}}); err == nil {
		t.Error("the demo took storage keys")
	}
	if _, err := Reset(ctx, a); err != nil {
		t.Fatal(err)
	}
	h, err := a.MirrorHistory(m.Name)
	if err != nil || len(h) != 14 {
		t.Fatalf("history %d %v", len(h), err)
	}
	if _, err := os.Stat(filepath.Join(a.Sys.Root, "fake/rclone/b2/demo-documents/nas/Letters/Bank.pdf")); err != nil {
		t.Error("the copy kept at the destination is gone")
	}
}
