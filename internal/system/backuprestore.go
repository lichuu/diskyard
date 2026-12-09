package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Getting a file or folder back from a restic backup (DESIGN.md, "Restoring
// from a backup"). restic restores into a private folder made inside the
// destination folder, on the same filesystem, and what it restored is then
// put in place with the snapshot restore's no-replace rename (viaStaging),
// under its own name or one saying where it came from. Nothing in the share
// is ever replaced, merged into or removed.
//
// Every value that reaches restic's command line is checked here first,
// and only the three argument shapes below are ever run
// (CheckResticFilesArgs): the snapshot list, one folder's listing, and a
// restore into descriptor 3, the private folder already opened.

// MaxBackupPath bounds a path inside a backup.
const MaxBackupPath = 4096

// resticRestoreDir is the folder diskyard makes inside the private folder
// for restic to restore into.
const resticRestoreDir = "restored"

// ResticRestoreTarget is where restic restores to: a folder inside the
// private folder, which is passed to restic as descriptor 3, so restic
// never sees a path a client could swap for a link. Not the descriptor's
// own path: that is a link, which restic 0.17 and later would try to
// remove and replace with a folder.
const ResticRestoreTarget = "/proc/self/fd/3/" + resticRestoreDir

var resticIDRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// ValidResticID reports whether id is a restic snapshot id as restic prints
// it: 8 to 64 lower-case hex digits.
func ValidResticID(id string) bool { return resticIDRe.MatchString(id) }

// CheckBackupPath checks a path inside a backup as a browser sends it: an
// absolute path as restic stores it ("/" is the top), clean, without NUL,
// at most MaxBackupPath bytes, each name at most 255 bytes. Any other byte
// a filesystem allows in a name is accepted, newlines included: the path
// is one argument of its own and restic's glob characters are escaped.
func CheckBackupPath(p string) error {
	switch {
	case p == "":
		return &InputError{"Give a path inside the backup, such as /mnt/documents/report.docx."}
	case len(p) > MaxBackupPath || strings.ContainsRune(p, 0):
		return &InputError{"The path is too long or holds a NUL character."}
	case !strings.HasPrefix(p, "/"):
		return &InputError{fmt.Sprintf("%q does not start with /; give the path inside the backup from its top, such as /mnt/documents/report.docx.", p)}
	case p == "/":
		return nil
	}
	for _, c := range strings.Split(p[1:], "/") {
		switch {
		case c == "":
			return &InputError{fmt.Sprintf("%q has an empty part; give a path such as /mnt/documents/report.docx.", p)}
		case c == "." || c == "..":
			return &InputError{fmt.Sprintf("%q holds %q; give the path inside the backup without . or .. parts.", p, c)}
		case len(c) > 255:
			return &InputError{"A name in the path is longer than 255 bytes."}
		}
	}
	return nil
}

// ResticIncludePattern makes restic's --include match the path p alone (and,
// for a folder, what is in it): restic reads *, ?, [ and ] as a glob there
// and \ as an escape, so each is escaped. Byte by byte, so a name that is
// not UTF-8 is passed unchanged.
func ResticIncludePattern(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if strings.IndexByte(`*?[]\`, p[i]) >= 0 {
			b.WriteByte('\\')
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

// The three restic commands a restore from a backup runs. --no-lock on all
// three: they only read, and a lock written into the repository fails on
// append-only or no-delete keys (as the status check's listing does).

// ResticSnapshotsArgs lists every snapshot of the repository.
func ResticSnapshotsArgs(repo string) []string {
	return []string{"--repo", repo, "--no-lock", "--json", "snapshots"}
}

// ResticLsArgs lists dir (the folder itself and what is directly in it; all
// below it with recursive) in snapshot id.
func ResticLsArgs(repo, id, dir string, recursive bool) []string {
	args := []string{"--repo", repo, "--no-lock", "--json", "ls"}
	if recursive {
		args = append(args, "--recursive")
	}
	return append(args, "--", id, dir)
}

// ResticRestoreArgs restores path (and, for a folder, what is in it) out of
// snapshot id into descriptor 3, under its full path there.
func ResticRestoreArgs(repo, id, path string) []string {
	return []string{"--repo", repo, "--no-lock", "--json", "restore", "--target", ResticRestoreTarget,
		"--include=" + ResticIncludePattern(path), "--", id}
}

// CheckResticFilesArgs allows exactly the three shapes above, with a
// repository that cannot be read as a flag, a snapshot id of hex digits
// and a path CheckBackupPath accepts (not the top, for a restore).
func CheckResticFilesArgs(args []string) error {
	// The arguments are not repeated: the repository may hold a password.
	refuse := errors.New("refusing to run restic with arguments of a shape diskyard does not make")
	if len(args) < 5 || args[0] != "--repo" || args[1] == "" || strings.HasPrefix(args[1], "-") || hasControlChar(args[1]) {
		return refuse
	}
	repo := args[1]
	same := func(want []string) error {
		if len(want) != len(args) {
			return refuse
		}
		for i := range want {
			if want[i] != args[i] {
				return refuse
			}
		}
		return nil
	}
	switch args[4] {
	case "snapshots":
		return same(ResticSnapshotsArgs(repo))
	case "ls":
		if len(args) < 3 {
			return refuse
		}
		id, dir := args[len(args)-2], args[len(args)-1]
		if !ValidResticID(id) || CheckBackupPath(dir) != nil {
			return refuse
		}
		return same(ResticLsArgs(repo, id, dir, len(args) == 9))
	case "restore":
		if len(args) != 10 || !strings.HasPrefix(args[7], "--include=") {
			return refuse
		}
		id := args[9]
		path := unescapeInclude(strings.TrimPrefix(args[7], "--include="))
		if !ValidResticID(id) || path == "/" || CheckBackupPath(path) != nil {
			return refuse
		}
		return same(ResticRestoreArgs(repo, id, path))
	}
	return refuse
}

func unescapeInclude(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' && i+1 < len(p) {
			i++
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

// resticListTimeout bounds a listing the web service makes for the page.
const resticListTimeout = 3 * time.Minute

// ResticRead runs one of the listings (snapshots, or one folder) for the
// page, through the runner's RunEnv: bounded in time and in output, as the
// status check's listing is.
func (s *System) ResticRead(ctx context.Context, args, env []string) (Result, error) {
	if err := CheckResticFilesArgs(args); err != nil {
		return Result{}, err
	}
	r, ok := s.Runner.(EnvRunner)
	if !ok {
		return Result{}, errors.New("restic cannot be run here")
	}
	return r.RunEnv(ctx, "restic", args, env, resticListTimeout)
}

// ResticStream runs restic for a restore, line by line and without a time
// limit (a restore may take hours), outside the web service: the real
// program from the job tools, or on the fake host its answer from the fake
// repository (DevRunner). extra are passed as descriptors 3 and up.
func (s *System) ResticStream(ctx context.Context, args, env []string, extra []*os.File, stdout, stderr func(string)) (int, error) {
	if err := CheckResticFilesArgs(args); err != nil {
		return -1, err
	}
	if dev, ok := s.Runner.(*DevRunner); ok {
		return dev.resticStream(ctx, args, env, extra, stdout, stderr)
	}
	p := JobExec{}.Path("restic")
	if p == "" {
		return -1, errors.New("restic is not installed on this server")
	}
	return JobExec{}.Run(ctx, JobCommand{Program: p, Args: args, Env: env, ExtraFiles: extra, Stdout: stdout, Stderr: stderr})
}

// CheckRestoreFolder checks that folder (a path as the host sees it) can
// take a restore: it is reached from / without a link, it is a folder, and
// none of its names is a snapshot folder or one of diskyard's private copy
// folders.
func (s *System) CheckRestoreFolder(folder string) error {
	for _, c := range strings.Split(strings.Trim(folder, "/"), "/") {
		if c == ".zfs" || c == ".snapshots" || strings.HasPrefix(c, RestoreStagingPrefix) {
			return &InputError{fmt.Sprintf("%s is inside %s, where nothing can be restored; choose another folder.", folder, c)}
		}
	}
	fd, err := s.openDir(folder)
	if err != nil {
		return err
	}
	_ = syscall.Close(fd) // read-only
	return nil
}

// BackupRestoreSpec is one restore from a backup.
type BackupRestoreSpec struct {
	// Folder is where it goes: a folder in a share, as the host sees it.
	Folder string
	// Volume is the share's folder, for its limit.
	Volume Volume
	// Path is what is restored, as the backup holds it (absolute).
	Path string
	// Need is how much it takes, from the listing.
	Need int64
	// Taken is when the backup's snapshot was taken, for the name of a
	// copy put beside something already there.
	Taken *time.Time
	// OnStaging is told the private folder's name before anything is
	// restored into it, so a restore that is killed can be tidied up by
	// the next one (RemoveRestoreLeftover).
	OnStaging func(staging string)
	// Extract restores Path into stage (passed to restic as descriptor 3),
	// under its full path there.
	Extract func(ctx context.Context, stage *os.File) error
	// Say gets each step, for the log; nil discards.
	Say func(string)
}

// RestoreFromBackup checks the room in Folder, has Extract restore Path into
// a private folder made there, then puts it in place under its own name, or
// beside what is there as "NAME (from backup YYYY-MM-DD HH-MM).EXT". The
// restored item is found under the private folder one component at a time
// without following a link, and a link in the backup is placed as a link.
// Stopping ctx stops restic and takes the partial result away.
func (s *System) RestoreFromBackup(ctx context.Context, r BackupRestoreSpec) (RestoreDone, error) {
	say := r.Say
	if say == nil {
		say = func(string) {}
	}
	if err := CheckBackupPath(r.Path); err != nil {
		return RestoreDone{}, err
	}
	if r.Path == "/" {
		return RestoreDone{}, &InputError{"Choose a file or folder in the backup to restore, not the whole backup."}
	}
	comps := strings.Split(r.Path[1:], "/")
	parent, name := comps[:len(comps)-1], comps[len(comps)-1]
	done := RestoreDone{RestorePlan: RestorePlan{Into: r.Folder, Name: name}, Bytes: r.Need}
	if err := s.CheckRestoreFolder(r.Folder); err != nil {
		return done, s.scrub(err)
	}
	dst, err := s.openDir(r.Folder)
	if err != nil {
		return done, s.scrub(err)
	}
	defer func() { _ = syscall.Close(dst) }() // read-only
	free, err := freeBytes(dst, r.Volume)
	if err != nil {
		return done, s.scrub(err)
	}
	say(fmt.Sprintf("%s needs about %s; %s has %s free", r.Path, SizeWords(r.Need), r.Folder, SizeWords(free)))
	if r.Need > free {
		return done, &InputError{fmt.Sprintf("%s needs about %s, and %s has only %s free. Make room first, or restore something smaller.", name, SizeWords(r.Need), r.Folder, SizeWords(free))}
	}
	final, err := s.viaStaging(dst, r.Folder, func(staging string) {
		if r.OnStaging != nil {
			r.OnStaging(staging)
		}
		say("restoring into " + joinRel(r.Folder, staging))
	}, func(stage int) (int, string, string, error) {
		if err := syscall.Mkdirat(stage, resticRestoreDir, 0o700); err != nil {
			return -1, "", "", err
		}
		sfd, err := reopen(stage)
		if err != nil {
			return -1, "", "", err
		}
		f := os.NewFile(uintptr(sfd), "staging")
		err = r.Extract(ctx, f)
		_ = f.Close() // read-only
		if err != nil {
			return -1, "", "", err
		}
		from, err := openBelow(stage, append([]string{resticRestoreDir}, parent...), "what restic restored")
		var nf *RestoreNotFound
		if errors.As(err, &nf) {
			return -1, "", "", fmt.Errorf("restic finished but did not restore %s", r.Path)
		}
		if err != nil {
			return -1, "", "", err
		}
		fi, err := os.Lstat(fdPath(from) + "/" + name)
		if err != nil {
			_ = syscall.Close(from) // read-only
			if errors.Is(err, os.ErrNotExist) {
				return -1, "", "", fmt.Errorf("restic finished but did not restore %s", r.Path)
			}
			return -1, "", "", err
		}
		kind := entryKind(fi.Mode())
		if kind == EntryOther {
			_ = syscall.Close(from) // read-only
			return -1, "", "", &InputError{fmt.Sprintf("%s is not a file, folder or link (a device, pipe or socket); diskyard restores only those.", r.Path)}
		}
		done.Kind = kind
		return from, name, kind, nil
	}, r.Taken, "backup", say)
	if err != nil {
		return done, err
	}
	done.Final = final
	return done, nil
}
