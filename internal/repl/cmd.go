// Package repl is replication: sending a share's snapshots to another pool
// or another server with zfs send/receive or btrfs send/receive, through a
// pipe made here in Go (no shell on this server), over SSH with diskyard's
// own key and known_hosts. It holds the commands and their checks, the
// pipe, the choice of what to send, the run ("diskyard replicate run-unit",
// in diskyard-replicate@.service) and its state files, the key pair and
// trusted host keys, and the fake far servers of the dev host and the demo.
// See DESIGN.md, "Replication to another server".
package repl

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

// Cmd is one program and its arguments. Tool is a bare name (zfs, btrfs,
// ssh, ssh-keyscan, ssh-keygen), found by Exec in the fixed system
// directories.
type Cmd struct {
	Tool string
	Args []string
}

// String is the command as a person would type it, for the log.
func (c Cmd) String() string {
	parts := []string{c.Tool}
	for i, a := range c.Args {
		if c.Tool == "ssh" && i == len(c.Args)-1 {
			// The far command, already quoted for the far shell.
			parts = append(parts, a)
			continue
		}
		if a == "" || strings.ContainsAny(a, " '\"\\$`;&|<>()*?[]#~!{}\t") {
			a = model.ShellQuote(a)
		}
		parts = append(parts, a)
	}
	return strings.Join(parts, " ")
}

// FarPath is the PATH the far commands run with: zfs is in /usr/sbin or
// /sbin, which a non-root account's PATH often lacks, and btrfs in /usr/bin
// or /bin.
const FarPath = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// The properties read with zfs list.
const (
	zfsSourceProps  = "name,encryption"
	zfsSnapListProp = "name,guid,createtxg,creation"
	zfsProbeProps   = "name,receive_resume_token"
)

// --- this server's side ---

// ZFSDataset reads a source dataset's name and encryption.
func ZFSDataset(ds string) Cmd {
	return Cmd{"zfs", []string{"list", "-Hp", "-o", zfsSourceProps, ds}}
}

// ZFSSourceList lists a source dataset's snapshots and bookmarks.
func ZFSSourceList(ds string) Cmd {
	return Cmd{"zfs", []string{"list", "-Hp", "-t", "snapshot,bookmark", "-d", "1", "-o", zfsSnapListProp, ds}}
}

// ZFSSend sends snap (DATASET@NAME), incrementally from base (DATASET@NAME
// or DATASET#NAME) when base is set. raw sends an encrypted dataset as it
// is on disk (-w); otherwise -L -e -c keep large blocks, embedded data and
// compressed blocks as they are. estimate is the dry run that prints the
// size (-n -P).
func ZFSSend(raw bool, base, snap string, estimate bool) Cmd {
	args := []string{"send"}
	if estimate {
		args = append(args, "-n", "-P")
	}
	if raw {
		args = append(args, "-w")
	} else {
		args = append(args, "-L", "-e", "-c")
	}
	if base != "" {
		args = append(args, "-i", base)
	}
	return Cmd{"zfs", append(args, snap)}
}

// ZFSResume sends what an interrupted receive still lacks.
func ZFSResume(token string, estimate bool) Cmd {
	args := []string{"send"}
	if estimate {
		args = append(args, "-n", "-P")
	}
	return Cmd{"zfs", append(args, "-t", token)}
}

// ZFSBookmark marks snap (DATASET@NAME) as DATASET#NAME.
func ZFSBookmark(snap string) Cmd {
	return Cmd{"zfs", []string{"bookmark", snap, strings.Replace(snap, "@", "#", 1)}}
}

// ZFSDestroy destroys DATASET#NAME (a bookmark here) or DATASET@NAME (a
// snapshot on a copy on this server).
func ZFSDestroy(what string) Cmd { return Cmd{"zfs", []string{"destroy", what}} }

// BtrfsShow describes a subvolume.
func BtrfsShow(path string) Cmd { return Cmd{"btrfs", []string{"subvolume", "show", path}} }

// BtrfsSend sends a read-only snapshot, incrementally from parent when set.
func BtrfsSend(parent, snap string) Cmd {
	args := []string{"send", "-q"}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return Cmd{"btrfs", append(args, snap)}
}

// --- the copy's side (here or on the far server) ---

// FarZFSProbe reads the copy's dataset and its resume token.
func FarZFSProbe(target string) []string {
	return []string{"zfs", "list", "-Hp", "-o", zfsProbeProps, target}
}

// FarZFSList lists the copy's snapshots.
func FarZFSList(target string) []string {
	return []string{"zfs", "list", "-Hp", "-t", "snapshot", "-d", "1", "-o", zfsSnapListProp, target}
}

// FarZFSReceive receives into the copy, unmounted and resumable.
func FarZFSReceive(target string) []string {
	return []string{"zfs", "receive", "-u", "-s", target}
}

// FarZFSAbort throws away an interrupted receive's partial state.
func FarZFSAbort(target string) []string { return []string{"zfs", "receive", "-A", target} }

// FarZFSDestroy destroys one of the copy's snapshots (TARGET@NAME).
func FarZFSDestroy(snap string) []string { return []string{"zfs", "destroy", snap} }

// FarBtrfsShow describes a subvolume in the copy's folder.
func FarBtrfsShow(path string) []string { return []string{"btrfs", "subvolume", "show", path} }

// FarBtrfsReceive receives into the copy's folder.
func FarBtrfsReceive(dir string) []string { return []string{"btrfs", "receive", dir} }

// FarBtrfsDelete deletes one of the copy's subvolumes (DIR/NAME).
func FarBtrfsDelete(path string) []string { return []string{"btrfs", "subvolume", "delete", path} }

// Keys are diskyard's own SSH files, in its secrets directory.
type Keys struct {
	// Dir is the secrets directory.
	Dir string
}

// Private is the private key, mode 0600.
func (k Keys) Private() string { return filepath.Join(k.Dir, "replication_ed25519") }

// Public is the public key.
func (k Keys) Public() string { return k.Private() + ".pub" }

// KnownHosts is diskyard's own known_hosts file.
func (k Keys) KnownHosts() string { return filepath.Join(k.Dir, "replication_known_hosts") }

// SSHOptions are the fixed options of every ssh diskyard runs, before -p,
// -l, -- and the host: no configuration file (so nothing in root's ~/.ssh
// or /etc/ssh/ssh_config applies), batch mode (never a prompt), only the
// host keys in diskyard's own known_hosts and never a new one added, only
// diskyard's own key, no agent and no forwarding.
func SSHOptions(k Keys) []string {
	return []string{"-F", "none",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=" + k.KnownHosts(),
		"-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "UpdateHostKeys=no",
		"-o", "CheckHostIP=no",
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityAgent=none",
		"-o", "ConnectTimeout=15",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=4",
		"-o", "LogLevel=ERROR",
		"-T", "-x", "-a",
		"-i", k.Private()}
}

// Far turns the argv of a copy-side command into what runs: the command
// itself for a copy on this server, else ssh with the fixed options and
// one command string, every word single-quoted, run with env so the far
// account's PATH holds zfs and btrfs.
func Far(t system.ReplicationTarget, k Keys, argv []string) Cmd {
	if t.Local() {
		return Cmd{argv[0], append([]string(nil), argv[1:]...)}
	}
	args := SSHOptions(k)
	args = append(args, "-p", strconv.Itoa(t.SSHPort()), "-l", t.User, "--", t.Host,
		model.ShellJoin(append([]string{"env", FarPath}, argv...)))
	return Cmd{"ssh", args}
}

// SSHTest is the command that proves the far server can be reached and
// lets diskyard's key in: it runs zfs version or btrfs version there.
func SSHTest(t system.ReplicationTarget, k Keys) Cmd {
	tool := "zfs"
	if t.Path != "" {
		tool = "btrfs"
	}
	return Far(t, k, []string{tool, "version"})
}

// Keyscan asks a server for its host keys.
func Keyscan(host string, port int) Cmd {
	if port == 0 {
		port = 22
	}
	return Cmd{"ssh-keyscan", []string{"-T", "10", "-t", "ed25519,ecdsa,rsa", "-p", strconv.Itoa(port), "--", host}}
}

// Keygen makes diskyard's key pair.
func Keygen(k Keys) Cmd {
	return Cmd{"ssh-keygen", []string{"-q", "-t", "ed25519", "-N", "", "-C", KeyComment, "-f", k.Private()}}
}

// KeyComment is the comment of diskyard's public key.
const KeyComment = "diskyard-replication"

// --- the check ---

// tokenRe is a zfs receive resume token: hexadecimal and dashes.
var tokenRe = regexp.MustCompile(`^[0-9a-f]+-[0-9a-f]+-[0-9a-f]+-[0-9a-f]+$`)

// fakeTokenRe is the fake host's token.
var fakeTokenRe = regexp.MustCompile(`^fake-[A-Za-z0-9_-]+$`)

func validToken(t string) bool {
	return len(t) < 1<<16 && (tokenRe.MatchString(t) || fakeTokenRe.MatchString(t))
}

// sourceDS is a source dataset: diskyard's own rule for datasets it
// handles, with a parent.
func sourceDS(ds string) bool { return system.ValidDatasetName(ds) && strings.Contains(ds, "/") }

// targetDS is a copy's dataset, by ZFS's rules.
func targetDS(ds string) bool { return model.ValidateZFSDataset(ds) == nil }

// mine reports whether name is a snapshot name diskyard makes.
func mine(name string) bool {
	_, _, ok := model.ParseSnapshotName(name)
	return ok
}

// at splits DATASET<sep>NAME and checks both.
func at(s, sep string, ds func(string) bool) bool {
	d, n, ok := strings.Cut(s, sep)
	return ok && ds(d) && mine(n)
}

func cleanAbs(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/" && !strings.ContainsAny(p, "\x00\n\r")
}

// sourceSnapPath is PATH/.snapshots/NAME of a share's Btrfs snapshot.
func sourceSnapPath(p string) bool {
	dir, name := filepath.Split(p)
	return cleanAbs(p) && mine(name) && strings.HasSuffix(dir, "/"+model.BtrfsSnapDir+"/") && cleanAbs(strings.TrimSuffix(dir, "/"+model.BtrfsSnapDir+"/"))
}

// targetSnapPath is DIR/NAME in a copy's folder.
func targetSnapPath(p string) bool {
	return model.ValidateBtrfsTarget(p) == nil && mine(filepath.Base(p)) && model.ValidateBtrfsTarget(filepath.Dir(p)) == nil
}

// CheckCommand allows exactly these, and nothing recursive or forced:
//
//	zfs list -Hp -o name,encryption SOURCE
//	zfs list -Hp -t snapshot,bookmark -d 1 -o name,guid,createtxg,creation SOURCE
//	zfs send [-n -P] (-w | -L -e -c) [-i SOURCE@NAME|SOURCE#NAME] SOURCE@NAME
//	zfs send [-n -P] -t TOKEN
//	zfs bookmark SOURCE@NAME SOURCE#NAME
//	zfs destroy SOURCE#NAME
//	btrfs subvolume show PATH/.snapshots/NAME
//	btrfs send -q [-p PATH/.snapshots/NAME] PATH/.snapshots/NAME
//	ssh FIXED-OPTIONS -p PORT -l USER -- HOST 'env' 'PATH=...' COPY-SIDE...
//	ssh FIXED-OPTIONS -p PORT -l USER -- HOST 'env' 'PATH=...' 'zfs'|'btrfs' 'version'
//	ssh-keyscan -T 10 -t ed25519,ecdsa,rsa -p PORT -- HOST
//	ssh-keygen -q -t ed25519 -N '' -C diskyard-replication -f KEY
//	zfs version, btrfs version (the test of a copy on this server)
//
// and the copy-side commands, here or (quoted) on the far server:
//
//	zfs list -Hp -o name,receive_resume_token TARGET
//	zfs list -Hp -t snapshot -d 1 -o name,guid,createtxg,creation TARGET
//	zfs receive -u -s TARGET
//	zfs receive -A TARGET
//	zfs destroy TARGET@NAME
//	btrfs subvolume show DIR | DIR/NAME
//	btrfs receive DIR
//	btrfs subvolume delete DIR/NAME
//
// SOURCE is a dataset diskyard handles with a parent, TARGET a dataset by
// ZFS's rules with a parent, NAME a snapshot name diskyard makes (so
// nothing diskyard did not make is ever destroyed or deleted), PATH and DIR
// clean absolute paths.
func CheckCommand(c Cmd, k Keys) error {
	refuse := fmt.Errorf("refusing to run %s with arguments %q", c.Tool, c.Args)
	a := c.Args
	eq := func(want ...string) bool {
		if len(a) < len(want) {
			return false
		}
		for i := range want {
			if a[i] != want[i] {
				return false
			}
		}
		return true
	}
	switch c.Tool {
	case "zfs":
		switch {
		case len(a) == 5 && eq("list", "-Hp", "-o", zfsSourceProps) && sourceDS(a[4]):
			return nil
		case len(a) == 9 && eq("list", "-Hp", "-t", "snapshot,bookmark", "-d", "1", "-o", zfsSnapListProp) && sourceDS(a[8]):
			return nil
		case len(a) >= 2 && a[0] == "send":
			if checkSend(a[1:]) {
				return nil
			}
		case len(a) == 3 && a[0] == "bookmark" && at(a[1], "@", sourceDS) && a[2] == strings.Replace(a[1], "@", "#", 1):
			return nil
		case len(a) == 2 && a[0] == "destroy" && at(a[1], "#", sourceDS):
			return nil
		}
	case "btrfs":
		switch {
		case len(a) == 3 && eq("subvolume", "show") && sourceSnapPath(a[2]):
			return nil
		case len(a) == 3 && eq("send", "-q") && sourceSnapPath(a[2]):
			return nil
		case len(a) == 5 && eq("send", "-q", "-p") && sourceSnapPath(a[3]) && sourceSnapPath(a[4]):
			return nil
		}
	case "ssh":
		if err := checkSSH(a, k); err == nil {
			return nil
		}
	case "ssh-keyscan":
		if len(a) == 8 && eq("-T", "10", "-t", "ed25519,ecdsa,rsa", "-p") && validPort(a[5]) && a[6] == "--" && model.ValidateReplHost(a[7]) == nil {
			return nil
		}
	case "ssh-keygen":
		if len(a) == 9 && eq("-q", "-t", "ed25519", "-N", "", "-C", KeyComment, "-f") && a[8] == k.Private() && cleanAbs(a[8]) {
			return nil
		}
	}
	if (c.Tool == "zfs" || c.Tool == "btrfs") && len(a) == 1 && a[0] == "version" {
		return nil // the connection test of a copy on this server
	}
	if CheckFar(append([]string{c.Tool}, a...)) == nil {
		return nil
	}
	return refuse
}

// checkSend checks zfs send's arguments after "send".
func checkSend(a []string) bool {
	if len(a) >= 2 && a[0] == "-n" && a[1] == "-P" {
		a = a[2:]
	}
	if len(a) == 2 && a[0] == "-t" {
		return validToken(a[1])
	}
	switch {
	case len(a) >= 1 && a[0] == "-w":
		a = a[1:]
	case len(a) >= 3 && a[0] == "-L" && a[1] == "-e" && a[2] == "-c":
		a = a[3:]
	default:
		return false
	}
	if len(a) == 3 && a[0] == "-i" {
		base := at(a[1], "@", sourceDS) || at(a[1], "#", sourceDS)
		sameDS := strings.SplitN(strings.SplitN(a[1], "@", 2)[0], "#", 2)[0] == strings.SplitN(a[2], "@", 2)[0]
		return base && sameDS && at(a[2], "@", sourceDS)
	}
	return len(a) == 1 && at(a[0], "@", sourceDS)
}

func validPort(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && strconv.Itoa(n) == s && n >= 1 && n <= 65535
}

// checkSSH checks ssh's arguments: the fixed options exactly, then -p
// PORT -l USER -- HOST and one command string that unquotes to env, the
// fixed PATH and an allowed copy-side command.
func checkSSH(a []string, k Keys) error {
	opts := SSHOptions(k)
	bad := errors.New("not an allowed ssh command")
	if len(a) != len(opts)+7 {
		return bad
	}
	for i := range opts {
		if a[i] != opts[i] {
			return bad
		}
	}
	if !cleanAbs(k.Private()) || !cleanAbs(k.KnownHosts()) {
		return bad
	}
	r := a[len(opts):]
	if r[0] != "-p" || !validPort(r[1]) || r[2] != "-l" || model.ValidateSSHUser(r[3]) != nil || r[4] != "--" || model.ValidateReplHost(r[5]) != nil {
		return bad
	}
	argv, err := ShellSplit(r[6])
	if err != nil || len(argv) < 3 || argv[0] != "env" || argv[1] != FarPath {
		return bad
	}
	if model.ShellJoin(argv) != r[6] {
		return bad
	}
	far := argv[2:]
	if len(far) == 2 && (far[0] == "zfs" || far[0] == "btrfs") && far[1] == "version" {
		return nil
	}
	return CheckFar(far)
}

// CheckFar checks a copy-side command's argv.
func CheckFar(argv []string) error {
	refuse := fmt.Errorf("refusing to run %q on the copy's side", argv)
	if len(argv) == 0 {
		return refuse
	}
	a := argv[1:]
	eq := func(want ...string) bool {
		if len(a) < len(want) {
			return false
		}
		for i := range want {
			if a[i] != want[i] {
				return false
			}
		}
		return true
	}
	switch argv[0] {
	case "zfs":
		switch {
		case len(a) == 5 && eq("list", "-Hp", "-o", zfsProbeProps) && targetDS(a[4]):
			return nil
		case len(a) == 9 && eq("list", "-Hp", "-t", "snapshot", "-d", "1", "-o", zfsSnapListProp) && targetDS(a[8]):
			return nil
		case len(a) == 4 && eq("receive", "-u", "-s") && targetDS(a[3]):
			return nil
		case len(a) == 3 && eq("receive", "-A") && targetDS(a[2]):
			return nil
		case len(a) == 2 && a[0] == "destroy" && at(a[1], "@", targetDS):
			return nil
		}
	case "btrfs":
		switch {
		case len(a) == 3 && eq("subvolume", "show") && (targetSnapPath(a[2]) || model.ValidateBtrfsTarget(a[2]) == nil):
			return nil
		case len(a) == 2 && a[0] == "receive" && model.ValidateBtrfsTarget(a[1]) == nil:
			return nil
		case len(a) == 3 && eq("subvolume", "delete") && targetSnapPath(a[2]):
			return nil
		}
	}
	return refuse
}

// ShellSplit reads back a command string made of single-quoted words
// separated by single spaces, as ShellJoin writes it (a quote inside a
// word as quote, backslash, quote, quote). Anything else is an error: it is how CheckCommand and
// the fake far server know exactly what the far shell will run.
func ShellSplit(s string) ([]string, error) {
	var out []string
	i := 0
	for i < len(s) {
		if len(out) > 0 {
			if s[i] != ' ' {
				return nil, errors.New("words must be separated by one space")
			}
			i++
		}
		var w strings.Builder
		if i >= len(s) || s[i] != '\'' {
			return nil, errors.New("every word must be single-quoted")
		}
		for {
			if i >= len(s) || s[i] != '\'' {
				return nil, errors.New("unterminated word")
			}
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("unterminated quote")
			}
			w.WriteString(s[i+1 : i+1+j])
			i += j + 2
			if strings.HasPrefix(s[i:], `\''`) {
				w.WriteByte('\'')
				i += 2 // now at the quote that reopens
				continue
			}
			break
		}
		out = append(out, w.String())
	}
	return out, nil
}
