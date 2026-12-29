package driver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"diskyard/internal/domain"
)

// toolSession is the environment, extra arguments and private files one
// backup tool process gets for one repository. Nothing in it outlives the
// call: close removes the key files.
type toolSession struct {
	env     []string
	args    []string // global flags placed before the tool's subcommand
	secrets []string
	repo    string
	dir     string
}

func (t *toolSession) close() {
	if t != nil && t.dir != "" {
		_ = os.RemoveAll(t.dir)
	}
}

// mask hides every credential value, and any user:pass@ in a URL, in text
// the tool printed.
func (t *toolSession) mask(text string) string {
	if t == nil {
		return domain.RedactURLUserinfo(text)
	}
	for _, s := range t.secrets {
		if len(s) >= 4 {
			text = strings.ReplaceAll(text, s, "[REDACTED]")
		}
	}
	return domain.HideRepoLoginIn(text, t.repo)
}

// toolAccess is how one backup tool takes its password, its repository
// and an SSH command.
type toolAccess struct {
	passwordVar string
	repoEnv     func(repo string) []string
	// ssh hands the tool the ssh command line; nil for a tool that takes
	// no SSH key.
	ssh func(s *toolSession, repo string, ssh []string) error
}

var toolAccesses = map[string]toolAccess{
	"restic": resticAccess,
	"borg": {passwordVar: "BORG_PASSPHRASE", ssh: func(s *toolSession, _ string, ssh []string) error {
		s.env = append(s.env, "BORG_RSH="+strings.Join(ssh, " "))
		return nil
	}},
	"kopia": {passwordVar: "KOPIA_PASSWORD"},
	"pbs":   {passwordVar: "PBS_PASSWORD"},
}

// newToolSession builds what tool needs to open repo with creds. Only the
// credentials domain.RepoCredentialFields allows for the repository's
// backend are accepted; the password goes in the tool's own variable.
func newToolSession(tool, repo string, creds domain.RepoCredentials) (*toolSession, error) {
	if err := domain.ValidateRepoCredentials(tool, repo, creds.Env); err != nil {
		return nil, err
	}
	access := toolAccesses[tool]
	s := &toolSession{env: backupToolBaseEnv(), repo: repo}
	if creds.Password != "" {
		s.secrets = append(s.secrets, creds.Password)
		if access.passwordVar != "" {
			s.env = append(s.env, access.passwordVar+"="+creds.Password)
		}
	}
	if access.repoEnv != nil {
		s.env = append(s.env, access.repoEnv(repo)...)
	}
	keys := make([]string, 0, len(creds.Env))
	for k := range creds.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fields := map[string]domain.CredentialField{}
	for _, f := range domain.RepoCredentialFields(tool, repo) {
		fields[f.Key] = f
	}
	for _, k := range keys {
		v := creds.Env[k]
		if v == "" {
			continue
		}
		if fields[k].Secret {
			s.secrets = append(s.secrets, v)
		}
		switch k {
		case domain.SSHKeyCredential, domain.SSHKnownHostsCredential:
			// Handled below, together.
		case domain.GCSKeyCredential:
			p, err := s.writeFile("gcs-key.json", v)
			if err != nil {
				s.close()
				return nil, err
			}
			s.env = append(s.env, "GOOGLE_APPLICATION_CREDENTIALS="+p)
		default:
			s.env = append(s.env, k+"="+v)
		}
	}
	if key := creds.Env[domain.SSHKeyCredential]; key != "" {
		if err := s.addSSH(access, repo, key, creds.Env[domain.SSHKnownHostsCredential]); err != nil {
			s.close()
			return nil, err
		}
	}
	return s, nil
}

func (s *toolSession) writeFile(name, content string) (string, error) {
	if s.dir == "" {
		dir, err := os.MkdirTemp("", "diskyard-cred-")
		if err != nil {
			return "", fmt.Errorf("create credential dir: %w", err)
		}
		s.dir = dir
	}
	p := filepath.Join(s.dir, name)
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		return "", fmt.Errorf("write credential file: %w", err)
	}
	return p, nil
}

// addSSH makes the tool's ssh use key and only Diskyard's pinned host keys:
// an unknown or changed host key fails the run instead of being accepted.
func (s *toolSession) addSSH(access toolAccess, repo, key, knownHosts string) error {
	keyPath, err := s.writeFile("id", strings.ReplaceAll(key, "\r\n", "\n"))
	if err != nil {
		return err
	}
	khPath, err := s.writeFile("known_hosts", knownHosts)
	if err != nil {
		return err
	}
	if access.ssh == nil {
		return errors.New("an SSH key is only used by sftp restic and Borg repositories")
	}
	return access.ssh(s, repo, []string{"ssh", "-i", keyPath, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + khPath, "-o", "GlobalKnownHostsFile=/dev/null"})
}

// maskingWriter hides credentials in tool output on its way to a log.
// Output arrives in chunks, so a value split across two writes could slip
// through; restic and rclone never print credentials, so this is a last
// line of defence, not the only one.
type maskingWriter struct {
	w    interface{ Write([]byte) (int, error) }
	mask func(string) string
}

func (m *maskingWriter) Write(p []byte) (int, error) {
	if _, err := m.w.Write([]byte(m.mask(string(p)))); err != nil {
		return 0, err
	}
	return len(p), nil
}
