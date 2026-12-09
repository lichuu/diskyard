package demo

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"diskyard/internal/job"
	"diskyard/internal/system"
)

// Getting files back from the offsite backup. The fake restic serves every
// snapshot of offsite from one plain folder, fake/restic-offsite.files,
// laid out as the backed-up paths are (mnt/documents/...). The documents
// share holds the same files as they are now: one deleted since, so it
// comes back under its own name, and one changed since, so it comes back
// beside the one there now. Every reset puts both back and removes what
// visitors restored, into any sample folder, with the restore count.

// backupFiles are offsite's files: the path below /, the contents in the
// backup, and now in the share ("" when it is gone from the share).
var backupFiles = []sampleFile{
	{"mnt/documents/2026/tax-return.pdf", "A pretend tax return.\n", "A pretend tax return.\n"},
	{"mnt/documents/2026/budget.ods", "The budget as it was.\n", "The budget, rewritten.\n"},
	{"mnt/documents/Letters/Bank.pdf", "A pretend letter from the bank.\n", ""},
	{"mnt/documents/Letters/School.pdf", "A pretend letter from the school.\n", "A pretend letter from the school.\n"},
	{"mnt/documents/report.odt", "The report as it was.\n", "The report, rewritten.\n"},
	// A name with a newline in it, as some programs make; it is shown,
	// quoted, and restores like any other.
	{"mnt/documents/Notes\nfrom the meeting.txt", "Pretend notes.\n", ""},
	{"mnt/media/Notes.txt", "What to watch next, as it was.\n", ""},
}

// backupPhotos is how many pretend photos offsite's Photos 2019 folder
// holds: enough that restoring it takes a while in the demo, so it can be
// stopped.
const backupPhotos = 40

// ResticPace is how long the demo's restic takes per file it restores.
const ResticPace = 500 * time.Millisecond

// writeBackupFiles writes offsite's files into top, from scratch.
func writeBackupFiles(top string, now time.Time) error {
	if err := os.RemoveAll(top); err != nil {
		return err
	}
	then := now.AddDate(0, -2, 0)
	write := func(rel, text string) error {
		p := filepath.Join(top, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			return err
		}
		return os.Chtimes(p, then, then)
	}
	for _, f := range backupFiles {
		if err := write(f.path, f.then); err != nil {
			return err
		}
	}
	for i := 1; i <= backupPhotos; i++ {
		if err := write(fmt.Sprintf("mnt/documents/Photos 2019/IMG_%04d.jpg", 1000+i), "A pretend photo.\n"); err != nil {
			return err
		}
	}
	return nil
}

// resetBackupRestores empties the sample folders but media (whose files
// writeVolumes puts back), writes the documents share's files as they are
// now, and forgets offsite's restores.
func resetBackupRestores(sys *system.System, now time.Time) error {
	root := sys.Cfg.ShareRoots[0]
	for _, d := range Folders {
		if d == "media" {
			continue
		}
		host := sys.HostPath(filepath.Join(root, d))
		entries, err := os.ReadDir(host)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(host, e.Name())); err != nil {
				return err
			}
		}
	}
	then := now.AddDate(0, -2, 0)
	for _, f := range backupFiles {
		dir, _ := filepath.Split(f.path)
		if f.now == "" || filepath.Clean(dir) == "mnt/media" {
			continue
		}
		p := sys.HostPath("/" + f.path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(f.now), 0o644); err != nil {
			return err
		}
		if err := os.Chtimes(p, then, then); err != nil {
			return err
		}
	}
	stateDir := filepath.Dir(sys.HostPath(sys.Cfg.StateFile))
	return os.RemoveAll(filepath.Join(job.Dir(stateDir, "offsite"), "restore-files"))
}
