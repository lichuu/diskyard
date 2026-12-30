package jobs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// A restic backup's commands before and after, and its LVM snapshot
// sources, behave as V1's did: see domain/backup_hooks.go.

const hookJob = "hooked"

func hookedBackup(t *testing.T, eng *jobs.Engine, st *store.Store, host *driver.MockHost, extra string) {
	t.Helper()
	host.SetSourceState("/srv/media", onDisk)
	host.AddThinVolume("vg0/vm-101")
	sh, err := st.GetShare(context.Background(), "media")
	if err != nil {
		t.Fatal(err)
	}
	addJob(t, st, eng, hookJob, "backup.restic", fmt.Sprintf(`{"repo":"vault","shareId":%q,
		"before":[["/usr/bin/systemctl","stop","app.service"]],
		"after":[["/usr/bin/systemctl","start","app.service"]],
		"lvmSnapshots":[{"volume":"vg0/vm-101"}]%s}`, sh.ID, extra))
}

func lastSnapshotPaths(t *testing.T, host driver.Host) []string {
	t.Helper()
	snaps, err := host.ListBackupSnapshots(context.Background(), "vault", domain.RepoCredentials{}, "")
	if err != nil || len(snaps) == 0 {
		t.Fatalf("no snapshots: %v", err)
	}
	return snaps[0].Paths
}

func TestBackupRunsCommandsAndLVMSnapshotInV1Order(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	hookedBackup(t, eng, st, host, "")
	fin, log := runJob(t, eng, st, hookJob)
	if fin.Status != "ok" {
		t.Fatalf("run: %s: %s\n%s", fin.Status, fin.Summary, log)
	}
	order := []string{"Commands before the backup", "systemctl stop app.service", "LVM snapshots", "lvcreate", "mount -o ro,nosuid,nodev,ro,noload", "restic backup", "Commands after the backup", "systemctl start app.service", "Removing the LVM snapshots", "lvremove"}
	at := 0
	for _, want := range order {
		i := strings.Index(log[at:], want)
		if i < 0 {
			t.Fatalf("%q missing or out of order in the log:\n%s", want, log)
		}
		at += i
	}
	mount := domain.LVMSnapshotMountDir(hookJob, domain.LVMSnapshotSource{Volume: "vg0/vm-101"})
	if got := lastSnapshotPaths(t, host); strings.Join(got, " ") != "/srv/media "+mount {
		t.Fatalf("restic should back up the share and the snapshot's mount, got %v", got)
	}
	if left := host.LVMSnapshots(); len(left) != 0 {
		t.Fatalf("snapshots left after the run: %v", left)
	}
}

func TestFailingCommandBeforeStopsTheBackupButStillRunsTheCommandsAfter(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	hookedBackup(t, eng, st, host, "")
	before := resticSnaps(t, host, hookJob)
	host.FailBackupHook("/usr/bin/systemctl", "Unit app.service not loaded.")
	fin, log := runJob(t, eng, st, hookJob)
	if fin.Status != "failed" || !strings.Contains(fin.Summary, "a command before the backup failed") || !strings.Contains(fin.Summary, "Unit app.service not loaded") {
		t.Fatalf("expected the command before to fail the run, got %s: %s", fin.Status, fin.Summary)
	}
	if !strings.Contains(fin.Summary, "The commands after the backup also failed") {
		t.Fatalf("the commands after must run after a failure, and their failure be added: %s\n%s", fin.Summary, log)
	}
	ran := host.BackupHooksRan()
	if len(ran) != 2 || !strings.Contains(ran[1], "start app.service") {
		t.Fatalf("expected stop then start, got %v", ran)
	}
	if strings.Contains(log, "lvcreate") {
		t.Fatalf("no snapshot may be taken after a failed command before:\n%s", log)
	}
	if got := resticSnaps(t, host, hookJob); got != before {
		t.Fatalf("a failed command before must stop the backup: %d snapshots, had %d", got, before)
	}
}

func TestRefusedBackupStillRunsCommandsAfterAndRemovesTheSnapshot(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	hookedBackup(t, eng, st, host, "")
	mustRunOK(t, eng, st, hookJob)
	host.SetSourceState("/srv/media", emptied)
	fin, _ := runJob(t, eng, st, hookJob)
	if fin.Status != "failed" || !strings.Contains(fin.Summary, "is empty") {
		t.Fatalf("expected the source guard to refuse, got %s: %s", fin.Status, fin.Summary)
	}
	ran := host.BackupHooksRan()
	if len(ran) != 4 || !strings.Contains(ran[3], "start app.service") {
		t.Fatalf("the commands after must run after a refused backup, got %v", ran)
	}
	if left := host.LVMSnapshots(); len(left) != 0 {
		t.Fatalf("the snapshot must be removed after a refused backup: %v", left)
	}
}

func TestFailingCommandAfterFailsAnOtherwiseGoodRun(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	host.SetSourceState("/srv/media", onDisk)
	addJob(t, st, eng, hookJob, "backup.restic", `{"repo":"vault","paths":["/srv/media"],"after":[["/usr/local/bin/notify","done"]]}`)
	host.FailBackupHook("/usr/local/bin/notify", "no route to host")
	fin, _ := runJob(t, eng, st, hookJob)
	if fin.Status != "failed" || !strings.Contains(fin.Summary, "a command after the backup failed") {
		t.Fatalf("expected the command after to fail the run, got %s: %s", fin.Status, fin.Summary)
	}
	if resticSnaps(t, host, hookJob) != 1 {
		t.Fatal("the backup itself should have been made")
	}
}

func TestLeftoverSnapshotOfACrashedRunIsRemovedFirst(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	hookedBackup(t, eng, st, host, "")
	// A crashed run left its snapshot mounted.
	src := []domain.LVMSnapshotSource{{Volume: "vg0/vm-101"}}
	if _, err := host.MountLVMSnapshots(context.Background(), hookJob, src, nil); err != nil {
		t.Fatal(err)
	}
	fin, log := runJob(t, eng, st, hookJob)
	if fin.Status != "ok" {
		t.Fatalf("the leftover should have been removed and the run gone on: %s: %s\n%s", fin.Status, fin.Summary, log)
	}
	first := strings.Index(log, "lvremove")
	if first < 0 || first > strings.Index(log, "Commands before the backup") {
		t.Fatalf("the leftover must be removed before anything else:\n%s", log)
	}
}

func TestNonThinVolumeIsRefusedAndCommandsAfterRun(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	host.SetSourceState("/srv/media", onDisk)
	addJob(t, st, eng, hookJob, "backup.restic", `{"repo":"vault","lvmSnapshots":[{"volume":"vg9/missing"}],"after":[["/usr/bin/true"]]}`)
	fin, _ := runJob(t, eng, st, hookJob)
	if fin.Status != "failed" || !strings.Contains(fin.Summary, "couldn't snapshot and mount an LVM volume") || !strings.Contains(fin.Summary, "Nothing was backed up") {
		t.Fatalf("expected the snapshot to fail the run, got %s: %s", fin.Status, fin.Summary)
	}
	if ran := host.BackupHooksRan(); len(ran) != 1 {
		t.Fatalf("the commands after must run: %v", ran)
	}
}

// blockingBackup holds the restic backup until the run is stopped.
type blockingBackup struct {
	*driver.MockHost
	started chan struct{}
}

func (h *blockingBackup) RunBackup(ctx context.Context, req domain.BackupRequest, logOut io.Writer) (domain.BackupResult, error) {
	close(h.started)
	<-ctx.Done()
	return domain.BackupResult{}, ctx.Err()
}

func TestStoppedBackupStillRunsCommandsAfterAndRemovesTheSnapshot(t *testing.T) {
	_, st, mock, _ := newTestJobsEnv(t)
	host := &blockingBackup{MockHost: mock, started: make(chan struct{})}
	eng := jobs.NewEngine(st, host, func(string) {})
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Stop)
	hookedBackup(t, eng, st, mock, "")
	run, err := eng.Trigger(context.Background(), hookJob, "manual")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-host.started:
	case <-time.After(3 * time.Second):
		t.Fatal("the backup never started")
	}
	if len(mock.LVMSnapshots()) != 1 {
		t.Fatalf("the snapshot should be mounted during the backup: %v", mock.LVMSnapshots())
	}
	eng.Cancel(hookJob)
	fin := waitForRunFinish(t, st, hookJob, run.ID)
	if fin.Status == "ok" {
		t.Fatalf("a stopped run is not ok: %s", fin.Summary)
	}
	if ran := mock.BackupHooksRan(); len(ran) != 2 || !strings.Contains(ran[1], "start app.service") {
		t.Fatalf("the commands after must run after a stop, got %v", ran)
	}
	if left := mock.LVMSnapshots(); len(left) != 0 {
		t.Fatalf("the snapshot must be removed after a stop: %v", left)
	}
}

// slowCommandAfter has the command after the backup run until it is released,
// and like the agent does nothing for a caller that has gone.
type slowCommandAfter struct {
	*driver.MockHost
	started, release chan struct{}
}

func (h *slowCommandAfter) RunBackupHooks(ctx context.Context, req domain.BackupHooksRequest, logOut io.Writer) error {
	if strings.Contains(strings.Join(req.Commands[0], " "), " start ") {
		close(h.started)
		select {
		case <-h.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return h.MockHost.RunBackupHooks(ctx, req, logOut)
}

func (h *slowCommandAfter) ReleaseLVMSnapshots(ctx context.Context, jobID string, sources []domain.LVMSnapshotSource, logOut io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.MockHost.ReleaseLVMSnapshots(ctx, jobID, sources, logOut)
}

func TestStopDuringTheCommandsAfterLetsThemFinishAndRemovesTheSnapshot(t *testing.T) {
	_, st, mock, _ := newTestJobsEnv(t)
	host := &slowCommandAfter{MockHost: mock, started: make(chan struct{}), release: make(chan struct{})}
	eng := jobs.NewEngine(st, host, func(string) {})
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Stop)
	hookedBackup(t, eng, st, mock, "")
	run, err := eng.Trigger(context.Background(), hookJob, "manual")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-host.started:
	case <-time.After(3 * time.Second):
		t.Fatal("the command after the backup never started")
	}
	if !eng.Cancel(hookJob) {
		t.Fatal("the job should still be running")
	}
	time.Sleep(50 * time.Millisecond) // a stop that ends the command does so at once
	close(host.release)
	fin := waitForRunFinish(t, st, hookJob, run.ID)
	if ran := mock.BackupHooksRan(); len(ran) != 2 || !strings.Contains(ran[1], "start app.service") {
		t.Fatalf("the command after must run to its end, got %v", ran)
	}
	if left := mock.LVMSnapshots(); len(left) != 0 {
		t.Fatalf("the snapshot must be removed after a stop: %v", left)
	}
	if fin.Status != "ok" { // the backup was complete before the stop
		t.Fatalf("run: %s: %s", fin.Status, fin.Summary)
	}
	if added, _, err := st.BackupAdded(context.Background(), hookJob, "vault"); err != nil || added == nil {
		t.Fatalf("what the backup added is not recorded: %v, %v", added, err)
	}
}

func TestOnlyAnAdminSetsOrChangesWhatRunsAsRoot(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	hookedBackup(t, eng, st, host, `,"keepDaily":7`)
	ctx := context.Background()
	cur, err := st.GetJob(ctx, hookJob)
	if err != nil {
		t.Fatal(err)
	}
	change := func(edit func(map[string]any), admin bool) error {
		var spec map[string]any
		_ = json.Unmarshal(cur.Spec, &spec)
		edit(spec)
		raw, _ := json.Marshal(spec)
		_, err := eng.UpdateJob(ctx, hookJob, jobs.JobChange{Name: new(cur.Name), Enabled: new(true), Spec: raw, Admin: admin})
		return err
	}
	// Someone who may run jobs keeps the commands as they are.
	if err := change(func(s map[string]any) { s["keepDaily"] = 9 }, false); err != nil {
		t.Fatalf("a change that keeps the commands must be allowed: %v", err)
	}
	cur, _ = st.GetJob(ctx, hookJob)
	for name, edit := range map[string]func(map[string]any){
		"change a command":  func(s map[string]any) { s["before"] = [][]string{{"/bin/sh", "-c", "id"}} },
		"remove the after":  func(s map[string]any) { delete(s, "after") },
		"change the volume": func(s map[string]any) { s["lvmSnapshots"] = []map[string]string{{"volume": "vg0/root"}} },
		"set a mount folder": func(s map[string]any) {
			s["lvmSnapshots"] = []map[string]string{{"volume": "vg0/vm-101", "mount": "/etc"}}
		},
	} {
		err := change(edit, false)
		if err == nil || !jobs.IsAdminOnly(err) {
			t.Fatalf("%s: a non-admin must be refused, got %v", name, err)
		}
		if err := change(edit, true); err != nil {
			t.Fatalf("%s: an admin may: %v", name, err)
		}
		cur, _ = st.GetJob(ctx, hookJob)
	}
	if err := jobs.CheckRootFields("backup.restic", nil, json.RawMessage(`{"repo":"r","paths":["/srv"],"after":[["/bin/true"]]}`), false); !jobs.IsAdminOnly(err) {
		t.Fatalf("a non-admin may not create a job with commands: %v", err)
	}
	if err := jobs.CheckRootFields("backup.restic", nil, json.RawMessage(`{"repo":"r","paths":["/srv"]}`), false); err != nil {
		t.Fatalf("a plain job is anyone's: %v", err)
	}
}

func TestBackupHookAndLVMValidation(t *testing.T) {
	eng, _, _, _ := newTestJobsEnv(t)
	for _, spec := range []string{
		`{"repo":"r","paths":["/srv"],"before":[["systemctl","stop","x"]]}`,
		`{"repo":"r","paths":["/srv"],"before":[[]]}`,
		`{"repo":"r","paths":["/srv"],"after":[["/bin/echo","a\nb"]]}`,
		`{"repo":"r","lvmSnapshots":[{"volume":"vg0"}]}`,
		`{"repo":"r","lvmSnapshots":[{"volume":"vg0/-x"}]}`,
		`{"repo":"r","lvmSnapshots":[{"volume":"vg0/a","mount":"relative"}]}`,
		`{"repo":"r","lvmSnapshots":[{"volume":"vg0/a","mount":"/srv/data"}],"paths":["/srv"]}`,
		`{"repo":"r","lvmSnapshots":[{"volume":"vg0/a","mountOptions":"rw"}]}`,
		`{"repo":"r","lvmSnapshots":[{"volume":"vg0/a","mount":"/run/diskyard-lvm/x"}]}`,
		`{"repo":"r","lvmSnapshots":[{"volume":"vg0/a"},{"volume":"vg0/a"}]}`,
	} {
		j := domain.Job{ID: "v", Name: "v", Kind: "backup.restic", Spec: json.RawMessage(spec)}
		if err := eng.ValidateJob(j); err == nil {
			t.Errorf("expected %s to be refused", spec)
		}
	}
	ok := `{"repo":"r","lvmSnapshots":[{"volume":"vg0/vm-101","mount":"/mnt/snap/vm","mountOptions":"noload"}],"before":[["/usr/bin/systemctl","stop","x y"]]}`
	if err := eng.ValidateJob(domain.Job{ID: "v", Name: "v", Kind: "backup.restic", Spec: json.RawMessage(ok)}); err != nil {
		t.Fatalf("an LVM-only job with a command is valid: %v", err)
	}
}
