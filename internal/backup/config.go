// Package backup reports on backups that other tools make: when each was last
// taken, whether it is stale, and which directories it covers. It never
// schedules, runs, writes to, locks, prunes, checks or mounts a backup; the
// only commands it runs are the fixed listings in commandFor. Running a
// backup is internal/job's, for entries with a job.
package backup

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"syscall"

	"diskyard/internal/system"
)

// Kinds of backup repository diskyard can read.
const (
	KindRestic = system.BackupRestic
	KindBorg   = system.BackupBorg
	KindPBS    = system.BackupPBS
	KindKopia  = system.BackupKopia
)

const (
	DefaultMaxAgeHours = system.DefaultBackupMaxAgeHours
	maxEnvFileSize     = 64 << 10
	maxEnvVars         = 64
)

// Config is one entry of the "backups" list in the main config. The type
// lives in internal/system, which loads the config and which this package
// imports for its runner.
type Config = system.BackupConfig

// Validate checks the list and fills in defaults in place. The main config
// calls it, and so must anything that builds the list in code.
func Validate(list []Config) error { return system.ValidateBackups(list) }

var envNameRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// refusedEnvName reports names an env file may not set because they change
// which program runs, what it loads, or how diskyard reads its output.
func refusedEnvName(name string) bool {
	switch name {
	case "PATH", "LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT", "HOME", "IFS", "ENV", "BASH_ENV",
		// The runner pins LC_ALL=C so tool messages stay in English.
		"LC_ALL":
		return true
	}
	return strings.HasPrefix(name, "LD_")
}

// envVar is one variable from an env file. Value is a secret.
type envVar struct {
	Name, Value string
}

// ownerOK decides whether a file owned by uid may hold secrets: root, or the
// user diskyard runs as (the same thing on a real host). Tests replace it.
var ownerOK = func(uid uint32) bool { return uid == 0 || int(uid) == os.Geteuid() }

// readEnvFile reads and checks an env file. Errors name the file, a line
// number and a variable name at most, never a value or a line's text.
func readEnvFile(path string) ([]envVar, error) {
	// O_NONBLOCK so a FIFO put in its place cannot hang the check.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("could not read the env file: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only; nothing to lose on close
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("could not read env file %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("env file %s is not a regular file", path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !ownerOK(st.Uid) {
		return nil, fmt.Errorf("env file %s must be owned by root; run chown root: on it", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("env file %s is readable by group or others (mode %04o); run chmod 600 on it", path, fi.Mode().Perm())
	}
	data, err := io.ReadAll(io.LimitReader(f, maxEnvFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("could not read env file %s: %w", path, err)
	}
	if len(data) > maxEnvFileSize {
		return nil, fmt.Errorf("env file %s is larger than %d KiB", path, maxEnvFileSize>>10)
	}
	return parseEnv(path, string(data))
}

// EnvVar is one variable from an env file. Value is a secret.
type EnvVar = envVar

// ReadEnvFile reads and checks an env file under the same rules as a check
// does. Errors never contain a value.
func ReadEnvFile(path string) ([]EnvVar, error) { return readEnvFile(path) }

// Redact replaces every secret value that appears in s with [redacted],
// longer values first.
func Redact(s string, secrets []string) string { return redact(s, secrets) }

func parseEnv(path, text string) ([]envVar, error) {
	var vars []envVar
	seen := map[string]bool{}
	for i, line := range strings.Split(text, "\n") {
		n := i + 1
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// "export NAME=VALUE", as a shell file sourced by a script has it.
		if rest, ok := strings.CutPrefix(line, "export"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			line = strings.TrimLeft(rest, " \t")
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("env file %s line %d is not NAME=VALUE", path, n)
		}
		if !envNameRe.MatchString(name) {
			return nil, fmt.Errorf("env file %s line %d: the name must be capital letters, digits and underscores, starting with a letter, with nothing before the =", path, n)
		}
		if refusedEnvName(name) {
			return nil, fmt.Errorf("env file %s line %d: %s may not be set here, because it changes which program runs or what it loads", path, n, name)
		}
		if hasControl(value) {
			return nil, fmt.Errorf("env file %s line %d: the value of %s contains a control character (a Windows line ending?)", path, n, name)
		}
		if seen[name] {
			return nil, fmt.Errorf("env file %s line %d: %s is set more than once", path, n, name)
		}
		seen[name] = true
		vars = append(vars, envVar{Name: name, Value: value})
		if len(vars) > maxEnvVars {
			return nil, fmt.Errorf("env file %s sets more than %d variables", path, maxEnvVars)
		}
	}
	return vars, nil
}
