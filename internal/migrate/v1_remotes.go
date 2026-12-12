package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// CloudRemoteMigration is one rclone remote a V1 job used and what the
// migration does with it.
type CloudRemoteMigration struct {
	Name   string `json:"name"`
	Type   string `json:"type,omitempty"`
	Source string `json:"source"`
	// Status is "import" (copied into V2's rclone config on apply) or
	// "missing" (no definition found; the jobs using it will fail).
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// plannedCloud is what the migration writes outside the database: the
// rclone remotes V1 jobs use and the storage credentials of V1 backups.
type plannedCloud struct {
	target string // V2's rclone config
	// sections are remotes V1 defined in env files (page remotes and
	// RCLONE_CONFIG_* variables of config mirrors).
	sections []driver.RcloneRemoteSection
	// imports are remotes copied from V1's rclone config file.
	importFrom string
	imports    []string
	repoEnv    []plannedRepoEnv
}

type plannedRepoEnv struct {
	tool, repo string
	env        map[string]string
}

func (p *plannedCloud) writesRclone() bool {
	return p != nil && (len(p.sections) > 0 || len(p.imports) > 0)
}

// v1PageRemote is a B2 or S3 remote V1 set on its page: the settings
// shown there, and an env file with RCLONE_CONFIG_<NAME>_* variables.
type v1PageRemote struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	EnvFile  string `json:"env_file"`
}

// rcloneEnvSection reads the RCLONE_CONFIG_<NAME>_<KEY> variables of one
// remote out of an env file, as rclone itself would.
func rcloneEnvSection(name string, vars map[string]string) (driver.RcloneRemoteSection, bool) {
	prefix := "RCLONE_CONFIG_" + strings.ToUpper(name) + "_"
	sec := driver.RcloneRemoteSection{Name: name, Vals: map[string]string{}}
	var keys []string
	for k := range vars {
		if strings.HasPrefix(k, prefix) && vars[k] != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		key := strings.ToLower(strings.TrimPrefix(k, prefix))
		sec.Keys = append(sec.Keys, key)
		sec.Vals[key] = vars[k]
	}
	if sec.Vals["type"] == "" {
		return sec, false
	}
	// type first, as rclone writes it.
	sort.SliceStable(sec.Keys, func(i, j int) bool { return sec.Keys[i] == "type" && sec.Keys[j] != "type" })
	return sec, true
}

// migrateCloudRemotes finds every rclone remote V1 jobs use (mirror
// destinations and rclone: restic repositories) and plans to bring its
// definition into V2's rclone config: from V1's page remotes, from a
// mirror's env file, or from V1's rclone config file (root's, or
// rclone_config). Remotes made with `rclone config`, such as Google Drive
// or OneDrive with their OAuth token, come across unchanged.
func migrateCloudRemotes(rep *MigrationReport, plan *migrationPlan, opts Options, cfg v1Config, settings v1SettingsDoc) {
	if plan.cloud == nil {
		plan.cloud = &plannedCloud{}
	}
	pc := plan.cloud // may already hold backup credentials
	pc.target = opts.RcloneTarget
	if pc.target == "" {
		pc.target = driver.RcloneConfigPath
	}
	rep.CloudRemotes = []CloudRemoteMigration{}

	used := map[string]bool{}
	mirrorEnv := map[string]string{} // remote -> env file of a mirror using it
	for _, list := range [][]v1MirrorConfig{cfg.Mirrors, settings.Mirrors} {
		for _, m := range list {
			if name, _, ok := strings.Cut(m.Destination, ":"); ok && name != "" {
				used[name] = true
				if m.EnvFile != "" && mirrorEnv[name] == "" {
					mirrorEnv[name] = m.EnvFile
				}
			}
		}
	}
	for _, list := range [][]v1BackupConfig{cfg.Backups, settings.Backups} {
		for _, b := range list {
			if rest, ok := strings.CutPrefix(b.Repository, "rclone:"); ok {
				if name, _, ok := strings.Cut(rest, ":"); ok && name != "" {
					used[name] = true
				}
			}
		}
	}
	if len(used) == 0 && len(settings.MirrorRemotes) == 0 {
		return
	}

	defined := map[string]bool{}
	add := func(sec driver.RcloneRemoteSection, source string) {
		if defined[sec.Name] || !domain.RemoteNameRe.MatchString(sec.Name) {
			return
		}
		defined[sec.Name] = true
		pc.sections = append(pc.sections, sec)
		rep.CloudRemotes = append(rep.CloudRemotes, CloudRemoteMigration{Name: sec.Name, Type: sec.Vals["type"], Source: source, Status: "import"})
	}

	// 1. V1 page remotes (B2 and S3).
	for _, raw := range settings.MirrorRemotes {
		var pr v1PageRemote
		if json.Unmarshal(raw, &pr) != nil || pr.Name == "" {
			continue
		}
		vars, err := parseEnvFile(pr.EnvFile)
		if err != nil {
			rep.CloudRemotes = append(rep.CloudRemotes, CloudRemoteMigration{Name: pr.Name, Type: pr.Kind, Source: pr.EnvFile, Status: "missing", Reason: err.Error()})
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Cloud storage %q: its keys could not be read from %s; add it again in V2 Protection -> Cloud Remotes.", pr.Name, pr.EnvFile))
			continue
		}
		sec, ok := rcloneEnvSection(pr.Name, vars)
		if !ok {
			// Older V1 kept only the keys in the file; the rest is on the page.
			sec = driver.RcloneRemoteSection{Name: pr.Name, Vals: map[string]string{"type": pr.Kind}, Keys: []string{"type"}}
			for k, v := range map[string]string{"provider": pr.Provider, "endpoint": pr.Endpoint, "region": pr.Region} {
				if v != "" && pr.Kind == "s3" {
					sec.Keys = append(sec.Keys, k)
					sec.Vals[k] = v
				}
			}
		}
		if sec.Vals["type"] == "s3" && sec.Vals["env_auth"] == "" {
			sec.Keys = append(sec.Keys, "env_auth")
			sec.Vals["env_auth"] = "false"
		}
		add(sec, pr.EnvFile)
		recordSecretCopy(rep, "cloud-remote:"+pr.Name, "cloud", pr.EnvFile, "storage keys will be written to V2's rclone config")
	}

	// 2. RCLONE_CONFIG_* variables in a config mirror's env file.
	names := make([]string, 0, len(used))
	for n := range used {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if defined[n] || mirrorEnv[n] == "" {
			continue
		}
		if vars, err := parseEnvFile(mirrorEnv[n]); err == nil {
			if sec, ok := rcloneEnvSection(n, vars); ok {
				add(sec, mirrorEnv[n])
			}
		}
	}

	// 3. V1's rclone config file.
	src := opts.RcloneSource
	if src == "" {
		src = cfg.RcloneConfig
	}
	if src == "" {
		for _, p := range driver.RootRcloneConfigPaths {
			if fileExists(p) {
				src = p
				break
			}
		}
	}
	var inFile map[string]string
	if src != "" {
		var err error
		if inFile, err = driver.RcloneRemoteNames(src); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("V1 rclone config %s could not be read (%v); its remotes are not migrated.", src, err))
			inFile = nil
		}
	}
	for _, n := range names {
		if defined[n] {
			continue
		}
		if t, ok := inFile[n]; ok {
			defined[n] = true
			pc.importFrom = src
			pc.imports = append(pc.imports, n)
			rep.CloudRemotes = append(rep.CloudRemotes, CloudRemoteMigration{Name: n, Type: t, Source: src, Status: "import"})
			continue
		}
		rep.CloudRemotes = append(rep.CloudRemotes, CloudRemoteMigration{Name: n, Source: src, Status: "missing", Reason: "no definition found"})
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("rclone remote %q is used by a V1 job but is defined nowhere Diskyard can read; add it in V2 Protection -> Cloud Remotes (or with rclone config, then Import).", n))
	}
}

// migrateBackupCredentials plans the storage credentials a V1 backup's
// env file holds (S3 or B2 keys, a PBS fingerprint, ...) for V2's
// per-repository credentials, which every job and the restore page use.
// Anything V2 does not take is reported.
func migrateBackupCredentials(rep *MigrationReport, plan *migrationPlan, b v1BackupConfig, passwordKey string) {
	if b.EnvFile == "" || b.Repository == "" {
		return
	}
	vars, err := parseEnvFile(b.EnvFile)
	if err != nil {
		return // the password read already reported it
	}
	env := map[string]string{}
	allowed := map[string]bool{}
	for _, f := range domain.RepoCredentialFields(b.Kind, b.Repository) {
		allowed[f.Key] = true
	}
	var dropped []string
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := vars[k]
		switch {
		case k == passwordKey || k == passwordKey+"_FILE" || k == "RESTIC_REPOSITORY" || v == "":
		case allowed[k]:
			env[k] = v
		case k == "GOOGLE_APPLICATION_CREDENTIALS" && allowed[domain.GCSKeyCredential]:
			if data, err := os.ReadFile(v); err == nil {
				env[domain.GCSKeyCredential] = string(data)
			} else {
				dropped = append(dropped, k+" (unreadable "+v+")")
			}
		case k == "BORG_RSH" && allowed[domain.SSHKeyCredential]:
			if key := sshKeyFromCommand(v); key != "" {
				env[domain.SSHKeyCredential] = key
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: V2 uses the SSH key from BORG_RSH with Diskyard's own trusted host keys; scan and trust the Borg server's host key in V2 before the first check.", b.Name))
			} else {
				dropped = append(dropped, k)
			}
		default:
			dropped = append(dropped, k)
		}
	}
	if err := domain.ValidateRepoCredentials(b.Kind, b.Repository, env); err != nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: storage credentials in %s are not valid for V2 (%v); enter them again in V2.", b.Name, b.EnvFile, err))
		return
	}
	if len(dropped) > 0 {
		rep.CompatNotes = append(rep.CompatNotes, fmt.Sprintf("Backup %q env_file also defines %s, which V2 does not pass to %s.", b.Name, strings.Join(dropped, ", "), b.Kind))
	}
	if len(env) == 0 {
		return
	}
	plan.repoEnvAdd(b.Kind, b.Repository, env)
	recordSecretCopy(rep, "backup:"+b.Name+":storage", "backup", b.EnvFile, "storage credentials will be encrypted into V2 SQLite secrets for "+redactURL(b.Repository))
}

func (p *migrationPlan) repoEnvAdd(tool, repo string, env map[string]string) {
	if p.cloud == nil {
		p.cloud = &plannedCloud{}
	}
	for i, e := range p.cloud.repoEnv {
		if e.tool == tool && e.repo == repo {
			for k, v := range env {
				p.cloud.repoEnv[i].env[k] = v
			}
			return
		}
	}
	p.cloud.repoEnv = append(p.cloud.repoEnv, plannedRepoEnv{tool: tool, repo: repo, env: env})
}

// sshKeyFromCommand reads the key file an ssh command line names with -i.
func sshKeyFromCommand(cmd string) string {
	f := strings.Fields(cmd)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == "-i" {
			if b, err := os.ReadFile(f[i+1]); err == nil {
				return string(b)
			}
		}
	}
	return ""
}

// applyCloud writes the planned rclone remotes and backup credentials.
func applyCloud(ctx context.Context, st *store.Store, pc *plannedCloud, res *ApplyResult) error {
	if pc == nil {
		return nil
	}
	for _, e := range pc.repoEnv {
		if err := jobs.SaveRepoCredentials(ctx, st, e.tool, e.repo, e.env, nil); err != nil {
			return fmt.Errorf("store credentials of %s: %w", redactURL(e.repo), err)
		}
		res.SecretsCopied++
	}
	if len(pc.sections) > 0 {
		added, err := driver.AddRcloneRemotes(pc.target, pc.sections)
		if err != nil {
			return fmt.Errorf("write %s: %w", pc.target, err)
		}
		res.CloudRemotesAdded += len(added)
	}
	if len(pc.imports) > 0 {
		have, err := driver.RcloneRemoteNames(pc.target)
		if err != nil {
			return fmt.Errorf("read %s: %w", pc.target, err)
		}
		var todo []string
		for _, n := range pc.imports {
			if _, ok := have[n]; !ok {
				todo = append(todo, n)
			}
		}
		if len(todo) > 0 {
			added, err := driver.ImportRcloneRemotes(pc.importFrom, pc.target, todo)
			if err != nil {
				return fmt.Errorf("copy rclone remotes from %s: %w", pc.importFrom, err)
			}
			res.CloudRemotesAdded += len(added)
		}
	}
	return nil
}
