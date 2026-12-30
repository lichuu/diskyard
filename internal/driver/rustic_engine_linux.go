package driver

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// rusticEngine runs Rustic (https://rustic.cli.rs), which reads and writes
// the repositories restic does. What Diskyard knows of Rustic's command
// line, environment and output is in this file (reading) and in
// rustic_backup_linux.go (writing).
//
// Rustic is run as root, and Rustic reads a config profile that can start
// programs (hooks, a password command, warm-up commands, an rclone
// command). It looks for its default profile rustic.toml in the user's
// config folder, in /etc/rustic and in the current folder. Diskyard names
// the profile instead: an empty file in a fresh folder only root can open,
// given by absolute path, so Rustic reads that file and no other. That
// folder is also the current folder, and Rustic's environment holds only
// the variables set here.
type rusticEngine struct{}

func init() { allowedTools["rustic"] = true }

// rusticProfile is the name of the empty profile Diskyard gives Rustic.
const rusticProfile = "diskyard"

func (rusticEngine) Program() string     { return "rustic" }
func (rusticEngine) SummaryName() string { return "Rustic" }

func (rusticEngine) Open(repo string, creds domain.RepoCredentials) (engineRepo, error) {
	bin := findTool("rustic")
	if bin == "" {
		return nil, fmt.Errorf("rustic is %w", errNotInstalled)
	}
	sess, addr, err := newRusticSession(repo, creds)
	if err != nil {
		return nil, err
	}
	if addr.rclone != nil {
		if err := checkRclone(context.Background()); err != nil {
			sess.close()
			return nil, err
		}
	}
	return &rusticRepo{bin: bin, sess: sess, b2: addr.b2, repo: repo, creds: creds, listLocks: addr.locks}, nil
}

// newRusticSession turns one of Diskyard's repository addresses (restic's
// form, as a job stores it) and its credentials into Rustic's environment.
// Credentials are checked as for restic, and each goes into one variable
// Diskyard names; none becomes an argument.
func newRusticSession(repo string, creds domain.RepoCredentials) (*toolSession, rusticAddr, error) {
	if err := validateBackupRepo(repo); err != nil {
		return nil, rusticAddr{}, err
	}
	if err := domain.ValidateRepoCredentials("restic", repo, creds.Env); err != nil {
		return nil, rusticAddr{}, err
	}
	env := creds.Env
	if env == nil {
		env = map[string]string{}
	}
	addr, err := rusticAddress(repo, env)
	if err != nil {
		return nil, rusticAddr{}, err
	}
	s := &toolSession{env: backupToolBaseEnv(), repo: repo}
	if creds.Password != "" {
		s.secrets = append(s.secrets, creds.Password)
		s.env = append(s.env, "RUSTIC_PASSWORD="+creds.Password)
	}
	for _, f := range domain.RepoCredentialFields("restic", repo) {
		if v := creds.Env[f.Key]; v != "" && f.Secret {
			s.secrets = append(s.secrets, v)
		}
	}
	s.secrets = append(s.secrets, addr.secrets...)
	if addr.rclone != nil {
		if err := s.addRemote(&addr); err != nil {
			s.close()
			return nil, rusticAddr{}, err
		}
	}
	s.env = append(s.env, "RUSTIC_REPOSITORY="+addr.repository)
	s.env = append(s.env, addr.env...)
	// The profile: an empty file in a new folder only root can open, which
	// is also Rustic's current folder.
	if _, err := s.writeFile(rusticProfile+".toml", ""); err != nil {
		s.close()
		return nil, rusticAddr{}, err
	}
	return s, addr, nil
}

// rusticAddr is where Rustic finds a repository: its RUSTIC_REPOSITORY
// and the backend settings it reads from OPENDAL_ variables.
type rusticAddr struct {
	repository string
	env        []string
	secrets    []string      // to mask, besides the credentials as they are stored
	b2         *b2Bucket     // a B2 bucket whose ID is still to be looked up
	rclone     *rcloneRemote // a remote whose files are still to be written
	locks      lockLister
}

var (
	// s3:[http[s]://]host[:port]/bucket[/prefix], as restic takes it.
	rusticS3HostRe   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	rusticBucketRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)
	rusticB2BucketRe = regexp.MustCompile(`^[A-Za-z0-9-]{6,50}$`)
	rusticRcloneRe   = regexp.MustCompile(`^rclone:[A-Za-z0-9_][A-Za-z0-9_.-]*:`)
)

// rusticAddress maps a repository address to Rustic's settings. Each part
// is checked before it is passed on: a value that Rustic, OpenDAL or rclone
// would read as something else never gets there. A nil env says that the
// credentials are not known; what depends on them is then not checked, and
// the result is good for nothing else.
func rusticAddress(repo string, env map[string]string) (rusticAddr, error) {
	backend := domain.RepoBackend("restic", repo)
	switch backend {
	case "local":
		p := strings.TrimPrefix(repo, "local:")
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return rusticAddr{}, fmt.Errorf("rustic takes a local repository only by its full path, not %q", domain.HideRepoLogin(repo))
		}
		// "local:" always: Rustic reads a path with a colon in it as
		// <backend>:<location> otherwise.
		return rusticAddr{repository: "local:" + p, locks: localLocks(p)}, nil
	case "rclone":
		target := strings.TrimPrefix(repo, "rclone:")
		if !rusticRcloneRe.MatchString(repo) || strings.HasPrefix(strings.ToLower(target), "local:") {
			return rusticAddr{}, fmt.Errorf("rustic rclone repository %q must name a configured rclone remote", domain.HideRepoLogin(repo))
		}
		// Rustic starts rclone, which must read Diskyard's remotes.
		return rusticAddr{repository: repo, env: []string{"RCLONE_CONFIG=" + rcloneConfigPath}, locks: rcloneLocks(target, rcloneConfigPath, nil, domain.RedactURLUserinfo)}, nil
	case "s3":
		return rusticS3(repo, env)
	case "b2":
		return rusticB2(repo, env)
	case "rest":
		return rusticREST(repo, env)
	case "azure":
		return rusticAzure(repo, env)
	case "gs":
		return rusticGCS(repo, env)
	case "sftp":
		return rusticSFTP(repo, env)
	case "swift":
		return rusticSwift(repo, env)
	}
	return rusticAddr{}, fmt.Errorf("rustic cannot use this %s repository", backend)
}

// s3Address reads s3:[http[s]://]host[:port]/bucket[/folder]: the server's
// URL, the bucket and the repository's folder in it as rusticRoot gives it.
func s3Address(repo string) (endpoint, bucket, root string, err error) {
	rest := strings.TrimPrefix(repo, "s3:")
	if !strings.HasPrefix(rest, "http://") && !strings.HasPrefix(rest, "https://") {
		rest = "https://" + rest
	}
	bad := errors.New("give it as s3:[https://]host/bucket[/folder]")
	u, err := url.Parse(rest)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || !rusticS3HostRe.MatchString(u.Host) {
		return "", "", "", bad
	}
	bucket, prefix, _ := strings.Cut(strings.Trim(u.Path, "/"), "/")
	if !rusticBucketRe.MatchString(bucket) {
		return "", "", "", bad
	}
	if root, err = rusticRoot(prefix); err != nil {
		return "", "", "", bad
	}
	return u.Scheme + "://" + u.Host, bucket, root, nil
}

func rusticS3(repo string, env map[string]string) (rusticAddr, error) {
	endpoint, bucket, root, err := s3Address(repo)
	if err != nil {
		return rusticAddr{}, fmt.Errorf("rustic cannot use S3 repository %q: %w", domain.HideRepoLogin(repo), err)
	}
	region := env["AWS_DEFAULT_REGION"]
	if region == "" {
		region = "us-east-1"
	}
	s3 := s3Bucket{endpoint: endpoint, bucket: bucket, region: region, keyID: env["AWS_ACCESS_KEY_ID"], key: env["AWS_SECRET_ACCESS_KEY"]}
	return rusticAddr{repository: "opendal:s3", locks: s3.locks(root), env: []string{
		"OPENDAL_ENDPOINT=" + s3.endpoint,
		"OPENDAL_BUCKET=" + bucket,
		"OPENDAL_ROOT=" + root,
		"OPENDAL_REGION=" + region,
		"OPENDAL_ACCESS_KEY_ID=" + env["AWS_ACCESS_KEY_ID"],
		"OPENDAL_SECRET_ACCESS_KEY=" + env["AWS_SECRET_ACCESS_KEY"],
		// Only the keys given here: no AWS config files, no instance
		// credentials.
		"OPENDAL_DISABLE_CONFIG_LOAD=true",
		"OPENDAL_DISABLE_EC2_METADATA=true",
		// A bucket with Object Lock refuses an upload without a checksum.
		// restic sends this one, so storage it can write to accepts it.
		"OPENDAL_CHECKSUM_ALGORITHM=md5",
	}}, nil
}

// b2Address reads b2:bucket[:folder].
func b2Address(repo string) (bucket, root string, err error) {
	bucket, prefix, _ := strings.Cut(strings.TrimPrefix(repo, "b2:"), ":")
	root, err = rusticRoot(prefix)
	if err != nil || !rusticB2BucketRe.MatchString(bucket) {
		return "", "", errors.New("give it as b2:bucket[:folder]")
	}
	return bucket, root, nil
}

func rusticB2(repo string, env map[string]string) (rusticAddr, error) {
	bucket, root, err := b2Address(repo)
	if err != nil {
		return rusticAddr{}, fmt.Errorf("rustic cannot use B2 repository %q: %w", domain.HideRepoLogin(repo), err)
	}
	b := &b2Bucket{name: bucket, keyID: env["B2_ACCOUNT_ID"], key: env["B2_ACCOUNT_KEY"]}
	return rusticAddr{repository: "opendal:b2", b2: b, locks: b.locks(root), env: []string{
		"OPENDAL_BUCKET=" + bucket,
		"OPENDAL_ROOT=" + root,
		"OPENDAL_APPLICATION_KEY_ID=" + b.keyID,
		"OPENDAL_APPLICATION_KEY=" + b.key,
	}}, nil
}

// rusticRoot is the folder of a repository inside its bucket, "/" for the
// bucket itself.
func rusticRoot(prefix string) (string, error) {
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return "/", nil
	}
	if strings.Contains(prefix, "//") || hasDotDot(prefix) || strings.Contains(prefix, "\\") {
		return "", errors.New("bad folder")
	}
	for _, seg := range strings.Split(prefix, "/") {
		if seg == "." {
			return "", errors.New("bad folder")
		}
	}
	return "/" + prefix, nil
}

type rusticRepo struct {
	bin  string
	sess *toolSession
	b2   *b2Bucket

	// What finding and clearing restic's locks takes.
	repo      string
	creds     domain.RepoCredentials
	listLocks lockLister

	// The items node found, by snapshot and path. A rusticRepo serves one
	// operation, and what a snapshot holds never changes.
	nodes map[[2]string]rusticNode
}

func (r *rusticRepo) Close()                  { r.sess.close() }
func (r *rusticRepo) Mask(text string) string { return r.sess.mask(text) }

// command is rustic with Diskyard's profile and nothing from the terminal:
// no progress bars, times as they were stored, no input. A value from
// outside comes only after "--" (see snapshotArg).
func (r *rusticRepo) command(ctx context.Context, args ...string) (*toolCmd, error) {
	return r.commandWith(ctx, func(prog string, args []string) (string, []string) { return prog, args }, args...)
}

// commandWith is command started the way wrap says (see lowPriority).
func (r *rusticRepo) commandWith(ctx context.Context, wrap func(string, []string) (string, []string), args ...string) (*toolCmd, error) {
	if r.b2 != nil {
		id, err := r.b2.lookup(ctx)
		if err != nil {
			return nil, errors.New(r.sess.mask(err.Error()))
		}
		r.sess.env = append(r.sess.env, "OPENDAL_BUCKET_ID="+id)
		r.b2 = nil
	}
	global := []string{"-P", filepath.Join(r.sess.dir, rusticProfile), "--no-progress", "--show-time-offset"}
	prog, args := wrap(r.bin, append(global, args...))
	cmd := stopGently(exec.CommandContext(ctx, prog, args...))
	cmd.Env = r.sess.env
	cmd.Dir = r.sess.dir
	cmd.Stdin = nil
	return cmd, nil
}

// snapshotArg is Rustic's SNAPSHOT[:PATH]. A snapshot is a hex ID or
// "latest", so the argument never starts with "-". The path is an
// absolute one inside the snapshot; it may hold any character a file
// name can (the callers check what a person asks for).
func snapshotArg(snapshot, p string) (string, error) {
	if snapshot != latestSnapshot {
		if err := domain.ValidateBackupSnapshotID(snapshot); err != nil {
			return "", err
		}
	}
	if p == "" {
		return snapshot, nil
	}
	if !strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) || hasDotDot(p) {
		return "", fmt.Errorf("invalid path inside the backup %q", p)
	}
	return snapshot + ":" + p, nil
}

// rusticErrors is what Rustic logged as an error and the message of its
// final error, on one line, without the help text and backtrace notes
// around them.
func rusticErrors(stderr string) string {
	var keep []string
	lines := strings.Split(stderr, "\n")
	for i := 0; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		switch {
		case strings.HasPrefix(l, "[ERROR]"):
			keep = append(keep, strings.TrimSpace(strings.TrimPrefix(l, "[ERROR]")))
		case l == "Message:":
			for i++; i < len(lines) && strings.TrimSpace(lines[i]) != ""; i++ {
				keep = append(keep, strings.TrimSpace(lines[i]))
			}
		case strings.HasPrefix(l, "error:") && !strings.Contains(l, "experienced an error"):
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "; ")
}

// failure is rusticFailure, masked, and with the reason rclone gives where
// Rustic only says that rclone ended.
func (r *rusticRepo) failure(ctx context.Context, what string, err error, stderr string) string {
	msg := rusticFailure(what, err, r.sess.mask(stderr)).Error()
	if strings.Contains(stderr, "rclone exited before it could start") && r.listLocks != nil {
		if _, reason := r.listLocks(ctx); reason != nil {
			msg = fmt.Sprintf("%s failed: %v", what, reason)
		}
	}
	return r.sess.mask(msg)
}

// rusticFailure is a failed rustic run, with rusticErrors, or the end of
// what it printed when it logged no error.
func rusticFailure(what string, err error, stderr string) error {
	msg := rusticErrors(stderr)
	if msg == "" {
		var tail tailBuffer
		_, _ = tail.Write([]byte(stderr))
		msg = tail.String()
	}
	if msg == "" {
		return fmt.Errorf("%s failed: %w", what, err)
	}
	if rusticTooOldRe.MatchString(msg) {
		return fmt.Errorf("%s failed: the installed Rustic is too old: Diskyard needs Rustic 0.12.0 or later (%s)", what, msg)
	}
	return fmt.Errorf("%s failed: %w: %s", what, err, msg)
}

// rusticTooOldRe is what Rustic 0.11 says to the options Diskyard needs of
// 0.12: ls with both --json and --long, and prune's --keep-marked.
var rusticTooOldRe = regexp.MustCompile(`the argument '--json' cannot be used with '--long'|unexpected argument '--keep-marked`)

// run runs rustic and returns what it printed on standard output, at most
// maxBackupToolOutput bytes. Errors are masked.
func (r *rusticRepo) run(ctx context.Context, what string, args ...string) ([]byte, error) {
	cmd, err := r.command(ctx, args...)
	if err != nil {
		return nil, err
	}
	stdout := &cappedBuffer{max: maxBackupToolOutput}
	stderr := newRusticLog(io.Discard)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = stderr.finish(what, cmd.Run())
	if err == nil && stdout.overflow {
		err = fmt.Errorf("output exceeded %d bytes", maxBackupToolOutput)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("rustic %s: %w", what, ctx.Err())
		}
		return nil, errors.New(r.failure(ctx, "rustic "+what, err, string(stderr.keep.Bytes())))
	}
	return stdout.Bytes(), nil
}

// Size is the files in the repository. Rustic lists them without opening
// it.
func (r *rusticRepo) Size(ctx context.Context) (domain.RepoSize, error) {
	out, err := r.run(ctx, "repoinfo", "repoinfo", "--only-files", "--json")
	if err != nil {
		return domain.RepoSize{}, err
	}
	return parseRusticRepoSize(out)
}

// parseRusticRepoSize reads `rustic repoinfo --only-files --json`.
func parseRusticRepoSize(out []byte) (domain.RepoSize, error) {
	var info struct {
		Files struct {
			Repo []struct {
				Size int64 `json:"size"`
			} `json:"repo"`
		} `json:"files"`
	}
	if err := json.Unmarshal(out, &info); err != nil || len(info.Files.Repo) == 0 {
		return domain.RepoSize{}, errors.New("rustic repoinfo did not give the repository's size")
	}
	size := domain.RepoSize{Method: domain.RepoMeasuredRustic}
	for _, f := range info.Files.Repo {
		if err := addRepoBytes(&size, f.Size, true); err != nil {
			return domain.RepoSize{}, err
		}
	}
	return size, nil
}

func (r *rusticRepo) Snapshots(ctx context.Context) ([]domain.BackupSnapshot, error) {
	out, err := r.run(ctx, "snapshots", "snapshots", "--json")
	if err != nil {
		return nil, err
	}
	return parseRusticSnapshots(out)
}

// rusticSnapshot is one snapshot in `rustic snapshots --json`.
type rusticSnapshot struct {
	ID       string   `json:"id"`
	Time     string   `json:"time"`
	Hostname string   `json:"hostname"`
	Paths    []string `json:"paths"`
	Tags     []string `json:"tags"`
	Summary  *struct {
		TotalBytes int64 `json:"total_bytes_processed"`
	} `json:"summary"`
}

// decodeRusticSnapshots reads `rustic snapshots --json`, which lists
// snapshots in groups.
func decodeRusticSnapshots(out []byte) ([]rusticSnapshot, error) {
	var groups []struct {
		Snapshots []rusticSnapshot `json:"snapshots"`
	}
	if err := json.Unmarshal(out, &groups); err != nil {
		return nil, fmt.Errorf("reading rustic's snapshot list: %w", err)
	}
	if groups == nil {
		return nil, errors.New("rustic returned a null snapshot list")
	}
	var all []rusticSnapshot
	seen := make(map[string]bool)
	for _, g := range groups {
		if g.Snapshots == nil {
			return nil, errors.New("rustic returned a group without a snapshot list")
		}
		for _, s := range g.Snapshots {
			if !domain.BackupSnapshotIDRe.MatchString(s.ID) {
				return nil, fmt.Errorf("rustic listed a snapshot with invalid ID %q", s.ID)
			}
			// Counting a snapshot twice can put the same ID on both
			// sides of a retention decision.
			if seen[s.ID] {
				return nil, fmt.Errorf("rustic listed snapshot %s more than once", s.ID)
			}
			seen[s.ID] = true
		}
		all = append(all, g.Snapshots...)
	}
	return all, nil
}

// parseRusticSnapshots reads `rustic snapshots --json`: the snapshots in
// groups (by host, label and paths), each group oldest first. They are
// returned as restic lists them: all of them, oldest first, with restic's
// short IDs and times.
func parseRusticSnapshots(out []byte) ([]domain.BackupSnapshot, error) {
	list, err := decodeRusticSnapshots(out)
	if err != nil {
		return nil, err
	}
	type timed struct {
		at time.Time
		sn domain.BackupSnapshot
	}
	var all []timed
	for _, s := range list {
		sn := domain.BackupSnapshot{ID: s.ID[:8], Time: s.Time, Hostname: s.Hostname, Paths: s.Paths}
		if len(s.Tags) > 0 {
			sn.Tags = s.Tags
		}
		if s.Summary != nil {
			sn.SizeBytes = s.Summary.TotalBytes
		}
		at, err := time.Parse(time.RFC3339Nano, s.Time)
		if err == nil {
			// Go writes a time as restic does: "Z" for UTC.
			sn.Time = at.Format(time.RFC3339Nano)
		}
		all = append(all, timed{at, sn})
	}
	sort.SliceStable(all, func(i, k int) bool { return all[i].at.Before(all[k].at) })
	res := make([]domain.BackupSnapshot, 0, len(all))
	for _, t := range all {
		res = append(res, t.sn)
	}
	return res, nil
}

// rusticNode is one item of `rustic ls --json --long`. Its path is
// relative to the folder listed.
type rusticNode struct {
	Path  string `json:"path"`
	Type  string `json:"type"`
	Size  int64  `json:"size"`
	Mtime string `json:"mtime"`
	Atime string `json:"atime"`
	Mode  uint32 `json:"mode"`
	UID   *int   `json:"uid"`
	GID   *int   `json:"gid"`
	// The ACLs are among them.
	Xattrs []rusticXattr `json:"extended_attributes"`
}

type rusticXattr struct {
	Name  string `json:"name"`
	Value []byte `json:"value"`
}

// entry is the node as an item of the snapshot; dir is the folder that
// was listed.
func (n rusticNode) entry(dir string) snapshotEntry {
	mod := n.Mtime
	if t, err := time.Parse(time.RFC3339Nano, n.Mtime); err == nil {
		mod = t.UTC().Format(time.RFC3339)
	}
	kind := entryOther
	switch n.Type {
	case "file":
		kind = entryFile
	case "dir":
		kind = entryDir
	}
	size := n.Size
	if kind == entryDir {
		size = 0
	}
	return snapshotEntry{Path: underDir(dir, n.Path), Kind: kind, Size: size, ModTime: mod}
}

// underDir is rel inside dir, as written: a name is never cleaned away.
func underDir(dir, rel string) string {
	if dir == "/" {
		return "/" + rel
	}
	return dir + "/" + rel
}

// errNotInSnapshot is a path a snapshot does not hold.
var errNotInSnapshot = errors.New("not in the snapshot")

var errNameNotUTF8 = errors.New("rustic cannot list this backup in one go: it holds a file name that is not UTF-8. The file is stored, and each folder can be listed")

// ls is lsAs. A folder with a name that is not UTF-8, where Rustic's
// listing breaks off, is read from the tree the repository stores for it
// instead. Not so with recursive: that would take a run for every folder.
func (r *rusticRepo) ls(ctx context.Context, snapshot, dir string, recursive bool, visit func(rusticNode) bool) error {
	seen := map[string]bool{}
	err := r.lsAs(ctx, snapshot, dir, recursive, func(n rusticNode) bool {
		if !recursive {
			seen[n.Path] = true
		}
		return visit(n)
	})
	if recursive || !errors.Is(err, errNameNotUTF8) {
		return err
	}
	return r.lsTree(ctx, snapshot, dir, func(n rusticNode) bool { return seen[n.Path] || visit(n) })
}

// lsTree lists folder dir from `rustic cat tree`, which prints the stored
// tree. Its names are escaped as restic escapes them. A byte that is not
// UTF-8 becomes U+FFFD, as in restic's listing.
func (r *rusticRepo) lsTree(ctx context.Context, snapshot, dir string, visit func(rusticNode) bool) error {
	arg, err := snapshotArg(snapshot, dir)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := r.command(ctx, "cat", "tree", "--", arg)
	if err != nil {
		return err
	}
	stderr := newRusticLog(io.Discard)
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	stopped, readErr := readRusticTree(bufio.NewReaderSize(out, 64<<10), visit)
	if stopped || readErr != nil {
		cancel()
	}
	waitErr := stderr.finish("cat tree", cmd.Wait())
	switch {
	case stopped:
		return nil
	case waitErr != nil && rusticErrors(string(stderr.keep.Bytes())) != "":
		return errors.New(r.failure(ctx, "rustic cat tree", waitErr, string(stderr.keep.Bytes())))
	case readErr != nil:
		return fmt.Errorf("rustic cat tree: reading the folder: %w", readErr)
	case waitErr != nil:
		return errors.New(r.failure(ctx, "rustic cat tree", waitErr, string(stderr.keep.Bytes())))
	}
	return nil
}

// readRusticTree decodes {"nodes":[...]} one node at a time: a node lists
// every piece of its file.
func readRusticTree(in io.Reader, visit func(rusticNode) bool) (stopped bool, err error) {
	dec := json.NewDecoder(in)
	for _, want := range []json.Token{json.Delim('{'), "nodes", json.Delim('[')} {
		if t, err := dec.Token(); err != nil || t != want {
			return false, errors.Join(errors.New("it is not a stored folder"), err)
		}
	}
	for dec.More() {
		var n struct {
			rusticNode
			Name string `json:"name"`
		}
		if err := dec.Decode(&n); err != nil {
			return false, err
		}
		name, err := strconv.Unquote(`"` + n.Name + `"`)
		if err != nil {
			return false, fmt.Errorf("a file name in it cannot be read: %w", err)
		}
		// As in readRusticNodes; a stored name is one part of a path.
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			continue
		}
		n.Path = string([]rune(name))
		if !visit(n.rusticNode) {
			return true, nil
		}
	}
	for _, want := range []json.Token{json.Delim(']'), json.Delim('}')} {
		if t, err := dec.Token(); err != nil || t != want {
			return false, errors.Join(errors.New("the folder is incomplete"), err)
		}
	}
	return false, nil
}

// lsAs streams `rustic ls --json --long` of folder dir ("" for the whole
// snapshot) to visit, and stops Rustic once visit returns false. A folder
// the snapshot does not hold is errNotInSnapshot.
func (r *rusticRepo) lsAs(ctx context.Context, snapshot, dir string, recursive bool, visit func(rusticNode) bool) error {
	arg, err := snapshotArg(snapshot, dir)
	if err != nil {
		return err
	}
	args := []string{"ls", "--json", "--long"}
	if recursive {
		args = append(args, "--recursive")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := r.command(ctx, append(args, "--", arg)...)
	if err != nil {
		return err
	}
	stderr := newRusticLog(io.Discard)
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	stopped, readErr := readRusticNodes(bufio.NewReaderSize(out, 64<<10), visit)
	if stopped || (readErr != nil && !errors.Is(readErr, io.EOF)) {
		// Nothing reads the rest: without a stop Rustic would wait forever
		// to write it.
		cancel()
	}
	waitErr := stderr.finish("ls", cmd.Wait())
	if stopped {
		return nil
	}
	if waitErr != nil {
		if ctx.Err() != nil && readErr == nil {
			return fmt.Errorf("rustic ls: %w", ctx.Err())
		}
		if strings.Contains(string(stderr.keep.Bytes()), "not found in tree") {
			return errNotInSnapshot
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) && rusticErrors(string(stderr.keep.Bytes())) == "" {
			// Stopped by Diskyard after output it could not read.
			return fmt.Errorf("rustic ls: reading its listing: %w", readErr)
		}
		if strings.Contains(string(stderr.keep.Bytes()), "path contains invalid UTF-8 characters") {
			// The file is in the snapshot and restores; Rustic only cannot
			// print its name.
			return errNameNotUTF8
		}
		return errors.New(r.failure(ctx, "rustic ls", waitErr, string(stderr.keep.Bytes())))
	}
	if readErr != nil {
		return fmt.Errorf("rustic ls: %w", readErr)
	}
	return nil
}

// readRusticNodes decodes the JSON array `rustic ls --json --long` prints
// one item at a time, so a listing of millions of files is never held
// whole.
func readRusticNodes(in io.Reader, visit func(rusticNode) bool) (stopped bool, err error) {
	dec := json.NewDecoder(in)
	open, err := dec.Token()
	if err != nil {
		return false, err
	}
	if open != json.Delim('[') {
		return false, errors.New("expected a JSON array of snapshot entries")
	}
	for dec.More() {
		var n rusticNode
		if err := dec.Decode(&n); err != nil {
			return false, err
		}
		// A name that would lead out of the folder listed (only a
		// damaged or forged repository holds one) is left out.
		if n.Path == "" || strings.ContainsRune(n.Path, 0) || strings.HasPrefix(n.Path, "/") || hasDotDot(n.Path) {
			continue
		}
		if !visit(n) {
			return true, nil
		}
	}
	if _, err := dec.Token(); err != nil {
		return false, fmt.Errorf("incomplete snapshot listing: %w", err)
	}
	return false, nil
}

// node finds item p of the snapshot by listing the folder it is in. An
// item it found is remembered: each run opens the repository again. An
// error or a missing item is not, nor is anything of latestSnapshot, which
// may become another snapshot.
func (r *rusticRepo) node(ctx context.Context, snapshot, p string) (rusticNode, bool, error) {
	key := [2]string{snapshot, p}
	if n, ok := r.nodes[key]; ok {
		return n, true, nil
	}
	var found rusticNode
	ok := false
	base := path.Base(p)
	err := r.ls(ctx, snapshot, path.Dir(p), false, func(n rusticNode) bool {
		if n.Path == base {
			found, ok = n, true
			return false
		}
		return true
	})
	if errors.Is(err, errNotInSnapshot) {
		return found, false, nil
	}
	if ok && err == nil && snapshot != latestSnapshot {
		if r.nodes == nil {
			r.nodes = map[[2]string]rusticNode{}
		}
		r.nodes[key] = found
	}
	return found, ok, err
}

func (r *rusticRepo) List(ctx context.Context, snapshot, dir string, visit func(snapshotEntry) bool) error {
	if dir != "/" {
		self, ok, err := r.node(ctx, snapshot, dir)
		if err != nil || !ok {
			return err
		}
		e := self.entry(path.Dir(dir))
		if !visit(e) || e.Kind != entryDir {
			return nil
		}
	}
	err := r.ls(ctx, snapshot, dir, false, func(n rusticNode) bool { return visit(n.entry(dir)) })
	if errors.Is(err, errNotInSnapshot) {
		return nil
	}
	return err
}

// browse is List for a caller that needs no more of dir itself than what it
// is. List finds that in the folder above, in a run of its own, and each run
// opens the repository again. browse lists dir first, and looks above only
// when Rustic finds no such folder or its answer cannot tell: `rustic ls` of
// a file prints the file, as it prints a folder that holds only a file of
// the folder's own name. Any other failure, such as a repository out of
// reach, is returned at once: List would only wait for it again.
func (r *rusticRepo) browse(ctx context.Context, snapshot, dir string, visit func(snapshotEntry) bool) error {
	if dir == "/" {
		return r.List(ctx, snapshot, dir, visit)
	}
	isDir := false       // dir is a folder, and visit knows
	var same *rusticNode // the first item, when it may be dir itself
	pass := func(n rusticNode) bool {
		if !isDir {
			isDir = true
			if !visit(snapshotEntry{Path: dir, Kind: entryDir}) {
				return false
			}
		}
		return visit(n.entry(dir))
	}
	err := r.ls(ctx, snapshot, dir, false, func(n rusticNode) bool {
		if !isDir && same == nil && n.Path == path.Base(dir) && n.Type != "dir" {
			same = &n
			return true
		}
		if same != nil {
			first := *same
			same = nil
			if !pass(first) {
				return false
			}
		}
		return pass(n)
	})
	switch {
	case !isDir && (errors.Is(err, errNotInSnapshot) || err != nil && strings.Contains(err.Error(), "is not a directory")):
		return r.List(ctx, snapshot, dir, visit)
	case isDir || err != nil:
		return err
	case same == nil:
		visit(snapshotEntry{Path: dir, Kind: entryDir})
		return nil
	}
	self, ok, err := r.node(ctx, snapshot, dir)
	if err != nil || !ok {
		return err
	}
	if self.Type == "dir" {
		pass(*same)
		return nil
	}
	visit(self.entry(path.Dir(dir)))
	return nil
}

func (r *rusticRepo) Walk(ctx context.Context, snapshot string, visit func(snapshotEntry) bool) error {
	return r.ls(ctx, snapshot, "", true, func(n rusticNode) bool { return visit(n.entry("/")) })
}

// resolve turns latestSnapshot into the ID of the newest snapshot, so
// that a restore and its check read the same one even when a backup ends
// between them.
func (r *rusticRepo) resolve(ctx context.Context, snapshot string) (string, error) {
	if snapshot != latestSnapshot {
		return snapshot, nil
	}
	out, err := r.run(ctx, "snapshots", "snapshots", "--json")
	if err != nil {
		return "", err
	}
	list, err := decodeRusticSnapshots(out)
	if err != nil {
		return "", err
	}
	var newest time.Time
	id := ""
	for _, s := range list {
		at, err := time.Parse(time.RFC3339Nano, s.Time)
		if err == nil && domain.BackupSnapshotIDRe.MatchString(s.ID) && (id == "" || at.After(newest)) {
			newest, id = at, s.ID
		}
	}
	if id == "" {
		return "", errors.New("the repository holds no snapshot")
	}
	return id, nil
}

// runLogged streams both channels through a single writer. On SIGINT
// Rustic can exit with status zero even during a check or restore. held are
// the folders args names with heldArg.
func (r *rusticRepo) runLogged(ctx context.Context, logOut io.Writer, held []*os.File, args ...string) error {
	cmd, err := r.command(ctx, args...)
	if err != nil {
		return err
	}
	log := newRusticLog(&maskingWriter{w: logOut, mask: r.sess.mask})
	names := &heldNamesWriter{w: log, names: heldNames(held)}
	cmd.ExtraFiles = held
	cmd.Stdout, cmd.Stderr = names, names
	err = cmd.Run()
	names.flush()
	err = log.finish(args[0], err)
	if ctx.Err() != nil {
		return fmt.Errorf("rustic %s: %w", args[0], ctx.Err())
	}
	if err == nil && args[0] == "check" && log.errors > 0 {
		err = errors.New("it logged errors") // whatever its exit status says
	}
	if err != nil {
		return errors.New(r.failure(ctx, "rustic "+args[0], err, string(log.keep.Bytes())))
	}
	return nil
}

// Restore restores into target under each item's full path, as restic
// does. Rustic writes the item it is given into the destination it is
// given, so a file is restored into the folder it was in, and a folder
// into a folder of its own; Diskyard makes those folders (only root can
// open them until then) and afterwards gives a folder the owner, mode,
// extended attributes (and so the ACLs) and times it has in the snapshot,
// which Rustic leaves alone for the folder it restores into.
//
// Rustic has no check after a restore. With verify, every file restored
// is compared, byte for byte, with what `rustic dump` reads of it from
// the repository.
func (r *rusticRepo) Restore(ctx context.Context, snapshot, p string, target *os.File, verify bool, logOut io.Writer) error {
	snapshot, err := r.resolve(ctx, snapshot)
	if err != nil {
		return err
	}
	// Checked before anything is created from p.
	arg, err := snapshotArg(snapshot, p)
	if err != nil {
		return err
	}
	dest := target
	var self rusticNode
	if p != "" {
		var ok bool
		self, ok, err = r.node(ctx, snapshot, p)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s is not in snapshot %s", p, snapshot)
		}
		into := p
		if self.Type != "dir" {
			into = filepath.Dir(p)
		}
		if dest, err = holdBelow(target, into, unix.O_RDONLY, 0o700); err != nil {
			return err
		}
		defer dest.Close()
	}
	if err := r.runLogged(ctx, logOut, []*os.File{dest}, "restore", "--numeric-id", "--", arg, heldArg(0)); err != nil {
		return err
	}
	if p != "" && self.Type == "dir" {
		if err := applyRusticMeta(heldPath(dest), p, self, logOut); err != nil {
			return fmt.Errorf("setting the owner and mode of the restored %s: %w", p, heldErr(dest, err))
		}
	}
	if !verify {
		return nil
	}
	return r.verifyRestored(ctx, snapshot, p, self, heldPath(target), logOut)
}

// applyRusticMeta gives folder dir, the heldPath of one or a path without
// links, the owner, mode, extended attributes and times item, which is n, has
// in the snapshot. The mode in Rustic's listing is Go's os.FileMode, as restic
// stores it.
func applyRusticMeta(dir, item string, n rusticNode, logOut io.Writer) error {
	if n.UID != nil && n.GID != nil {
		if err := os.Chown(dir, *n.UID, *n.GID); err != nil {
			return err
		}
	}
	mode := os.FileMode(n.Mode)
	perm := mode.Perm()
	if mode&os.ModeSetuid != 0 {
		perm |= os.ModeSetuid
	}
	if mode&os.ModeSetgid != 0 {
		perm |= os.ModeSetgid
	}
	if mode&os.ModeSticky != 0 {
		perm |= os.ModeSticky
	}
	if n.Mode != 0 {
		if err := os.Chmod(dir, perm); err != nil {
			return err
		}
	}
	for _, x := range n.Xattrs {
		if x.Name != xattrACLAccess && x.Name != xattrACLDefault {
			// As Rustic does for all below the folder.
			if err := restoreXattr.set(dir, x.Name, x.Value, 0); err != nil {
				_, _ = fmt.Fprintf(logOut, "The restored %s is without its attribute %q: %v\n", item, x.Name, err)
			}
			continue
		}
		held, closed, err := setACL(dir, x.Name, x.Value, mode)
		switch {
		case err != nil:
			return err
		case closed:
			_, _ = fmt.Fprintf(logOut, "The destination cannot hold the ACL of %s, and its mode alone would let in more; only root can open the restored folder until you set its permissions\n", item)
		case !held:
			_, _ = fmt.Fprintf(logOut, "The destination cannot hold the ACL of %s; the restored folder has its owner and mode only\n", item)
		}
	}
	mt, err1 := time.Parse(time.RFC3339Nano, n.Mtime)
	at, err2 := time.Parse(time.RFC3339Nano, n.Atime)
	if err1 == nil {
		if err2 != nil {
			at = mt
		}
		return os.Chtimes(dir, at, mt)
	}
	return nil
}

// verifyRestored compares each file restored from item p (the whole
// snapshot when p is "") with the snapshot.
func (r *rusticRepo) verifyRestored(ctx context.Context, snapshot, p string, self rusticNode, target string, logOut io.Writer) error {
	var files []string
	switch {
	case p != "" && self.Type == "file":
		files = []string{p}
	case p != "" && self.Type != "dir":
		// A symlink or a device: nothing to read back.
	default:
		dir, recursiveFrom := p, p
		if p == "" {
			dir, recursiveFrom = "", "/"
		}
		err := r.ls(ctx, snapshot, dir, true, func(n rusticNode) bool {
			if n.Type == "file" {
				files = append(files, underDir(recursiveFrom, n.Path))
			}
			return true
		})
		if err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := r.compareRestored(ctx, snapshot, f, filepath.Join(target, f)); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(logOut, "Compared %d restored file(s) with the snapshot: all the same\n", len(files))
	return nil
}

// compareRestored reads file p of the snapshot with `rustic dump` and the
// restored copy at local side by side. The copy is opened without
// following a symlink.
func (r *rusticRepo) compareRestored(ctx context.Context, snapshot, p, local string) error {
	fd, err := unix.Open(local, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return fmt.Errorf("the restored %s cannot be read: %w", p, err)
	}
	f := os.NewFile(uintptr(fd), p)
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("the restored %s is not a regular file", p)
	}
	arg, err := snapshotArg(snapshot, p)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := r.command(ctx, "dump", "--", arg)
	if err != nil {
		return err
	}
	stderr := newRusticLog(io.Discard)
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	same, cmpErr := sameContent(out, f)
	if !same || cmpErr != nil {
		cancel()
	}
	waitErr := stderr.finish("dump", cmd.Wait())
	switch {
	case cmpErr != nil:
		return fmt.Errorf("comparing the restored %s: %w", p, cmpErr)
	case !same:
		return fmt.Errorf("the restored %s differs from the snapshot", p)
	case waitErr != nil:
		return errors.New(r.failure(ctx, "rustic dump", waitErr, string(stderr.keep.Bytes())))
	}
	return nil
}

// sameContent reports whether a and b hold the same bytes.
func sameContent(a, b io.Reader) (bool, error) {
	bufA, bufB := make([]byte, 256<<10), make([]byte, 256<<10)
	for {
		n, errA := io.ReadFull(a, bufA)
		if errA != nil && !errors.Is(errA, io.EOF) && !errors.Is(errA, io.ErrUnexpectedEOF) {
			return false, errA
		}
		if _, err := io.ReadFull(b, bufB[:n]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return false, nil // b is shorter
			}
			return false, err
		}
		if !bytes.Equal(bufA[:n], bufB[:n]) {
			return false, nil
		}
		if errA != nil {
			// a has ended: b must end too.
			k, err := io.ReadFull(b, bufB[:1])
			if k > 0 {
				return false, nil
			}
			if errors.Is(err, io.EOF) {
				return true, nil
			}
			return false, err
		}
	}
}

// checkCacheRoot is where checks keep their cache. It can hold gigabytes,
// and /tmp is often in memory.
var checkCacheRoot = "/var/tmp"

func newCheckCache() (string, error) {
	dir, err := os.MkdirTemp(checkCacheRoot, "diskyard-check-")
	if err != nil {
		dir, err = os.MkdirTemp("", "diskyard-check-")
	}
	if err != nil {
		return "", fmt.Errorf("create the check's cache: %w", err)
	}
	return dir, nil
}

// Check checks the repository's structure and, with subset, reads that
// part of the data. Rustic's own sampling reads less than asked for (see
// planRusticRead), so Diskyard lists the packs and passes Rustic either no
// subset (it then reads every pack) or a group n/m it has counted.
//
// The check gets a new, empty cache of its own, as restic's does. In its
// usual one Rustic would read the index and the snapshots, and pass over
// damage to the repository's own files. With none at all it asks for every
// folder record on its own, which takes hours on a remote repository.
func (r *rusticRepo) Check(ctx context.Context, subset string, logOut io.Writer) error {
	cache, err := newCheckCache()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(cache) }()
	args := []string{"check", "--cache-dir", cache}
	if subset != "" {
		if !validVerifySubset(subset) {
			return fmt.Errorf("invalid readDataSubset %q", subset)
		}
		packs, err := r.indexPacks(ctx)
		if err != nil {
			return err
		}
		plan, err := planRusticRead(subset, packs, verifyRandIntn)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(logOut, plan.describe(subset))
		args = append(args, "--read-data")
		if plan.m > 1 {
			args = append(args, fmt.Sprintf("--read-data-subset=%d/%d", plan.n, plan.m))
		}
	}
	if err := r.runLogged(ctx, logOut, nil, args...); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(logOut, "rustic check found no errors")
	return nil
}

// rusticPack is one pack file the index lists.
type rusticPack struct {
	key    uint64 // the ID's first eight bytes, to find a pack listed twice
	size   int64
	bucket uint32 // the ID's first four bytes, little-endian: Rustic's n/m groups by it
	data   bool   // it holds file contents, not trees
}

// rusticIndexPackRe is a line of `rustic list indexpacks` (Rustic 0.12):
// the blob type, the pack's ID, its size and the time it was written
// (empty for packs restic wrote).
var rusticIndexPackRe = regexp.MustCompile(`^(Data|Tree) PackId\(([0-9a-f]{64})\) ([0-9]{1,12})( .*)?$`)

// indexPacks lists the packs of the repository's index, each once. It
// keeps 24 bytes a pack, not the text of the listing.
func (r *rusticRepo) indexPacks(ctx context.Context) ([]rusticPack, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := r.command(ctx, "list", "indexpacks")
	if err != nil {
		return nil, err
	}
	stderr := newRusticLog(io.Discard)
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	packs, readErr := readRusticIndexPacks(out)
	if readErr != nil {
		cancel()
	}
	waitErr := stderr.finish("list indexpacks", cmd.Wait())
	switch {
	case waitErr != nil && (readErr == nil || rusticErrors(string(stderr.keep.Bytes())) != ""):
		if ctx.Err() != nil && readErr == nil {
			return nil, fmt.Errorf("rustic list indexpacks: %w", ctx.Err())
		}
		return nil, errors.New(r.failure(ctx, "rustic list indexpacks", waitErr, string(stderr.keep.Bytes())))
	case readErr != nil:
		return nil, fmt.Errorf("rustic list indexpacks: %w", readErr)
	}
	return packs, nil
}

// readRusticIndexPacks reads `rustic list indexpacks`. A line it does not
// know is an error: a count Diskyard cannot trust is no basis for a check.
func readRusticIndexPacks(in io.Reader) ([]rusticPack, error) {
	var packs []rusticPack
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		m := rusticIndexPackRe.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("unexpected line in the list of packs: %.120q", line)
		}
		id, err := hex.DecodeString(m[2])
		if err != nil {
			return nil, err
		}
		size, err := strconv.ParseInt(m[3], 10, 64)
		if err != nil {
			return nil, err
		}
		packs = append(packs, rusticPack{key: binary.BigEndian.Uint64(id), size: size, bucket: binary.LittleEndian.Uint32(id), data: m[1] == "Data"})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	// A pack two index files list is one pack.
	slices.SortFunc(packs, func(a, b rusticPack) int { return cmp.Compare(a.key, b.key) })
	return slices.CompactFunc(packs, func(a, b rusticPack) bool { return a.key == b.key }), nil
}

// rusticReadPlan is what a check through Rustic reads: every pack (m == 1)
// or the packs whose bucket is n modulo m.
type rusticReadPlan struct {
	n, m             int
	read, packs      int // packs: of the group, of the repository
	readData, data   int // data packs: of the group, of the repository
	readBytes, bytes int64
}

func (p rusticReadPlan) describe(subset string) string {
	head := fmt.Sprintf("Subset %s: Rustic reads ", subset)
	switch {
	case p.m <= 1:
		return head + fmt.Sprintf("every pack (%d, %s)", p.packs, humanSize(p.bytes))
	case p.read == 0:
		return head + fmt.Sprintf("no pack: group %d/%d holds none of the %d packs, so only the structure is checked", p.n, p.m, p.packs)
	}
	return head + fmt.Sprintf("group %d/%d, %d of %d packs (%d of %d with file data, %s of %s)", p.n, p.m, p.read, p.packs, p.readData, p.data, humanSize(p.readBytes), humanSize(p.bytes))
}

// rusticPickTries bounds the search for a group that holds enough.
const rusticPickTries = 64

// planRusticRead turns a validated readDataSubset into what Rustic is to
// read, at least as much as restic reads of the same subset.
//
// Rustic 0.12 (rustic_core 0.14) samples a percentage or a size by
// shuffling the packs and keeping one only while the share left is larger
// than the pack: "100%" leaves out the last pack drawn, and a share
// smaller than a pack reads nothing. Restic reads, of a percentage, that
// share of the packs counted and at least one, and of a size, the same
// share of the packs as of the repository's bytes. Its n/t reads the packs
// whose ID's first byte is n-1 modulo t, which may be none.
//
// So "100%", n/1 and a size of the whole repository read every pack.
// Another percentage or size p becomes a group n/m, m at most 100/p, that
// holds at least restic's count of packs and also that share of the data
// packs, at least one: a data pack is drawn at random, and m is lowered
// from there until the pack's group holds enough. When none does, every
// pack is read; so it is in a repository too small to be split, such as
// one data pack and one tree pack. A group n/t is passed on as asked:
// Rustic groups by the ID's first four bytes, so the t groups cover every
// pack once as restic's do, and a group may be empty, which the log says.
func planRusticRead(subset string, packs []rusticPack, randIntn func(int) int) (rusticReadPlan, error) {
	plan := rusticReadPlan{m: 1}
	var data []rusticPack
	for _, p := range packs {
		if p.data {
			data = append(data, p)
		}
		plan.bytes += p.size
	}
	plan.packs, plan.data = len(packs), len(data)
	plan.read, plan.readData, plan.readBytes = plan.packs, plan.data, plan.bytes
	var pct float64
	switch {
	case verifySubsetGroupRe.MatchString(subset):
		m := verifySubsetGroupRe.FindStringSubmatch(subset)
		n, err1 := strconv.Atoi(m[1])
		t, err2 := strconv.Atoi(m[2])
		if err1 != nil || err2 != nil || n < 1 || n > t || t > math.MaxUint32 {
			return plan, fmt.Errorf("invalid readDataSubset %q", subset)
		}
		if t == 1 {
			return plan, nil
		}
		return plan.withGroup(packs, uint32(n%t), t), nil
	case verifySubsetPctRe.MatchString(subset):
		v, err := strconv.ParseFloat(strings.TrimSuffix(subset, "%"), 64)
		if err != nil || v <= 0 || v > 100 {
			return plan, fmt.Errorf("invalid readDataSubset %q", subset)
		}
		pct = v
	case verifySubsetSizeRe.MatchString(subset):
		size, err := parseSubsetSize(subset)
		if err != nil {
			return plan, err
		}
		if size >= plan.bytes {
			return plan, nil
		}
		pct = float64(size) / float64(plan.bytes) * 100
	default:
		return plan, fmt.Errorf("invalid readDataSubset %q", subset)
	}

	// restic's count: the share of the packs, at least one.
	share := func(n int) int { return max(int(float64(n)*pct/100), 1) }
	needAll, needData := share(len(packs)), share(len(data))
	m0 := int(min(math.Floor(100/pct), float64(len(packs)/needAll), float64(len(data)/needData)))
	if m0 < 2 { // also "100%" and a repository without data
		return plan, nil
	}
	drawn := data[randIntn(len(data))].bucket
	for m := m0; m >= 2 && m > m0-rusticPickTries; m-- {
		if g := plan.withGroup(packs, drawn%uint32(m), m); g.read >= needAll && g.readData >= needData {
			return g, nil
		}
	}
	return plan, nil
}

// withGroup is the plan to read the packs whose bucket is r modulo m.
// Rustic takes them as n/m, n in 1..m.
func (p rusticReadPlan) withGroup(packs []rusticPack, r uint32, m int) rusticReadPlan {
	p.n, p.m = int(r), m
	if r == 0 {
		p.n = m
	}
	p.read, p.readData, p.readBytes = 0, 0, 0
	for _, pk := range packs {
		if pk.bucket%uint32(m) == r {
			p.read++
			p.readBytes += pk.size
			if pk.data {
				p.readData++
			}
		}
	}
	return p
}

// parseSubsetSize reads a size as restic does: k, m, g and t (either case)
// are powers of 1024.
func parseSubsetSize(s string) (int64, error) {
	digits, mult := s, int64(1)
	if i := strings.IndexAny(s, "kKmMgGtT"); i >= 0 && i == len(s)-1 {
		mult = int64(1) << (10 * (1 + strings.IndexByte("kmgt", byte(unicode.ToLower(rune(s[i]))))))
		digits = s[:i]
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/mult {
		return 0, fmt.Errorf("invalid readDataSubset %q", s)
	}
	return n * mult, nil
}
