package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/mirror"
	"diskyard/internal/model"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

const mirrorSecret = "K0-very-secret-application-key"

// mirrorFixture is a fake host with share photos holding three files, the
// fake rclone knowing root's remote offsite, and a quick pace.
func mirrorFixture(t *testing.T) (*App, string) {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "fake/rclone-remotes.txt"), "offsite:\n")
	for name, body := range map[string]string{"a.jpg": "aaaa", "b.jpg": "bbbb", "sub/c.jpg": "cc"} {
		write(t, filepath.Join(dir, "mnt/photos", name), body)
	}
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	sys.Runner.(*system.DevRunner).SetRclonePace(time.Millisecond)
	a := New(sys, &store.Store{Path: sys.HostPath(sys.Cfg.StateFile)})
	a.Serving = true
	if _, err := a.CreateShare(ctx, 0, model.Share{Name: "photos", Path: "/mnt/photos", SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RefreshMirrorRemotes(ctx); err != nil {
		t.Fatal(err)
	}
	return a, sys.Root
}

func waitMirror(t *testing.T, a *App, name string) MirrorView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		v, err := a.Mirrors()
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range v.Mirrors {
			if m.Name == name && !m.Running {
				return m
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("mirror %s still running", name)
	return MirrorView{}
}

func TestMirrorOnThePage(t *testing.T) {
	a, root := mirrorFixture(t)
	v, err := a.Mirrors()
	if err != nil || !v.Rclone.Installed || len(v.Rclone.Remotes) != 1 || v.Rclone.Remotes[0] != "offsite" || !strings.HasPrefix(v.Rclone.Version, "rclone v") {
		t.Fatalf("%+v %v", v.Rclone, err)
	}

	// A page remote: B2, its keys in a 0600 file and nowhere else.
	r, err := a.SaveMirrorRemote(ctx, "", MirrorRemoteInput{Name: "b2", Kind: "b2", Keys: map[string]string{"keyId": "0012345", "applicationKey": mirrorSecret}})
	if err != nil || !r.Keys["applicationKey"] {
		t.Fatalf("%+v %v", r, err)
	}
	_, err = a.SaveMirrorRemote(ctx, "", MirrorRemoteInput{Name: "Offsite", Kind: "b2", Keys: map[string]string{"keyId": "1", "applicationKey": "2"}})
	wantCode(t, err, CodeInvalid, "already has a remote called Offsite")
	_, err = a.SaveMirrorRemote(ctx, "", MirrorRemoteInput{Name: "s3x", Kind: "s3", Provider: "Minio", Endpoint: "http://minio.example.com", Keys: map[string]string{"accessKeyId": "1", "secretAccessKey": "2"}})
	wantCode(t, err, CodeInvalid, "plain http")
	_, err = a.SaveMirrorRemote(ctx, "", MirrorRemoteInput{Name: "bad", Kind: "b2", Keys: map[string]string{"keyId": "1", "applicationKey": "x\ny"}})
	wantCode(t, err, CodeInvalid, "one line")
	_, err = a.SaveMirrorRemote(ctx, "", MirrorRemoteInput{Name: "x_TYPE", Kind: "b2", Keys: map[string]string{"keyId": "1", "applicationKey": "2", "RCLONE_CONFIG_X_TYPE": "local"}})
	wantCode(t, err, CodeInvalid)
	// Changing it without keys keeps them.
	if _, err := a.SaveMirrorRemote(ctx, "b2", MirrorRemoteInput{Kind: "b2"}); err != nil {
		t.Fatal(err)
	}

	// A mirror: a copy to the page remote.
	in := MirrorInput{Name: "photos", Folder: "/mnt/photos", Destination: "b2:bucket/photos", Schedule: ScheduleInput{At: "03:00"}}
	bad := in
	bad.Mode = system.MirrorMirror
	_, err = a.SaveMirror(ctx, "", bad)
	wantCode(t, err, CodeInvalid, "starts as a copy")
	bad = in
	bad.Folder = "/etc"
	_, err = a.SaveMirror(ctx, "", bad)
	wantCode(t, err, CodeInvalid)
	bad = in
	bad.Destination = "nosuch:bucket"
	_, err = a.SaveMirror(ctx, "", bad)
	wantCode(t, err, CodeInvalid, "no remote called nosuch")
	bad = in
	bad.Destination = "b2:--delete"
	if _, err = a.SaveMirror(ctx, "", bad); err == nil {
		t.Error("a destination that looks like a flag was saved")
	}
	if _, err := a.SaveMirror(ctx, "", in); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunMirror(ctx, "photos", 0); err != nil {
		t.Fatal(err)
	}
	m := waitMirror(t, a, "photos")
	if m.LastRun == nil || m.LastRun.Outcome != mirror.OutcomeOK || m.LastRun.Counts.New != 3 || m.LastOK == nil {
		t.Fatalf("%+v", m.LastRun)
	}
	far := filepath.Join(root, "fake/rclone/b2/bucket/photos")
	if _, err := os.Stat(filepath.Join(far, "sub/c.jpg")); err != nil {
		t.Fatal(err)
	}

	// Mirror mode needs a check of exactly that, first.
	if err := os.Remove(filepath.Join(root, "mnt/photos/a.jpg")); err != nil {
		t.Fatal(err)
	}
	sw := in
	sw.Mode = system.MirrorMirror
	_, err = a.SaveMirror(ctx, "photos", sw)
	wantCode(t, err, CodeInvalid, "see what it would delete")
	if _, err := a.CheckMirror(ctx, "photos", system.MirrorMirror); err != nil {
		t.Fatal(err)
	}
	m = waitMirror(t, a, "photos")
	if c := m.LastCheck; c == nil || c.Outcome != mirror.OutcomeOK || c.Counts.Deleted != 1 || len(c.Items) != 1 || c.Items[0].Name != "a.jpg" || !m.CheckCurrent {
		t.Fatalf("check %+v current %v", m.LastCheck, m.CheckCurrent)
	}
	both := sw
	both.Excludes = []string{"*.tmp"}
	_, err = a.SaveMirror(ctx, "photos", both)
	wantCode(t, err, CodeInvalid, "other changes first")
	zero := 0
	sw.MaxDelete = &zero
	if _, err := a.SaveMirror(ctx, "photos", sw); err != nil {
		t.Fatal(err)
	}

	// The delete limit stops the run, which says how to allow it.
	if _, err := a.RunMirror(ctx, "photos", 0); err != nil {
		t.Fatal(err)
	}
	m = waitMirror(t, a, "photos")
	if m.LastRun.Outcome != mirror.OutcomeFailed || !strings.Contains(m.LastRun.Result, "--allow-deletes 1") {
		t.Fatalf("%+v", m.LastRun)
	}
	v, _ = a.Mirrors()
	if len(v.Problems) != 1 || v.Problems[0].Key != "mirror:photos:failed" {
		t.Fatalf("problems %+v", v.Problems)
	}
	_, err = a.RunMirror(ctx, "photos", -1)
	wantCode(t, err, CodeInvalid)
	if _, err := a.RunMirror(ctx, "photos", 1); err != nil {
		t.Fatal(err)
	}
	m = waitMirror(t, a, "photos")
	if m.LastRun.Outcome != mirror.OutcomeOK || m.LastRun.Counts.Deleted != 1 {
		t.Fatalf("%+v", m.LastRun)
	}
	if _, err := os.Stat(filepath.Join(far, "a.jpg")); err == nil {
		t.Error("a.jpg is still at the destination")
	}

	// No secret anywhere it could be read back.
	for _, p := range []string{a.SettingsPath(), a.AuditPath(), filepath.Join(a.mirrorDir("photos"), "run.log"), filepath.Join(a.mirrorDir("photos"), "history.json")} {
		if strings.Contains(fileOrEmpty(p), mirrorSecret) {
			t.Errorf("%s holds the key", p)
		}
	}
	s, err := a.MirrorSettings()
	if err != nil || len(s.Remotes) != 1 || !s.Remotes[0].Keys["keyId"] {
		t.Fatalf("%+v %v", s, err)
	}

	// The remote is in use; the mirror goes first, then it.
	wantCode(t, a.RemoveMirrorRemote(ctx, "b2"), CodeInvalid, "used by photos")
	if err := a.RemoveMirror(ctx, "photos"); err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveMirrorRemote(ctx, "b2"); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(a.SecretsPath()); len(entries) != 0 {
		t.Errorf("secrets left: %v", entries)
	}
}

func TestMirrorStaleAndStartFailure(t *testing.T) {
	a, _ := mirrorFixture(t)
	a.Sys.Cfg.Mirrors = []system.MirrorConfig{{Name: "nightly", Source: "/mnt/photos", Destination: "offsite:x", Schedule: system.JobSchedule{At: "03:00"}}}
	dir := a.mirrorDir("nightly")
	old := time.Now().Add(-72 * time.Hour).UTC()
	if err := mirror.WriteScheduler(dir, mirror.SchedulerState{Since: old, StartError: "The unit diskyard-mirror@.service is not installed."}); err != nil {
		t.Fatal(err)
	}
	ps, err := a.mirrorProblems()
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{}
	for _, p := range ps {
		keys = append(keys, p.Key)
	}
	if strings.Join(keys, " ") != "mirror:nightly:stale mirror:nightly:start-failed" {
		t.Fatalf("%v", keys)
	}
	if sourceOf("mirror:nightly:stale") != "mirrors" {
		t.Error("source")
	}
	// A page mirror of the same name is shadowed by the config's.
	_, err = a.SaveMirror(ctx, "", MirrorInput{Name: "Nightly", Folder: "/mnt/photos", Destination: "offsite:y", Schedule: ScheduleInput{At: "04:00"}})
	wantCode(t, err, CodeInvalid, "config file")
	wantCode(t, a.RemoveMirror(ctx, "nightly"), CodeInvalid, "config file")
}
