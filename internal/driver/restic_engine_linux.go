package driver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// resticEngine runs restic. What Diskyard knows of restic's command line,
// environment, patterns and output is in this file.
type resticEngine struct{}

func init() { allowedTools["restic"] = true }

// resticUnlockAfterStop bounds the restic unlock that follows a stopped
// backup, so the run still ends well inside TimeoutStopSec.
var resticUnlockAfterStop = 10 * time.Second

var (
	// sftp:[user@]host:/path and sftp://[user@]host[:port]//path
	resticSFTPShortRe = regexp.MustCompile(`^sftp:(([A-Za-z_][A-Za-z0-9._-]*@)?(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9][A-Za-z0-9.-]*)):`)
	resticSFTPURLRe   = regexp.MustCompile(`^sftp://(([A-Za-z_][A-Za-z0-9._-]*@)?(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9][A-Za-z0-9.-]*))(:([0-9]{1,5}))?/`)
)

// resticAccess gives restic its password and repository in its own
// variables, never as arguments, and Diskyard's SSH command for sftp.
var resticAccess = toolAccess{
	passwordVar: "RESTIC_PASSWORD",
	repoEnv: func(repo string) []string {
		env := []string{"RESTIC_REPOSITORY=" + repo}
		if domain.RepoBackend("restic", repo) == "rclone" {
			// restic starts rclone, which must read Diskyard's remotes.
			env = append(env, "RCLONE_CONFIG="+rcloneConfigPath)
		}
		return env
	},
	ssh: func(s *toolSession, repo string, ssh []string) error {
		target, port := "", ""
		if m := resticSFTPURLRe.FindStringSubmatch(repo); m != nil {
			target, port = m[1], m[5]
		} else if m := resticSFTPShortRe.FindStringSubmatch(repo); m != nil {
			target = m[1]
		} else {
			return fmt.Errorf("cannot read the SSH host of sftp repository %q", domain.HideRepoLogin(repo))
		}
		if port != "" {
			ssh = append(ssh, "-p", port)
		}
		ssh = append(ssh, target, "-s", "sftp")
		s.args = append(s.args, "-o", "sftp.command="+strings.Join(ssh, " "))
		return nil
	},
}

func (resticEngine) Program() string     { return "restic" }
func (resticEngine) SummaryName() string { return "" }

// CanWrite: restic writes every repository Diskyard takes, with every
// exclude pattern it takes.
func (resticEngine) CanWrite(string, []string, []string) error { return nil }

func (resticEngine) CanOpen(string, map[string]string) error { return nil }

func (resticEngine) Open(repo string, creds domain.RepoCredentials) (engineRepo, error) {
	bin := findTool("restic")
	if bin == "" {
		return nil, fmt.Errorf("restic is %w", errNotInstalled)
	}
	if strings.HasPrefix(repo, "azure:") && resticLacksAzure(bin) {
		return nil, fmt.Errorf("restic is %w with support for Azure", errNotInstalled)
	}
	sess, err := newToolSession("restic", repo, creds)
	if err != nil {
		return nil, err
	}
	return &resticRepo{bin: bin, sess: sess}, nil
}

// resticLacksAzure: Debian builds restic without Azure, and such a restic
// calls the address an invalid backend. `restic options` lists the options
// of each kind of storage it was built with.
func resticLacksAzure(bin string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "options")
	cmd.Env = backupToolBaseEnv()
	out, err := cmd.Output()
	return err == nil && strings.Contains(string(out), " s3.") && !strings.Contains(string(out), " azure.")
}

type resticRepo struct {
	bin  string
	sess *toolSession
}

func (r *resticRepo) Close()                  { r.sess.close() }
func (r *resticRepo) Mask(text string) string { return r.sess.mask(text) }

// args puts the session's global flags before restic's subcommand.
func (r *resticRepo) args(a ...string) []string {
	return append(append([]string{}, r.sess.args...), a...)
}

// unlockCmd is `restic unlock`, which removes only locks whose process is
// gone or that are stale; a lock held by a live restic stays.
func (r *resticRepo) unlockCmd(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.bin, r.args("unlock")...)
	cmd.Env = r.sess.env
	return cmd
}

func unlockWith(cmd *toolCmd, logOut io.Writer) {
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(logOut, "restic unlock: %v: %s\n", err, strings.TrimSpace(out.String()))
	}
}

// A run that was killed leaves its lock in the repository, and every later
// forget would be refused.
func (r *resticRepo) ReadyToWrite(ctx context.Context, logOut io.Writer) error {
	unlockWith(stopGently(r.unlockCmd(ctx)), logOut)
	return nil
}

// unlockAfterStop: restic before 0.17 (Ubuntu 24.04 ships 0.16) writes its
// lock file, waits 200ms, and only then registers the lock for removal on
// Ctrl-C: interrupted in between, it exits and leaves the lock. Once a
// stopped restic is gone its lock is stale, so clear it before the run
// ends, within a fixed time even though the run's own context is over (it
// only deletes files, so killing it at the limit is harmless).
func (r *resticRepo) unlockAfterStop(ctx context.Context, logOut io.Writer) {
	if ctx.Err() == nil {
		return
	}
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resticUnlockAfterStop)
	defer cancel()
	cmd := r.unlockCmd(uctx)
	cmd.WaitDelay = time.Second
	unlockWith(&toolCmd{Cmd: cmd}, logOut)
}

// runLow runs restic at low priority with its output in logOut.
func (r *resticRepo) runLow(ctx context.Context, args []string, logOut io.Writer) error {
	prog, args := lowPriority(r.bin, args)
	cmd := stopGently(exec.CommandContext(ctx, prog, args...))
	cmd.Env = r.sess.env
	cmd.Stdout, cmd.Stderr = logOut, logOut
	return cmd.Run()
}

func (r *resticRepo) Backup(ctx context.Context, tag string, paths, exclude []string, logOut io.Writer) (*int64, error) {
	args := r.args("backup", "--tag", tag)
	for _, x := range exclude {
		args = append(args, "--exclude="+x)
	}
	args = append(append(args, "--"), paths...)
	// Some restic versions stay silent until the backup is complete.
	_, _ = fmt.Fprintln(logOut, "Starting restic backup")
	out := &resticAdded{w: logOut}
	if err := r.runLow(ctx, args, out); err != nil {
		r.unlockAfterStop(ctx, logOut)
		return nil, fmt.Errorf("restic backup failed: %w", err)
	}
	return out.bytes(), nil
}

// resticAddedRe is the line restic ends a backup with: "Added to the
// repository: 4.091 MiB (2.948 MiB stored)", without the second figure
// before repositories were compressed (0.14). --json has exact figures,
// but the stored one only from 0.17 on, and it would replace the log people
// read.
var resticAddedRe = regexp.MustCompile(`^Added to the repo(?:sitory)?:\s+([0-9.]+)\s+([KMGTPE]i)?B(?:\s+\(([0-9.]+)\s+([KMGTPE]i)?B\s+stored\))?\s*$`)

// resticAdded passes restic's output on and keeps the last line that says
// what a backup added.
type resticAdded struct {
	w     io.Writer
	line  []byte
	added *int64
}

func (a *resticAdded) Write(p []byte) (int, error) {
	for rest := p; len(rest) > 0; {
		end := bytes.IndexByte(rest, '\n')
		part := rest
		if end >= 0 {
			part = rest[:end]
		}
		if len(a.line)+len(part) <= 200 { // a longer line is a file's name
			a.line = append(a.line, part...)
		} else {
			a.line = append(a.line[:0], "..."...)
		}
		if end < 0 {
			break
		}
		a.read()
		rest = rest[end+1:]
	}
	return a.w.Write(p)
}

func (a *resticAdded) read() {
	m := resticAddedRe.FindStringSubmatch(string(a.line))
	a.line = a.line[:0]
	if m == nil {
		return
	}
	num, unit := m[1], m[2]
	if m[3] != "" {
		num, unit = m[3], m[4]
	}
	v, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return
	}
	if unit != "" {
		v *= math.Pow(1024, float64(strings.Index("KMGTPE", unit[:1])+1))
	}
	n := int64(math.Round(v))
	a.added = &n
}

func (a *resticAdded) bytes() *int64 {
	a.read()
	return a.added
}

// Size is the data the snapshots use, as restic stores it. Restic counts
// neither its own index nor data that waits for a prune.
func (r *resticRepo) Size(ctx context.Context) (domain.RepoSize, error) {
	out, err := runBackupTool(ctx, "restic", []string{"stats", "--mode", "raw-data", "--json", "--no-lock"}, r.sess)
	if err != nil {
		return domain.RepoSize{}, err
	}
	var st struct {
		TotalSize *int64 `json:"total_size"`
	}
	if err := json.Unmarshal(out, &st); err != nil || st.TotalSize == nil || *st.TotalSize < 0 {
		return domain.RepoSize{}, errors.New("restic stats did not give the repository's size")
	}
	return domain.RepoSize{CurrentBytes: *st.TotalSize, Method: domain.RepoMeasuredRestic}, nil
}

// Forget: restic needs no check before it prunes, and a run of it means a
// later prune by Rustic must be checked again, so it never reports Checked.
func (r *resticRepo) Forget(ctx context.Context, tag string, keep retention, prune, _ bool, logOut io.Writer) (forgotten, error) {
	if !keep.any() {
		return forgotten{}, nil
	}
	args := r.args("forget", "--tag", tag, "--group-by", "host,tags")
	if prune {
		args = append(args, "--prune")
	}
	if keep.Daily > 0 {
		args = append(args, "--keep-daily", strconv.Itoa(keep.Daily))
	}
	if keep.Weekly > 0 {
		args = append(args, "--keep-weekly", strconv.Itoa(keep.Weekly))
	}
	if keep.Monthly > 0 {
		args = append(args, "--keep-monthly", strconv.Itoa(keep.Monthly))
	}
	if err := r.runLow(ctx, args, logOut); err != nil {
		r.unlockAfterStop(ctx, logOut)
		return forgotten{}, fmt.Errorf("restic forget failed: %w", err)
	}
	return forgotten{Pruned: prune}, nil
}

func (r *resticRepo) Snapshots(ctx context.Context) ([]domain.BackupSnapshot, error) {
	out, err := runBackupTool(ctx, "restic", []string{"snapshots", "--json"}, r.sess)
	if err != nil {
		return nil, err
	}
	return parseResticSnapshots(out)
}

// parseResticSnapshots reads `restic snapshots --json`. The size is the
// bytes the backup read, which restic records from 0.17 on.
func parseResticSnapshots(out []byte) ([]domain.BackupSnapshot, error) {
	var raw []struct {
		ShortID  string   `json:"short_id"`
		ID       string   `json:"id"`
		Time     string   `json:"time"`
		Hostname string   `json:"hostname"`
		Paths    []string `json:"paths"`
		Tags     []string `json:"tags"`
		Summary  *struct {
			TotalBytes int64 `json:"total_bytes_processed"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}
	res := make([]domain.BackupSnapshot, 0, len(raw))
	for _, r := range raw {
		id := r.ShortID
		if id == "" {
			id = r.ID
		}
		sn := domain.BackupSnapshot{ID: id, Time: r.Time, Hostname: r.Hostname, Paths: r.Paths, Tags: r.Tags}
		if r.Summary != nil {
			sn.SizeBytes = r.Summary.TotalBytes
		}
		res = append(res, sn)
	}
	return res, nil
}

// resticNode is one line of `restic ls --json`.
type resticNode struct {
	StructType  string `json:"struct_type"`
	MessageType string `json:"message_type"`
	Type        string `json:"type"`
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	Mtime       string `json:"mtime"`
}

// isNode tells the items of a listing from its snapshot line. restic marks
// them with struct_type (and, from 0.17, message_type); a line with
// neither is taken by its type.
func (n resticNode) isNode() bool {
	if n.StructType == "" && n.MessageType == "" {
		return n.Type != ""
	}
	return n.StructType == "node" || n.MessageType == "node"
}

func (n resticNode) entry() snapshotEntry {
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
	return snapshotEntry{Path: n.Path, Kind: kind, Size: n.Size, ModTime: mod}
}

func (r *resticRepo) List(ctx context.Context, snapshot, dir string, visit func(snapshotEntry) bool) error {
	return r.ls(ctx, []string{"ls", "--json", snapshot, dir}, visit)
}

func (r *resticRepo) Walk(ctx context.Context, snapshot string, visit func(snapshotEntry) bool) error {
	return r.ls(ctx, []string{"ls", "--json", snapshot}, visit)
}

// ls streams `restic ls --json`. visit returning false stops restic early,
// so a folder of millions of files costs no more than the part read. It is
// stopped as on Ctrl-C: killed, it would leave its lock in the repository,
// and the next check would find the repository locked.
func (r *resticRepo) ls(ctx context.Context, args []string, visit func(snapshotEntry) bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := stopGently(exec.CommandContext(ctx, r.bin, r.args(args...)...))
	cmd.Env = r.sess.env
	var stderr tailBuffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	stopped := false
	for sc.Scan() {
		var n resticNode
		if json.Unmarshal(sc.Bytes(), &n) != nil || !n.isNode() {
			continue
		}
		if !visit(n.entry()) {
			stopped = true
			cancel()
			break
		}
	}
	scanErr := sc.Err()
	if scanErr != nil {
		// Nothing reads the rest: without a stop restic would wait forever
		// to write it.
		cancel()
	}
	waitErr := cmd.Wait()
	if stopped {
		return nil
	}
	if scanErr != nil {
		return fmt.Errorf("restic ls: %w", scanErr)
	}
	if waitErr != nil {
		return fmt.Errorf("restic ls: %w: %s", waitErr, stderr.masked(r.sess.mask))
	}
	return nil
}

func (r *resticRepo) Restore(ctx context.Context, snapshot, p string, target *os.File, verify bool, logOut io.Writer) error {
	// restic wants its target to be a folder and not a link, which
	// /proc/self/fd/N alone is: it would try to remove it.
	args := r.args("restore", snapshot, "--target", heldArg(0)+"/.")
	if verify {
		args = append(args, "--verify")
	}
	if p != "" {
		args = append(args, "--include", escapeResticInclude(p))
	}
	cmd := stopGently(exec.CommandContext(ctx, r.bin, args...))
	cmd.Env = r.sess.env
	var tail tailBuffer
	out := &maskingWriter{w: io.MultiWriter(logOut, &tail), mask: r.sess.mask}
	names := &heldNamesWriter{w: out, names: strings.NewReplacer(heldArg(0)+"/.\n", target.Name()+"\n", heldArg(0), target.Name())}
	cmd.ExtraFiles = []*os.File{target}
	cmd.Stdout, cmd.Stderr = names, names
	err := cmd.Run()
	names.flush()
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("restic restore: %w", ctx.Err())
		}
		return fmt.Errorf("restic restore failed: %w: %s", err, tail.masked(r.sess.mask))
	}
	return nil
}

// escapeResticInclude escapes glob metacharacters so restic's --include
// matches the literal snapshot path.
func escapeResticInclude(p string) string {
	var b strings.Builder
	for _, r := range p {
		switch r {
		case '\\', '*', '?', '[', ']':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (r *resticRepo) Check(ctx context.Context, subset string, logOut io.Writer) error {
	args := []string{"check"}
	if subset != "" {
		args = append(args, "--read-data-subset="+subset)
	}
	out, err := runBackupTool(ctx, "restic", args, r.sess)
	if text := strings.TrimSpace(r.sess.mask(string(out))); text != "" {
		_, _ = fmt.Fprintln(logOut, text)
	}
	return err
}
