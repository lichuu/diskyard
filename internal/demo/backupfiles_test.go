package demo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/system"
)

// The demo's offsite backup can be browsed and restored from, within the
// demo's limit, and a reset takes the restored copies and the count away.
func TestDemoBackupRestore(t *testing.T) {
	a, _ := open(t)
	a.Sys.Runner.(*system.DevRunner).SetResticPace(0)
	snaps, err := a.BackupSnapshots(ctx, "offsite")
	if err != nil || len(snaps.Snapshots) != 7 {
		t.Fatalf("%+v %v", snaps, err)
	}
	newest := snaps.Snapshots[0].ID
	v, err := a.BackupFiles(ctx, "offsite", newest, "/mnt/documents")
	if err != nil || v.Original == nil || v.Original.Share != "documents" {
		t.Fatalf("%+v %v", v, err)
	}
	var names []string
	for _, e := range v.Entries {
		names = append(names, e.Name)
	}
	if strings.Join(names, "|") != "2026|Letters|Photos 2019|Notes\nfrom the meeting.txt|report.odt" {
		t.Errorf("%q", names)
	}
	if _, err := a.BackupFiles(ctx, "local", newest, "/"); err == nil || !strings.Contains(err.Error(), "borg extract") {
		t.Errorf("borg: %v", err)
	}
	docs := a.Sys.HostPath("/mnt/documents")
	wait := func() *app.BackupRestoreRecord {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			r, err := a.LatestBackupRestore(ctx, "offsite")
			if err != nil {
				t.Fatal(err)
			}
			if r != nil && r.Outcome != app.RestoreRunning {
				return r
			}
			if time.Now().After(deadline) {
				t.Fatalf("still %+v", r)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if _, err := a.StartBackupRestore(ctx, "offsite", newest, "/mnt/documents/report.odt", ""); err != nil {
		t.Fatal(err)
	}
	if r := wait(); r.Outcome != app.RestoreOK || !strings.HasPrefix(r.Name, "report (from backup ") {
		t.Fatalf("%+v", r)
	}
	if _, err := a.StartBackupRestore(ctx, "offsite", newest, "/mnt/documents/Letters/Bank.pdf", ""); err != nil {
		t.Fatal(err)
	}
	if r := wait(); r.Name != "Bank.pdf" {
		t.Fatalf("%+v", r)
	}
	if _, err := Reset(ctx, a); err != nil {
		t.Fatal(err)
	}
	if r, _ := a.LatestBackupRestore(ctx, "offsite"); r != nil {
		t.Errorf("the record survived the reset: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(docs, "Letters", "Bank.pdf")); !os.IsNotExist(err) {
		t.Error("a restored file survived the reset")
	}
	if b, _ := os.ReadFile(filepath.Join(docs, "report.odt")); string(b) != "The report, rewritten.\n" {
		t.Errorf("report.odt %q", b)
	}
}
