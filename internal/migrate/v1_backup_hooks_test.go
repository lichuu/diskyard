package migrate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"diskyard/internal/agent"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func v1HookedBackups() map[string]any {
	return map[string]any{
		"backups": []map[string]any{
			{
				"name": "vms", "kind": "restic", "repository": "/mnt/repo-vms",
				"job": map[string]any{
					"schedule": map[string]any{"at": "01:30"},
					"sources": []map[string]any{
						{"path": "/srv/photos"},
						{"lvm_snapshot": "vg0/vm-101-disk-0"},
						{"lvm_snapshot": "vg0/db", "mount": "/mnt/snap/db", "mount_options": "ro,nouuid,norecovery"},
					},
					"retention": map[string]any{"keep_daily": 7},
					"before":    [][]string{{"/usr/bin/systemctl", "stop", "app.service"}},
					"after":     [][]string{{"/usr/bin/systemctl", "start", "app.service"}, {"/usr/local/bin/notify", "done ok"}},
				},
			},
			// A writable snapshot is not taken over: held for review.
			{
				"name": "rw-snap", "kind": "restic", "repository": "/mnt/repo-rw",
				"job": map[string]any{
					"schedule": map[string]any{"at": "01:40"},
					"sources":  []map[string]any{{"path": "/srv/photos"}, {"lvm_snapshot": "vg0/x", "mount_options": "rw"}},
				},
			},
			// require_content on a snapshot is not guarded by V2: held.
			{
				"name": "lvm-guarded", "kind": "restic", "repository": "/mnt/repo-guarded",
				"job": map[string]any{
					"schedule": map[string]any{"at": "01:50"},
					"sources":  []map[string]any{{"lvm_snapshot": "vg0/y", "require_content": true}},
				},
			},
		},
	}
}

func jobSpec(t *testing.T, j domain.Job) map[string]any {
	t.Helper()
	var spec map[string]any
	if err := json.Unmarshal(j.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

// V1 restic jobs with commands before and after, and with LVM snapshot
// sources, are taken over as they ran and stay enabled; diskyardd's policy
// is turned on for them, and a rollback puts the policy back.
func TestV1HooksAndLVMSnapshotsAreCarriedOverEnabled(t *testing.T) {
	ctx := context.Background()
	v1Dir := writeV1Config(t, v1HookedBackups())
	root := t.TempDir()
	policy := filepath.Join(root, "agent.json")
	original := `{"shareRoots":["/srv","/mnt"]}` + "\n"
	writeTestFile(t, policy, original, 0o644)
	opts := Options{V1Dir: v1Dir, SambaInclude: filepath.Join(root, "s.conf"), NFSExports: filepath.Join(root, "e"), AgentPolicyTarget: policy}

	rep, err := AnalyzeV1WithOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	jm, ok := reportJob(rep, "v1-backup-vms")
	if !ok || !jm.Job.Enabled {
		t.Fatalf("the job must be taken over enabled: ok=%v job=%+v warnings=%v", ok, jm.Job, rep.Warnings)
	}
	spec := jobSpec(t, jm.Job)
	if _, held := spec["migrationReview"]; held {
		t.Fatalf("nothing to review: %v", spec["migrationReview"])
	}
	var got struct {
		Paths        []string                   `json:"paths"`
		LVMSnapshots []domain.LVMSnapshotSource `json:"lvmSnapshots"`
		Before       [][]string                 `json:"before"`
		After        [][]string                 `json:"after"`
	}
	_ = json.Unmarshal(jm.Job.Spec, &got)
	wantLVM := []domain.LVMSnapshotSource{
		{Volume: "vg0/vm-101-disk-0"},
		{Volume: "vg0/db", Mount: "/mnt/snap/db", MountOptions: "ro,nouuid,norecovery"},
	}
	if !reflect.DeepEqual(got.Paths, []string{"/srv/photos"}) || !reflect.DeepEqual(got.LVMSnapshots, wantLVM) {
		t.Fatalf("sources: %+v", got)
	}
	// Run with V1's DISKYARD_BACKUP, not the V2 job's name.
	env := []string{"/usr/bin/env", "DISKYARD_BACKUP=vms"}
	wantBefore := [][]string{append(env[:2:2], "/usr/bin/systemctl", "stop", "app.service")}
	wantAfter := [][]string{
		append(env[:2:2], "/usr/bin/systemctl", "start", "app.service"),
		append(env[:2:2], "/usr/local/bin/notify", "done ok"),
	}
	if !reflect.DeepEqual(got.Before, wantBefore) || !reflect.DeepEqual(got.After, wantAfter) {
		t.Fatalf("commands:\n before %q\n after  %q", got.Before, got.After)
	}
	for id, want := range map[string]string{"v1-backup-rw-snap": `mount option "rw" is not allowed`, "v1-backup-lvm-guarded": "require_content on vg0/y"} {
		jm, ok := reportJob(rep, id)
		if !ok || jm.Job.Enabled || !strings.Contains(jobMigrationReview(t, jm.Job), want) {
			t.Fatalf("%s should be held for review with %q: ok=%v job=%+v", id, want, ok, jm.Job)
		}
	}
	if notes := strings.Join(rep.CompatNotes, "\n"); !strings.Contains(notes, "allowBackupHooks") || !strings.Contains(notes, "allowLVMSnapshots") || !strings.Contains(notes, policy) {
		t.Fatalf("the report must say what apply turns on in %s:\n%s", policy, notes)
	}

	dbDir := t.TempDir()
	st, err := store.Open(filepath.Join(dbDir, "diskyard.db"), filepath.Join(dbDir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	res, err := ApplyV1WithOptions(ctx, ApplyOptions{Options: opts, Store: st, BackupDir: filepath.Join(dbDir, "backups"), DBPath: filepath.Join(dbDir, "diskyard.db")})
	if err != nil {
		t.Fatal(err)
	}
	if !res.AgentPolicyChanged {
		t.Fatal("apply should have turned the policy on")
	}
	p, err := agent.LoadPolicy(policy)
	if err != nil || !p.AllowBackupHooks || !p.AllowLVMSnapshots || !reflect.DeepEqual(p.ShareRoots, []string{"/srv"}) {
		// The same apply also carries V1's share roots (/srv) into the policy.
		t.Fatalf("policy after apply: %+v %v", p, err)
	}
	stored, err := st.GetJob(ctx, "v1-backup-vms")
	if err != nil || !stored.Enabled || !reflect.DeepEqual(jobSpec(t, stored)["lvmSnapshots"], spec["lvmSnapshots"]) {
		t.Fatalf("stored job: %+v %v", stored, err)
	}

	// The configuration export carries them, and an import restores them.
	bundle, err := st.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(bundle)
	var back store.ConfigBundle
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	dbDir2 := t.TempDir()
	st2, err := store.Open(filepath.Join(dbDir2, "diskyard.db"), filepath.Join(dbDir2, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, err := st2.ImportConfigBundle(ctx, driver.NewMock(), back, "test"); err != nil {
		t.Fatal(err)
	}
	restored, err := st2.GetJob(ctx, "v1-backup-vms")
	if err != nil {
		t.Fatal(err)
	}
	rs := jobSpec(t, restored)
	for _, k := range []string{"before", "after", "lvmSnapshots", "paths"} {
		if !reflect.DeepEqual(rs[k], spec[k]) {
			t.Fatalf("%s after export and import: %v, want %v", k, rs[k], spec[k])
		}
	}

	// A rollback puts diskyardd's policy back as it was.
	if _, err := Rollback(res.BackupDir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(policy); string(b) != original {
		t.Fatalf("policy after rollback: %s", b)
	}
}
