package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"diskyard/internal/domain"
)

// A backupEngine is the program that makes, lists, restores and checks
// Diskyard's backups. Everything that crosses this interface is Diskyard's
// own: a repository address as a job stores it, credentials as
// domain.RepoCredentials, absolute paths as they were on this machine,
// exclude patterns as domain.ValidateBackupExcludes accepts them. The
// program's flags, environment, pattern syntax and output stay in its
// implementation.
type backupEngine interface {
	// Program names the engine's program in logs and errors.
	Program() string
	// SummaryName names the engine in a backup run's summary: "" for
	// restic, as every summary did before there was a choice.
	SummaryName() string
	// Open readies one repository. It fails with errNotInstalled when the
	// program is missing, and when the credentials do not suit the
	// repository. Close the result: it holds the key files it wrote.
	Open(repo string, creds domain.RepoCredentials) (engineRepo, error)
	// CanWrite reports why the engine cannot make a backup job's backups:
	// the repository's address, an exclude pattern or a folder. paths are
	// the folders the job backs up, as far as they are known.
	CanWrite(repo string, paths, exclude []string) error
	// CanOpen reports why the engine cannot open the repository with the
	// storage credentials env. It looks at both and asks nobody.
	CanOpen(repo string, env map[string]string) error
}

// CanOpen reports why the engine with a domain.BackupEngine* name ("" for
// restic) cannot open repo with the storage credentials env; nil says that
// they are not known.
func CanOpen(engine, repo string, env map[string]string) error {
	e, err := engineNamed(engine)
	if err != nil {
		return err
	}
	return e.CanOpen(repo, env)
}

// CanWrite reports why the engine with a domain.BackupEngine* name ("" for
// restic) cannot make a backup job's backups.
func CanWrite(engine, repo string, paths, exclude []string) error {
	e, err := engineNamed(engine)
	if err != nil {
		return err
	}
	return e.CanWrite(repo, paths, exclude)
}

// latestSnapshot names the newest snapshot of a repository wherever an
// engineRepo takes a snapshot ID.
const latestSnapshot = "latest"

// engineRepo is one repository opened by a backupEngine. A snapshot is an
// ID from Snapshots, or latestSnapshot. Output the program prints goes to
// logOut with the credentials masked; errors are masked too.
type engineRepo interface {
	Close()
	// Mask hides the repository's credentials in text.
	Mask(text string) string

	// ReadyToWrite is called before Backup. restic clears the locks of
	// runs that are gone, so that a run killed earlier (power cut, out of
	// memory) does not block this one; a failure of that is logged, not
	// returned. Rustic, which knows no locks, waits until no restic holds
	// one, and fails when that takes too long.
	ReadyToWrite(ctx context.Context, logOut io.Writer) error
	// Backup stores paths in a new snapshot tagged tag, leaving out what
	// an exclude pattern matches. It runs at low priority. Stopped midway,
	// it leaves the repository usable by the next run. A source that could
	// not be read in full is an error, and so is a folder that is not a
	// repository yet: no engine makes one. added is what the snapshot added
	// to the repository, as stored, nil when the program did not say.
	Backup(ctx context.Context, tag string, paths, exclude []string, logOut io.Writer) (added *int64, err error)
	// Forget removes the snapshots tagged tag that keep does not keep, and
	// with prune the data that only they used. Snapshots without the tag
	// are never removed, and with no retention none are. It runs at low
	// priority. Both engines keep the same snapshots.
	//
	// checked says the repository has been checked before an earlier
	// prune of this job (Rustic's first prune, see rustic_backup_linux.go);
	// the result says whether it now is, and whether Forget pruned. A
	// failure before anything was removed is a nothingForgotten.
	Forget(ctx context.Context, tag string, keep retention, prune, checked bool, logOut io.Writer) (forgotten, error)

	// Snapshots lists every snapshot in the repository, never nil.
	Snapshots(ctx context.Context) ([]domain.BackupSnapshot, error)
	// List calls visit with dir itself (unless dir is /) and then each
	// item directly in it, until visit returns false. A dir that is not
	// in the snapshot gives no entries and no error.
	List(ctx context.Context, snapshot, dir string, visit func(snapshotEntry) bool) error
	// Walk calls visit with every item in the snapshot, until visit
	// returns false.
	Walk(ctx context.Context, snapshot string, visit func(snapshotEntry) bool) error
	// Restore writes item p of the snapshot, or all of it when p is "",
	// into the folder target under its full path: /srv/docs/a.txt lands
	// in target/srv/docs/a.txt. target is held open, so the result lands in
	// it wherever its path leads by then. With verify, the engine reads what
	// it wrote back and compares it with the snapshot.
	Restore(ctx context.Context, snapshot, p string, target *os.File, verify bool, logOut io.Writer) error
	// Check checks the repository's structure and, when subset is set,
	// reads that part of its data: "n/t" (group n of t), "x%" or a size
	// such as "500M" (see validVerifySubset).
	Check(ctx context.Context, subset string, logOut io.Writer) error
	// Size is how much the repository holds, as far as the program can
	// tell: never what the storage keeps of deleted files. It only reads
	// and takes no lock.
	Size(ctx context.Context) (domain.RepoSize, error)
}

// errNotInstalled is the error of an engine whose program is missing, or
// was built without the kind of storage the repository is on.
var errNotInstalled = errors.New("not installed")

// forgotten is what engineRepo.Forget did.
type forgotten struct {
	// Pruned: the data of forgotten snapshots was removed.
	Pruned bool
	// Checked: the repository has been checked before a prune of this
	// job, and need not be checked before the next.
	Checked bool
}

// nothingForgotten is a Forget that failed before it removed anything.
type nothingForgotten struct{ err error }

func (e nothingForgotten) Error() string { return e.err.Error() }
func (e nothingForgotten) Unwrap() error { return e.err }

// retention is how many of a job's newest daily, weekly and monthly
// snapshots Forget keeps. Zero keeps none of that kind.
type retention struct {
	Daily, Weekly, Monthly int
}

// any reports whether retention keeps anything, that is, whether Forget
// may run at all: with none set it would remove every snapshot.
func (k retention) any() bool { return k.Daily > 0 || k.Weekly > 0 || k.Monthly > 0 }

// entryKind is what an item in a snapshot is.
type entryKind int

const (
	entryOther entryKind = iota // a symlink, device, socket, ...
	entryFile                   // a regular file
	entryDir
)

// snapshotEntry is one item in a snapshot.
type snapshotEntry struct {
	Path    string // absolute, as it was on the backed-up machine
	Kind    entryKind
	Size    int64
	ModTime string // RFC 3339 in UTC when the engine gives a time it can read
}

// unrecorded: a folder stored without its owner, mode and times, as Rustic
// stores the folder it backs up and the ones above it. Rustic lists it
// without a time, restic with the year 1.
func (e snapshotEntry) unrecorded() bool {
	return e.Kind == entryDir && (e.ModTime == "" || strings.HasPrefix(e.ModTime, "0001-01-01T00:00:00"))
}

func (e snapshotEntry) file() domain.SnapshotFile {
	return domain.SnapshotFile{Name: path.Base(e.Path), Path: e.Path, IsDir: e.Kind == entryDir, SizeBytes: e.Size, ModTime: e.ModTime}
}

// backupJobTag is the tag of a backup job's own snapshots: its retention
// removes only those.
func backupJobTag(jobID string) string {
	if jobID == "" {
		return "diskyard-job:default"
	}
	return "diskyard-job:" + jobID
}

// engineNamed is the engine with a domain.BackupEngine* name, "" for
// restic.
func engineNamed(engine string) (backupEngine, error) {
	switch engine {
	case "", domain.BackupEngineRestic:
		return resticEngine{}, nil
	case domain.BackupEngineRustic:
		return rusticEngine{}, nil
	}
	return nil, domain.ValidateBackupEngine(engine)
}

// openToRead opens a repository with the engine named, to list, restore or
// check it. Where restic is asked for and not installed, Rustic reads the
// repository instead, if it can; instead then says so, for the run's log
// and summary. A backup never falls back like this: which program writes a
// repository is its owner's choice.
func openToRead(engineName, repo string, creds domain.RepoCredentials) (r engineRepo, engine backupEngine, instead string, err error) {
	if engine, err = engineNamed(engineName); err != nil {
		return nil, nil, "", err
	}
	r, err = engine.Open(repo, creds)
	if engine != (resticEngine{}) || !errors.Is(err, errNotInstalled) || findTool("rustic") == "" {
		return r, engine, "", err
	}
	missing := err.Error()
	if r, err = (rusticEngine{}).Open(repo, creds); err != nil {
		return nil, nil, "", fmt.Errorf("%s, and Rustic cannot read this repository: %w", missing, err)
	}
	return r, rusticEngine{}, missing + ", so Rustic read the repository", nil
}

// lowPriority makes a command yield the CPU and the disks to everything else,
// where nice and ionice are installed.
func lowPriority(prog string, args []string) (string, []string) {
	if p := findTool("ionice"); p != "" {
		prog, args = p, append([]string{"-c3", prog}, args...)
	}
	if p := findTool("nice"); p != "" {
		prog, args = p, append([]string{"-n", "19", prog}, args...)
	}
	return prog, args
}

// RepositoryKey is the same text for every way to write the address of one
// restic repository that Diskyard can tell: with or without local: and
// https://, through a symbolic link, with a slash at the end, with a login
// in it. Runs that share it must not overlap: Rustic takes no locks.
func RepositoryKey(repo string) string {
	repo = strings.TrimSpace(repo)
	if !strings.HasPrefix(repo, "sftp:") {
		repo = domain.HideRepoLogin(repo)
	}
	scheme, rest, _ := strings.Cut(repo, ":")
	switch scheme {
	case "s3":
		rest = strings.TrimPrefix(strings.TrimPrefix(rest, "https://"), "http://")
		host, p, _ := strings.Cut(rest, "/")
		host = strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(host), ":443"), ":80")
		return "s3:" + host + path.Join("/", p)
	case "b2":
		bucket, p, _ := strings.Cut(rest, ":")
		return "b2:" + bucket + ":" + strings.Trim(path.Join("/", p), "/")
	case "rclone":
		remote, p, _ := strings.Cut(rest, ":")
		return "rclone:" + remote + ":" + strings.TrimSuffix(path.Clean(p+"/."), "/")
	case "azure", "gs", "swift", "rest", "sftp":
		return remoteKey(repo)
	}
	p := filepath.Clean(strings.TrimPrefix(repo, "local:"))
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	return p
}
