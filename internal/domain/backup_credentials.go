package domain

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// RepoCredentials is everything a backup tool needs to open a repository
// besides its address: the repository password and the storage credentials
// of its backend (S3 keys, a B2 application key, an SSH key, ...).
//
// Env keys are the tool's own environment variables, limited to
// RepoCredentialFields for the repository's backend. The privileged agent
// gives them only to the child process it starts for that repository, and
// rejects any other key, so a variable that names a program or a library
// (RESTIC_PASSWORD_COMMAND, BORG_RSH, LD_PRELOAD, ...) can never be set.
// Two keys are not variables but file contents the agent writes to a
// private temporary file: SSHKeyCredential and GCSKeyCredential.
type RepoCredentials struct {
	Password string            `json:"password,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
}

const (
	// SSHKeyCredential is a private key (OpenSSH or PEM) used for an SFTP
	// restic repository or a Borg repository over SSH.
	SSHKeyCredential = "DISKYARD_SSH_KEY"
	// SSHKnownHostsCredential carries Diskyard's pinned host keys (the
	// known_hosts lines the web process trusted) next to an SSH key. It is
	// filled in at run time, never typed by a person.
	SSHKnownHostsCredential = "DISKYARD_SSH_KNOWN_HOSTS"
	// GCSKeyCredential is a Google Cloud service account JSON key; the agent
	// writes it to a file and points GOOGLE_APPLICATION_CREDENTIALS at it.
	GCSKeyCredential = "GOOGLE_APPLICATION_CREDENTIALS_JSON"
)

// CredentialField describes one storage credential a repository backend
// takes. Secret fields are never returned by the API, only whether they
// are set.
type CredentialField struct {
	Key       string `json:"key"`
	Label     string `json:"label"`
	Secret    bool   `json:"secret"`
	Required  bool   `json:"required,omitempty"`
	Multiline bool   `json:"multiline,omitempty"`
	Help      string `json:"help,omitempty"`
}

// CredentialStatus is a CredentialField with whether it is stored. Value is
// set only for fields that are not secret.
type CredentialStatus struct {
	CredentialField
	Set   bool   `json:"set"`
	Value string `json:"value,omitempty"`
}

var (
	resticBackendRe = regexp.MustCompile(`^(s3|b2|azure|gs|swift|rest|sftp|rclone):`)
	borgSSHRe       = regexp.MustCompile(`^([^@/:\s]+@)?(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9][A-Za-z0-9.-]*):`)
	pbsFingerprint  = regexp.MustCompile(`^([0-9A-Fa-f]{2}:){31}[0-9A-Fa-f]{2}$`)

	// PBSNamespaceRe is a Proxmox Backup Server namespace: up to 7 levels
	// of names separated by '/'.
	PBSNamespaceRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,31}(/[A-Za-z0-9_][A-Za-z0-9._-]{0,31}){0,6}$`)
	// WatchHostRe is a host name a restic or Kopia snapshot was made on.
	WatchHostRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)
	// PBSBackupIDRe is a backup group: type/id, such as host/nas or vm/101.
	PBSBackupIDRe = regexp.MustCompile(`^(host|vm|ct)/[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
)

var sshKeyField = CredentialField{
	Key: SSHKeyCredential, Label: "SSH private key", Secret: true, Multiline: true,
	Help: "Leave empty to use root's own SSH setup. With a key, the server's host key must be trusted first (Scan host key).",
}

var repoCredentialFields = map[string][]CredentialField{
	"restic:s3": {
		{Key: "AWS_ACCESS_KEY_ID", Label: "Access key ID", Secret: true, Required: true},
		{Key: "AWS_SECRET_ACCESS_KEY", Label: "Secret access key", Secret: true, Required: true},
		{Key: "AWS_DEFAULT_REGION", Label: "Region", Help: "For example us-east-1. Leave empty for the provider's default."},
	},
	"restic:b2": {
		{Key: "B2_ACCOUNT_ID", Label: "Application key ID (keyID)", Secret: true, Required: true},
		{Key: "B2_ACCOUNT_KEY", Label: "Application key", Secret: true, Required: true},
	},
	"restic:azure": {
		{Key: "AZURE_ACCOUNT_NAME", Label: "Storage account name", Required: true},
		{Key: "AZURE_ACCOUNT_KEY", Label: "Account key", Secret: true, Help: "Give the account key or a SAS token."},
		{Key: "AZURE_ACCOUNT_SAS", Label: "SAS token", Secret: true},
		{Key: "AZURE_ENDPOINT_SUFFIX", Label: "Endpoint suffix", Help: "Only for national clouds, such as core.chinacloudapi.cn."},
	},
	"restic:gs": {
		{Key: "GOOGLE_PROJECT_ID", Label: "Project ID", Required: true},
		{Key: GCSKeyCredential, Label: "Service account key (JSON)", Secret: true, Multiline: true, Help: "Give the JSON key or an access token."},
		{Key: "GOOGLE_ACCESS_TOKEN", Label: "Access token", Secret: true},
	},
	"restic:swift": {
		{Key: "OS_AUTH_URL", Label: "Auth URL", Required: true},
		{Key: "OS_REGION_NAME", Label: "Region"},
		{Key: "OS_USERNAME", Label: "User name"},
		{Key: "OS_PASSWORD", Label: "Password", Secret: true},
		{Key: "OS_PROJECT_NAME", Label: "Project name"},
		{Key: "OS_USER_DOMAIN_NAME", Label: "User domain"},
		{Key: "OS_PROJECT_DOMAIN_NAME", Label: "Project domain"},
		{Key: "OS_APPLICATION_CREDENTIAL_ID", Label: "Application credential ID", Secret: true},
		{Key: "OS_APPLICATION_CREDENTIAL_SECRET", Label: "Application credential secret", Secret: true},
		{Key: "OS_STORAGE_URL", Label: "Storage URL"},
		{Key: "OS_AUTH_TOKEN", Label: "Auth token", Secret: true},
	},
	"restic:rest": {
		{Key: "RESTIC_REST_USERNAME", Label: "REST server user", Secret: true},
		{Key: "RESTIC_REST_PASSWORD", Label: "REST server password", Secret: true},
	},
	"restic:sftp": {sshKeyField},
	"borg:ssh":    {sshKeyField},
	"pbs:pbs": {
		{Key: "PBS_FINGERPRINT", Label: "Server certificate fingerprint",
			Help: "Needed while the server uses its own self-signed certificate: on the Proxmox Backup Server dashboard, press Show Fingerprint (32 pairs of hex digits separated by ':')."},
	},
}

// RepoBackend names the storage backend of a repository: "s3", "b2",
// "sftp", "rclone", "local", ... for restic; "ssh" or "local" for Borg;
// "pbs" and "kopia" for those tools.
func RepoBackend(tool, repo string) string {
	repo = strings.TrimSpace(repo)
	switch tool {
	case "restic":
		if m := resticBackendRe.FindStringSubmatch(repo); m != nil {
			return m[1]
		}
		return "local"
	case "borg":
		if strings.HasPrefix(repo, "ssh://") || (!strings.HasPrefix(repo, "/") && borgSSHRe.MatchString(repo)) {
			return "ssh"
		}
		return "local"
	case "pbs", "kopia":
		return tool
	}
	return ""
}

// RepoCredentialFields lists the storage credentials a repository takes;
// nil when it takes none (a local restic repository, rclone remotes, Kopia).
func RepoCredentialFields(tool, repo string) []CredentialField {
	return repoCredentialFields[tool+":"+RepoBackend(tool, repo)]
}

// ValidateRepoCredentials checks that env holds only the credentials the
// repository's backend takes, with values that cannot smuggle extra lines
// into an environment or a file name. The web server checks it on save and
// the agent again before it starts the tool.
func ValidateRepoCredentials(tool, repo string, env map[string]string) error {
	if len(env) == 0 {
		return nil
	}
	allowed := map[string]CredentialField{}
	for _, f := range RepoCredentialFields(tool, repo) {
		allowed[f.Key] = f
	}
	if _, ok := allowed[SSHKeyCredential]; ok {
		allowed[SSHKnownHostsCredential] = CredentialField{Key: SSHKnownHostsCredential, Multiline: true}
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := env[k]
		f, ok := allowed[k]
		if !ok {
			return fmt.Errorf("%s repository %s does not take credential %q", tool, RepoBackend(tool, repo), k)
		}
		if len(v) > 64<<10 {
			return fmt.Errorf("credential %s is too long", k)
		}
		if strings.ContainsRune(v, 0) || (!f.Multiline && strings.ContainsAny(v, "\r\n")) {
			return fmt.Errorf("credential %s contains control characters", k)
		}
		if k == "PBS_FINGERPRINT" && v != "" && !pbsFingerprint.MatchString(v) {
			return errors.New("PBS fingerprint must be 32 pairs of hex digits separated by ':'")
		}
	}
	return nil
}

// MissingRequiredCredentials names the required credentials of a backend
// that env does not hold.
func MissingRequiredCredentials(tool, repo string, env map[string]string) []string {
	var missing []string
	for _, f := range RepoCredentialFields(tool, repo) {
		if f.Required && env[f.Key] == "" {
			missing = append(missing, f.Label)
		}
	}
	return missing
}
