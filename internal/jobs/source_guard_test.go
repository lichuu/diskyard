package jobs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// A disk that is not mounted leaves its mount point as an empty folder on the
// filesystem below. Every job that reads a share must refuse that folder
// before it touches the destination, and the run must fail so an alert goes
// out.

var (
	onDisk  = domain.SourceState{Exists: true, IsDir: true, MountPoint: "/srv/media", FSType: "ext4", MountSource: "/dev/sdb1"}
	emptied = domain.SourceState{Exists: true, IsDir: true, Empty: true, MountPoint: "/srv/media", FSType: "ext4", MountSource: "/dev/sdb1"}
	// The disk is gone: the folder is an empty directory on the root
	// filesystem.
	diskGone = domain.SourceState{Exists: true, IsDir: true, Empty: true, MountPoint: "/", FSType: "ext4", MountSource: "/dev/sda1"}
	// The disk is gone and something wrote into the folder on the root
	// filesystem meanwhile.
	diskGoneWrittenTo = domain.SourceState{Exists: true, IsDir: true, MountPoint: "/", FSType: "ext4", MountSource: "/dev/sda1"}
)

func runJob(t *testing.T, eng *jobs.Engine, st *store.Store, jobID string) (domain.JobRun, string) {
	t.Helper()
	run, err := eng.Trigger(context.Background(), jobID, "manual")
	if err != nil {
		t.Fatalf("trigger %s: %v", jobID, err)
	}
	fin := waitForRunFinish(t, st, jobID, run.ID)
	log, _ := st.GetJobRunLog(context.Background(), fin.ID)
	return fin, log
}

func mustRunOK(t *testing.T, eng *jobs.Engine, st *store.Store, jobID string) {
	t.Helper()
	if fin, log := runJob(t, eng, st, jobID); fin.Status != "ok" {
		t.Fatalf("run of %s: %s: %s\n%s", jobID, fin.Status, fin.Summary, log)
	}
}

func mustRefuse(t *testing.T, eng *jobs.Engine, st *store.Store, jobID, why string) domain.JobRun {
	t.Helper()
	fin, log := runJob(t, eng, st, jobID)
	if fin.Status != "failed" {
		t.Fatalf("run of %s should have been refused (%s), got %s: %s\n%s", jobID, why, fin.Status, fin.Summary, log)
	}
	if !strings.Contains(fin.Summary, why) {
		t.Fatalf("run of %s was refused, but the summary does not say %q: %s", jobID, why, fin.Summary)
	}
	return fin
}

func addJob(t *testing.T, st *store.Store, eng *jobs.Engine, id, kind, spec string) {
	t.Helper()
	j := domain.Job{ID: id, Name: id, Kind: kind, Enabled: true, Spec: json.RawMessage(spec)}
	if err := eng.ValidateJob(j); err != nil {
		t.Fatalf("validate %s: %v", id, err)
	}
	if err := st.UpsertJob(context.Background(), j); err != nil {
		t.Fatalf("upsert %s: %v", id, err)
	}
}

func resticSnaps(t *testing.T, host *driver.MockHost, jobID string) int {
	t.Helper()
	snaps, err := host.ListBackupSnapshots(context.Background(), "vault", domain.RepoCredentials{}, "")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, s := range snaps {
		for _, tag := range s.Tags {
			if tag == "diskyard-job:"+jobID {
				n++
			}
		}
	}
	return n
}

func mediaBackup(t *testing.T, eng *jobs.Engine, st *store.Store, id string) {
	t.Helper()
	sh, err := st.GetShare(context.Background(), "media")
	if err != nil {
		t.Fatal(err)
	}
	addJob(t, st, eng, id, "backup.restic", fmt.Sprintf(`{"repo":"vault","shareId":%q,"keepDaily":7}`, sh.ID))
}

func TestBackupOfAnEmptiedShareIsRefused(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")
	host.SetSourceState("/srv/media", onDisk)
	mustRunOK(t, eng, st, "docs")
	before := resticSnaps(t, host, "docs")

	host.SetSourceState("/srv/media", emptied)
	fin := mustRefuse(t, eng, st, "docs", "is empty")
	if !strings.Contains(fin.Summary, "Nothing was backed up") {
		t.Fatalf("the refusal should say that nothing was backed up: %s", fin.Summary)
	}
	if got := resticSnaps(t, host, "docs"); got != before {
		t.Fatalf("a refused run changed the repository: %d snapshots, had %d", got, before)
	}
}

func TestBackupOfAShareWhoseDiskIsNotMountedIsRefused(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")
	host.SetSourceState("/srv/media", onDisk)
	mustRunOK(t, eng, st, "docs")
	before := resticSnaps(t, host, "docs")

	for _, gone := range []domain.SourceState{diskGone, diskGoneWrittenTo} {
		host.SetSourceState("/srv/media", gone)
		mustRefuse(t, eng, st, "docs", "/srv/media is not mounted")
	}
	if got := resticSnaps(t, host, "docs"); got != before {
		t.Fatalf("a refused run changed the repository: %d snapshots, had %d", got, before)
	}

	// Once the disk is back the job runs again.
	host.SetSourceState("/srv/media", onDisk)
	mustRunOK(t, eng, st, "docs")
}

// fstab or ZFS can tell that a mount is missing even before the first run.
func TestBackupIsRefusedWhenTheHostSaysTheMountIsMissing(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")
	missing := diskGone
	missing.Problem = "/srv/media is a mount point in /etc/fstab, but nothing is mounted there"
	host.SetSourceState("/srv/media", missing)
	mustRefuse(t, eng, st, "docs", "a mount point in /etc/fstab")
	if got := resticSnaps(t, host, "docs"); got != 0 {
		t.Fatalf("a refused first run wrote %d snapshots", got)
	}
}

func TestBackupOfAMissingSourceIsRefused(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")
	host.SetSourceState("/srv/media", domain.SourceState{MountPoint: "/"})
	mustRefuse(t, eng, st, "docs", "does not exist")
}

// A new share starts empty. Its first backups must run, until a run has seen
// something in it.
func TestANewEmptyShareIsBackedUpUntilItHasHeldData(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")
	host.SetSourceState("/srv/media", diskGone)
	mustRunOK(t, eng, st, "docs")
	mustRunOK(t, eng, st, "docs")

	// Data arrives on a disk mounted there now.
	host.SetSourceState("/srv/media", onDisk)
	mustRunOK(t, eng, st, "docs")

	host.SetSourceState("/srv/media", diskGone)
	mustRefuse(t, eng, st, "docs", "/srv/media is not mounted")
	host.SetSourceState("/srv/media", emptied)
	mustRefuse(t, eng, st, "docs", "is empty")
}

// A job that ran before the guard existed has no record of what its source
// looked like. An empty source is then refused: it ran with data before.
func TestAJobThatRanBeforeHasHadData(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")
	if err := st.InsertJobRun(context.Background(), domain.JobRun{ID: "older", JobID: "docs", Kind: "backup.restic", Trigger: "schedule", Status: "running", StartedAt: "2026-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishJobRun(context.Background(), "older", "ok", "Backed up", "", 1); err != nil {
		t.Fatal(err)
	}
	host.SetSourceState("/srv/media", diskGone)
	mustRefuse(t, eng, st, "docs", "is empty")
}

func TestMirrorsRefuseAnEmptyOrUnmountedShare(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	addJob(t, st, eng, "sync", "mirror.rclone", `{"shareName":"media","remoteName":"b2-offsite","destPath":"media","mode":"sync","maxDelete":50}`)
	addJob(t, st, eng, "copy", "mirror.rclone", `{"shareName":"media","remoteName":"b2-offsite","destPath":"media","mode":"copy"}`)

	// Syncing an empty folder can only delete: refused even at the first run.
	host.SetSourceState("/srv/media", diskGone)
	fin, log := runJob(t, eng, st, "sync")
	if fin.Status != "failed" || !strings.Contains(fin.Summary, "is empty") || ranRclone(log) {
		t.Fatalf("a sync mirror of an empty folder must be refused before rclone runs: %s: %s\n%s", fin.Status, fin.Summary, log)
	}
	// Copying it deletes nothing; a new share's first copy runs.
	mustRunOK(t, eng, st, "copy")

	host.SetSourceState("/srv/media", onDisk)
	mustRunOK(t, eng, st, "sync")
	mustRunOK(t, eng, st, "copy")

	host.SetSourceState("/srv/media", diskGone)
	for _, id := range []string{"sync", "copy"} {
		fin, log := runJob(t, eng, st, id)
		if fin.Status != "failed" || ranRclone(log) {
			t.Fatalf("mirror %s of a share whose disk is gone must be refused before rclone runs: %s: %s\n%s", id, fin.Status, fin.Summary, log)
		}
	}
}

// ranRclone tells from a run's log whether the mock host ran rclone.
func ranRclone(log string) bool {
	return strings.Contains(log, "rclone copy") || strings.Contains(log, "rclone sync")
}

func TestSnapshotAndReplicationJobsRefuseAnUnmountedShare(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	addJob(t, st, eng, "snaps", "snap.create", `{"shareName":"media","keepCount":1}`)
	addJob(t, st, eng, "repl", "repl.send", `{"shareName":"media","target":"backup/media"}`)
	host.SetSourceState("/srv/media", onDisk)
	mustRunOK(t, eng, st, "snaps")
	mustRunOK(t, eng, st, "repl")
	snaps, _ := host.ListSnapshots(context.Background(), "media", "/srv/media")

	host.SetSourceState("/srv/media", diskGone)
	mustRefuse(t, eng, st, "snaps", "/srv/media is not mounted")
	if _, log := runJob(t, eng, st, "repl"); strings.Contains(log, "zfs send") {
		t.Fatalf("replication ran from a share whose disk is gone:\n%s", log)
	}
	after, _ := host.ListSnapshots(context.Background(), "media", "/srv/media")
	if len(after) != len(snaps) || after[0].Name != snaps[0].Name {
		t.Fatalf("a refused snapshot job changed the snapshots:\n before %v\n after  %v", snaps, after)
	}
}

func TestBackupRefusesDifferentNonEmptyDiskAtSameMountPoint(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")

	diskA := domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdb1", MountIdentity: "uuid:disk-a",
	}
	diskB := domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdb1", MountIdentity: "uuid:disk-b",
	}
	unidentified := domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdb1",
	}

	host.SetSourceState("/srv/media", diskA)
	mustRunOK(t, eng, st, "docs")
	before := resticSnaps(t, host, "docs")

	// A different non-empty disk mounted at the exact same path must be refused.
	host.SetSourceState("/srv/media", diskB)
	fin := mustRefuse(t, eng, st, "docs", "different filesystem is mounted at /srv/media")
	if !strings.Contains(fin.Summary, "Nothing was backed up") {
		t.Fatalf("refusal should say nothing was backed up: %s", fin.Summary)
	}

	// An unidentifiable mount replacing a previously identified disk must also be refused.
	host.SetSourceState("/srv/media", unidentified)
	mustRefuse(t, eng, st, "docs", "Cannot confirm the same filesystem is mounted at /srv/media")

	if got := resticSnaps(t, host, "docs"); got != before {
		t.Fatalf("refused runs changed the repository: %d snapshots, had %d", got, before)
	}

	// Mounting the expected disk back lets the job run again.
	host.SetSourceState("/srv/media", diskA)
	mustRunOK(t, eng, st, "docs")
}

func TestBackupRefusesDifferentFSTypeAtSameMountPointWithoutIdentity(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")

	host.SetSourceState("/srv/media", domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media", FSType: "ext4", MountSource: "/dev/sdb1",
	})
	mustRunOK(t, eng, st, "docs")

	host.SetSourceState("/srv/media", domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media", FSType: "xfs", MountSource: "/dev/sdb1",
	})
	mustRefuse(t, eng, st, "docs", "different filesystem is mounted at /srv/media")
}

func TestBackupAllowsDeviceRenameOnReboot(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")
	mediaBackup(t, eng, st, "noid")

	// With stable identity: /dev/sdb1 -> /dev/sdc1 after reboot succeeds.
	host.SetSourceState("/srv/media", domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdb1", MountIdentity: "uuid:disk-a",
	})
	mustRunOK(t, eng, st, "docs")

	host.SetSourceState("/srv/media", domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdc1", MountIdentity: "uuid:disk-a",
	})
	mustRunOK(t, eng, st, "docs")

	// Without stable identity: /dev/sdb1 -> /dev/sdc1 after reboot still does not false-alarm.
	host.SetSourceState("/srv/media", domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdb1",
	})
	mustRunOK(t, eng, st, "noid")

	host.SetSourceState("/srv/media", domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdc1",
	})
	mustRunOK(t, eng, st, "noid")
}

func TestExistingSourceRecordUpgradesAndEnforcesMountIdentity(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")

	// Simulate a pre-upgrade record that only stored mountPoint and hadData.
	legacy := `{"/srv/media":{"mountPoint":"/srv/media","hadData":true}}`
	if err := st.SetMetaFlag(context.Background(), "source-guard:docs", legacy); err != nil {
		t.Fatal(err)
	}

	diskA := domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdb1", MountIdentity: "uuid:disk-a",
	}
	diskB := domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdc1", MountIdentity: "uuid:disk-b",
	}

	// First run after upgrade succeeds without false alarm and persists MountIdentity.
	host.SetSourceState("/srv/media", diskA)
	mustRunOK(t, eng, st, "docs")

	// Subsequent swap to a different non-empty disk is refused.
	host.SetSourceState("/srv/media", diskB)
	mustRefuse(t, eng, st, "docs", "different filesystem is mounted at /srv/media")
}

func TestMirrorAndSnapshotRefuseDifferentNonEmptyDiskAtSameMountPoint(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	addJob(t, st, eng, "sync", "mirror.rclone", `{"shareName":"media","remoteName":"b2-offsite","destPath":"media","mode":"sync","maxDelete":50}`)
	addJob(t, st, eng, "snaps", "snap.create", `{"shareName":"media","keepCount":1}`)

	diskA := domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdb1", MountIdentity: "uuid:disk-a",
	}
	diskB := domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media",
		FSType: "ext4", MountSource: "/dev/sdb1", MountIdentity: "uuid:disk-b",
	}

	host.SetSourceState("/srv/media", diskA)
	mustRunOK(t, eng, st, "sync")
	mustRunOK(t, eng, st, "snaps")
	snapsBefore, _ := host.ListSnapshots(context.Background(), "media", "/srv/media")

	host.SetSourceState("/srv/media", diskB)
	fin, log := runJob(t, eng, st, "sync")
	if fin.Status != "failed" || !strings.Contains(fin.Summary, "different filesystem is mounted at /srv/media") || ranRclone(log) {
		t.Fatalf("sync mirror on a swapped disk must be refused before rclone runs: %s: %s\n%s", fin.Status, fin.Summary, log)
	}
	mustRefuse(t, eng, st, "snaps", "different filesystem is mounted at /srv/media")
	snapsAfter, _ := host.ListSnapshots(context.Background(), "media", "/srv/media")
	if len(snapsAfter) != len(snapsBefore) {
		t.Fatalf("a refused snapshot job changed snapshots: had %d, got %d", len(snapsBefore), len(snapsAfter))
	}
}

func TestBackupRefusesDifferentMountCoveringExistingData(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")

	// Folder already held data directly on /.
	host.SetSourceState("/srv/media", domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/", FSType: "ext4", MountSource: "/dev/sda1", MountIdentity: "uuid:root",
	})
	mustRunOK(t, eng, st, "docs")

	// Mounting a different disk over /srv/media hides the previous data and must be refused.
	host.SetSourceState("/srv/media", domain.SourceState{
		Exists: true, IsDir: true, MountPoint: "/srv/media", FSType: "ext4", MountSource: "/dev/sdb1", MountIdentity: "uuid:disk-b",
	})
	mustRefuse(t, eng, st, "docs", "different filesystem is mounted")
}

func TestSourceGuardUsesAllRetainedJobRunsButNotRestores(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     string
		failures int
	}{
		{"success beyond first page", "backup.restic", 55},
		{"restore only", domain.RunKindBackupRestore, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, st, host, _ := newTestJobsEnv(t)
			mediaBackup(t, eng, st, "docs")
			for i := 0; i <= tc.failures; i++ {
				r := domain.JobRun{ID: fmt.Sprintf("r-%d", i), JobID: "docs", Kind: "backup.restic", Status: "failed",
					StartedAt: fmt.Sprintf("2026-01-01T00:%02d:00Z", i)}
				if i == 0 {
					r.Kind, r.Status = tc.kind, "ok"
				}
				if err := st.InsertJobRun(t.Context(), r); err != nil {
					t.Fatal(err)
				}
			}
			host.SetSourceState("/srv/media", emptied)
			if tc.kind == domain.RunKindBackupRestore {
				mustRunOK(t, eng, st, "docs")
			} else {
				mustRefuse(t, eng, st, "docs", "is empty")
				if got := resticSnaps(t, host, "docs"); got != 0 {
					t.Fatalf("empty source produced %d snapshots", got)
				}
				// Repeated refusals eventually evict even the oldest success.
				// That cannot turn this folder into a new, empty source.
				if err := st.PruneJobRuns(t.Context(), "docs", 1); err != nil {
					t.Fatal(err)
				}
				mustRefuse(t, eng, st, "docs", "is empty")
			}
		})
	}
}

func TestSourceGuardPartialHistoryProtectsUnrecordedEmptySource(t *testing.T) {
	eng, st, host, _ := newTestJobsEnv(t)
	mediaBackup(t, eng, st, "docs")
	if err := st.SetMetaFlag(t.Context(), "source-guard:docs", `{"/srv/other":{"mountPoint":"/srv/other","hadData":true}}`); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertJobRun(t.Context(), domain.JobRun{ID: "older", JobID: "docs", Kind: "backup.restic", Status: "ok", StartedAt: "2026-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	host.SetSourceState("/srv/media", emptied)
	mustRefuse(t, eng, st, "docs", "is empty")
}
