package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// A repository's storage credentials (S3 keys, a B2 application key, an
// SSH key, a PBS fingerprint, ...) are kept per repository, encrypted like
// every other secret, as one JSON object of the tool's variables. Every job
// that opens the repository (backup, verify, watch) and the restore page
// use the same ones, so they are entered once.

func repoEnvSecretName(tool, repo string) string {
	return "backup-env:" + tool + ":" + repo
}

// LoadRepoEnv returns the stored storage credentials of a repository.
func LoadRepoEnv(ctx context.Context, st *store.Store, tool, repo string) (map[string]string, error) {
	if st == nil {
		return map[string]string{}, nil
	}
	return loadRepoEnv(ctx, st, tool, repo)
}

func loadRepoEnv(ctx context.Context, st store.Secrets, tool, repo string) (map[string]string, error) {
	if repo == "" {
		return map[string]string{}, nil
	}
	b, err := st.GetSecret(ctx, repoEnvSecretName(tool, repo))
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("stored credentials of %s are unreadable: %w", domain.HideRepoLogin(repo), err)
	}
	if env == nil {
		env = map[string]string{}
	}
	return env, nil
}

// SetRepoCredentials changes a repository password and storage keys together.
func SetRepoCredentials(ctx context.Context, st *store.Store, tool, repo, password string, set map[string]string, clear []string) error {
	repo = strings.TrimSpace(repo)
	return st.WithJobWrite(ctx, func(w *store.JobWrite) error {
		if password != "" {
			if tool != "restic" {
				return invalidf("set the password of a %s repository on its job", tool)
			}
			if err := w.PutSecret(ctx, "restic:"+repo, []byte(password)); err != nil {
				return err
			}
		}
		if err := SaveRepoCredentials(ctx, w, tool, repo, set, clear); err != nil {
			return &InvalidJobError{Msg: err.Error()}
		}
		return nil
	})
}

// SaveRepoCredentials stores storage credentials for a repository: a key
// with a non-empty value is set, a key in clear is removed, and every other
// stored key is kept, so a form can leave secrets it does not show blank.
func SaveRepoCredentials(ctx context.Context, st store.Secrets, tool, repo string, set map[string]string, clear []string) error {
	if repo == "" {
		return errors.New("repository is required")
	}
	if domain.RepoBackend(tool, repo) == "" {
		return fmt.Errorf("unsupported backup tool %q", tool)
	}
	typed := map[string]string{}
	for k, v := range set {
		if v != "" {
			typed[k] = v
		}
	}
	if err := domain.ValidateRepoCredentials(tool, repo, typed); err != nil {
		return err
	}
	for _, k := range clear {
		if err := domain.ValidateRepoCredentials(tool, repo, map[string]string{k: ""}); err != nil {
			return err
		}
	}
	if len(typed) == 0 && len(clear) == 0 {
		return nil
	}
	env, err := loadRepoEnv(ctx, st, tool, repo)
	if err != nil {
		return err
	}
	for _, k := range clear {
		delete(env, k)
	}
	for k, v := range typed {
		env[k] = v
	}
	if len(env) == 0 {
		return st.DeleteSecret(ctx, repoEnvSecretName(tool, repo))
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return st.PutSecret(ctx, repoEnvSecretName(tool, repo), b)
}

// RepoCredentialStatus describes the credentials a repository takes and
// which are stored; it never returns a secret value.
func RepoCredentialStatus(ctx context.Context, st *store.Store, tool, repo string) ([]domain.CredentialStatus, error) {
	env, err := LoadRepoEnv(ctx, st, tool, repo)
	if err != nil {
		return nil, err
	}
	fields := domain.RepoCredentialFields(tool, repo)
	out := make([]domain.CredentialStatus, 0, len(fields))
	for _, f := range fields {
		cs := domain.CredentialStatus{CredentialField: f, Set: env[f.Key] != ""}
		if !f.Secret {
			cs.Value = env[f.Key]
		}
		out = append(out, cs)
	}
	return out, nil
}

// RepoCredentials is what the agent needs to open repo: the password, the
// stored storage credentials, and, with an SSH key, the host keys Diskyard
// has pinned (so an unknown host is refused rather than trusted).
func RepoCredentials(ctx context.Context, st *store.Store, tool, repo, password string) domain.RepoCredentials {
	creds := domain.RepoCredentials{Password: password}
	env, err := LoadRepoEnv(ctx, st, tool, repo)
	if err != nil || len(env) == 0 {
		return creds
	}
	// Only what this backend takes: a repository whose address changed
	// backend must not hand its old keys to the new one.
	allowed := map[string]bool{}
	for _, f := range domain.RepoCredentialFields(tool, repo) {
		allowed[f.Key] = true
	}
	creds.Env = map[string]string{}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if allowed[k] && env[k] != "" {
			creds.Env[k] = env[k]
		}
	}
	if creds.Env[domain.SSHKeyCredential] != "" {
		if p, err := ResolveKnownHostsPath(); err == nil {
			if b, err := os.ReadFile(p); err == nil {
				creds.Env[domain.SSHKnownHostsCredential] = string(b)
			}
		}
	}
	return creds
}

// credentialSecrets lists the values a log must never show.
func credentialSecrets(creds domain.RepoCredentials, tool, repo string) []string {
	out := []string{}
	if creds.Password != "" {
		out = append(out, creds.Password)
	}
	for _, f := range domain.RepoCredentialFields(tool, repo) {
		if v := creds.Env[f.Key]; f.Secret && v != "" {
			out = append(out, v)
		}
	}
	return out
}
