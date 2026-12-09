package system

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Kinds of backup repository diskyard can read (internal/backup).
const (
	BackupRestic = "restic"
	BackupBorg   = "borg"
	BackupPBS    = "pbs"
	BackupKopia  = "kopia"
)

const (
	DefaultBackupMaxAgeHours = 36
	maxMaxAgeHours           = 8760
	maxBackups               = 16
	maxRepositoryLen         = 1024
)

// MaxBackups is how many backups may be in force at once, from the config
// and the page together.
const MaxBackups = maxBackups

// BackupConfig is one entry of the "backups" list in the main config. It is
// defined here, not in internal/backup, because that package imports this one
// for its runner; backup.Config is this type.
type BackupConfig struct {
	// Name labels the backup; same rule as a share name.
	Name string `json:"name"`
	// Kind is restic, borg, pbs or kopia.
	Kind string `json:"kind"`
	// Repository is passed to the tool as an argument, always after a flag
	// that takes a value or after "--", so it is never read as an option.
	// For kopia it is the clean absolute path of the config file that
	// "kopia repository connect --config-file" wrote.
	Repository string `json:"repository"`
	// EnvFile is an optional root-owned, mode 0600 file of NAME=VALUE lines
	// with the passwords and keys the tool needs.
	EnvFile string `json:"env_file,omitempty"`
	// MaxAgeHours is how old the newest snapshot may be before the backup
	// counts as stale. Zero means DefaultMaxAgeHours.
	MaxAgeHours int `json:"max_age_hours,omitempty"`
	// Namespace is a Proxmox Backup Server namespace; pbs only.
	Namespace string `json:"namespace,omitempty"`
	// Host, restic and kopia only, limits the check to snapshots taken on
	// that host (restic's --host; for kopia the parsed list is filtered), so
	// a stale machine is not hidden by another that backs up to the same
	// repository.
	Host string `json:"host,omitempty"`
	// BackupID, pbs only, is "type/id" (type vm, ct or host), such as
	// "host/nas": only that backup group's snapshots are counted.
	BackupID string `json:"backup_id,omitempty"`
	// Job, restic only, makes diskyard run this backup on a schedule
	// (internal/job); without it diskyard only reports on it.
	Job *BackupJob `json:"job,omitempty"`
}

var (
	// The share name rule of internal/model (shareNameRe), repeated here
	// because model does not export it.
	backupNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	// A Proxmox Backup Server namespace: up to seven levels (PBS's maximum depth) separated by "/".
	namespaceRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,31}(/[A-Za-z0-9_][A-Za-z0-9._-]{0,31}){0,6}$`)
	// A host name: dot-separated labels of letters, digits and dashes, each
	// starting with a letter or digit, so it never starts with "-".
	hostRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,62}(\.[A-Za-z0-9][A-Za-z0-9-]{0,62})*$`)
	// A Proxmox Backup Server backup group: type/id, as PBS writes backup ids.
	backupIDRe = regexp.MustCompile(`^(vm|ct|host)/[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
)

// ValidateBackups checks the list and fills in defaults in place. Config.Validate
// calls it, and so must anything that builds the list in code.
func ValidateBackups(list []BackupConfig) error {
	if len(list) > maxBackups {
		return fmt.Errorf("config: at most %d backups may be listed, got %d", maxBackups, len(list))
	}
	seen := map[string]bool{}
	for i := range list {
		if err := list[i].validate(); err != nil {
			return err
		}
		key := strings.ToLower(list[i].Name)
		if seen[key] {
			return fmt.Errorf("config: backup name %q is used more than once", list[i].Name)
		}
		seen[key] = true
	}
	return nil
}

func (c *BackupConfig) validate() error {
	if !backupNameRe.MatchString(c.Name) {
		return fmt.Errorf("config: backup name %q must be 1-63 letters, digits, dot, dash or underscore, starting with a letter or digit", c.Name)
	}
	switch c.Kind {
	case BackupRestic, BackupBorg, BackupPBS, BackupKopia:
	default:
		return fmt.Errorf("config: backup %q: kind must be restic, borg, pbs or kopia, got %q", c.Name, c.Kind)
	}
	r := c.Repository
	switch {
	case r == "":
		return fmt.Errorf("config: backup %q: repository is required", c.Name)
	case len(r) > maxRepositoryLen:
		return fmt.Errorf("config: backup %q: repository is longer than %d bytes", c.Name, maxRepositoryLen)
	case hasControlChar(r):
		return fmt.Errorf("config: backup %q: repository may not contain control characters", c.Name)
	case strings.HasPrefix(r, "-"):
		return fmt.Errorf("config: backup %q: repository may not start with \"-\"", c.Name)
	case strings.TrimSpace(r) != r:
		return fmt.Errorf("config: backup %q: repository may not start or end with a space", c.Name)
	}
	if c.Kind == BackupKopia && (!filepath.IsAbs(r) || filepath.Clean(r) != r) {
		return fmt.Errorf("config: backup %q: for kind kopia, repository must be the clean absolute path of a Kopia config file (made with kopia repository connect --config-file), got %q", c.Name, r)
	}
	if c.EnvFile != "" && (!filepath.IsAbs(c.EnvFile) || filepath.Clean(c.EnvFile) != c.EnvFile) {
		return fmt.Errorf("config: backup %q: env_file must be a clean absolute path, got %q", c.Name, c.EnvFile)
	}
	if c.MaxAgeHours == 0 {
		c.MaxAgeHours = DefaultBackupMaxAgeHours
	}
	if c.MaxAgeHours < 1 || c.MaxAgeHours > maxMaxAgeHours {
		return fmt.Errorf("config: backup %q: max_age_hours must be between 1 and %d, got %d", c.Name, maxMaxAgeHours, c.MaxAgeHours)
	}
	if c.Namespace != "" {
		if c.Kind != BackupPBS {
			return fmt.Errorf("config: backup %q: namespace applies only to kind pbs", c.Name)
		}
		if !namespaceRe.MatchString(c.Namespace) {
			return fmt.Errorf("config: backup %q: namespace %q is not a valid Proxmox Backup Server namespace", c.Name, c.Namespace)
		}
	}
	if c.Host != "" {
		if c.Kind != BackupRestic && c.Kind != BackupKopia {
			return fmt.Errorf("config: backup %q: host applies only to kinds restic and kopia", c.Name)
		}
		if len(c.Host) > 253 || !hostRe.MatchString(c.Host) {
			return fmt.Errorf("config: backup %q: host %q must be a host name: letters, digits, dashes and dots, starting with a letter or digit", c.Name, c.Host)
		}
	}
	if c.BackupID != "" {
		if c.Kind != BackupPBS {
			return fmt.Errorf("config: backup %q: backup_id applies only to kind pbs", c.Name)
		}
		if !backupIDRe.MatchString(c.BackupID) {
			return fmt.Errorf("config: backup %q: backup_id %q must be type/id, with type vm, ct or host, such as host/nas", c.Name, c.BackupID)
		}
	}
	return c.validateJob()
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
