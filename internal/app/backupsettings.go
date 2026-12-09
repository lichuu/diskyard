package app

// Backups set on the page: watched backups (diskyard only reads them) and
// backup jobs (diskyard runs them). They are kept in settings.json's
// "backups" section in the config's own shape (system.BackupConfig), so
// they are checked by the config's own validation (system.ValidateBackups)
// and read, scheduled and run by the same code as the config's.
//
// The config file and the page are merged by name: a backup in config.json
// is in force as it stands and cannot be changed, deleted or shadowed from
// the page; every other name comes from settings.json. See DESIGN.md,
// "Backups and snapshot schedules set on the page".
//
// What the page may not set, because it would let whoever holds an admin
// session or key run commands or read files as root: before and after
// hooks, an exclude file, LVM and pull sources, a folder outside the share
// roots, and a repository that makes a tool start another program (restic's
// rclone:, a borg or sftp host that is not a plain host name). Those are
// written in the config file.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"diskyard/internal/backup"
	"diskyard/internal/heartbeat"
	"diskyard/internal/job"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

const sectionBackups = "backups"

var backupSettings = settingsKind{
	demo:  "This demo runs nothing and keeps no passwords, so backups cannot be set up here.",
	event: EventBackups,
}

func errBackupInConfig(name string) error {
	return invalid("Backup %s is set in the config file, so it cannot be changed here. To set it here instead, remove it from the \"backups\" list in the config, restart diskyard, then add it on this page.", name)
}

// --- what is in force ---

// backupsInForce is every backup in force: the config's, in config order,
// then the page's whose name (ignoring case) the config does not use.
type backupsInForce struct {
	list []system.BackupConfig
	// page holds the lower-case names that come from the page.
	page map[string]bool
	// shadowed are the page's backups not in force because the config has
	// one of the same name (it was added to the config later).
	shadowed []system.BackupConfig
}

// pageBackupsIn reads the page's "backups" section, checked as the config's
// list would be.
func (a *App) pageBackupsIn(d settingsDoc) ([]system.BackupConfig, error) {
	var list []system.BackupConfig
	ok, err := a.section(d, sectionBackups, &list)
	if err != nil || !ok {
		return nil, err
	}
	if err := system.ValidateBackups(list); err != nil {
		return nil, a.settingsError("is damaged", fmt.Errorf("%s: %w", a.SettingsPath(), err))
	}
	return list, nil
}

func (a *App) mergeBackups(page []system.BackupConfig) backupsInForce {
	f := backupsInForce{list: append([]system.BackupConfig(nil), a.Sys.Cfg.Backups...), page: map[string]bool{}}
	inConfig := map[string]bool{}
	for _, b := range a.Sys.Cfg.Backups {
		inConfig[strings.ToLower(b.Name)] = true
	}
	for _, b := range page {
		if inConfig[strings.ToLower(b.Name)] {
			f.shadowed = append(f.shadowed, b)
			continue
		}
		f.list = append(f.list, b)
		f.page[strings.ToLower(b.Name)] = true
	}
	return f
}

// backups returns the backups in force. It is read from settings.json at
// every call, so a change made on the page is seen by the scheduler, the
// status check, the alerts and the command line without a restart. With a
// damaged settings.json the config's backups are still returned, with the
// error.
func (a *App) backups() (backupsInForce, error) {
	d, err := a.loadSettings()
	if err != nil {
		return a.mergeBackups(nil), err
	}
	page, err := a.pageBackupsIn(d)
	if err != nil {
		return a.mergeBackups(nil), err
	}
	return a.mergeBackups(page), nil
}

// backupList is the list in force, without the error: for the places that
// cannot report one (the session's features). The status check and the
// scheduler report it.
func (a *App) backupList() []system.BackupConfig {
	f, _ := a.backups()
	return f.list
}

// HasBackups reports whether any backup is in force.
func (a *App) HasBackups() bool { return len(a.backupList()) > 0 }

// source says where a backup in force is set: SourcePage or SourceConfig.
func (f backupsInForce) source(name string) string {
	if f.page[strings.ToLower(name)] {
		return SourcePage
	}
	return SourceConfig
}

// hostVisible turns a path this process opens into the path as the host
// sees it, which is what settings.json stores (as the config would), so
// HostPath finds it again on the fake host.
func (a *App) hostVisible(p string) string {
	if a.Sys.Root != "" && strings.HasPrefix(p, a.Sys.Root+"/") {
		return strings.TrimPrefix(p, a.Sys.Root)
	}
	return p
}

// --- the page's secrets for a backup ---

// A backup's secrets are environment variables of its tool, kept in one env
// file diskyard writes under secrets/ (backups-<16 hex>), read by the same
// parser as an env file a person writes (backup.ReadEnvFile). The page only
// ever sets the variables below, by a name of its own: never a variable
// that names a program, a library or a file (RESTIC_PASSWORD_COMMAND,
// BORG_RSH, BORG_PASSCOMMAND, RCLONE_*, LD_*, ...).
type backupSecret struct {
	env   string
	label string
	// heartbeat secrets do not belong to the repository, so they are kept
	// when the repository changes.
	heartbeat bool
}

var backupSecretTable = map[string]backupSecret{
	"password":           {env: "", label: "repository password"},
	"awsAccessKeyId":     {env: "AWS_ACCESS_KEY_ID", label: "access key ID"},
	"awsSecretAccessKey": {env: "AWS_SECRET_ACCESS_KEY", label: "secret access key"},
	"b2AccountId":        {env: "B2_ACCOUNT_ID", label: "B2 key ID"},
	"b2AccountKey":       {env: "B2_ACCOUNT_KEY", label: "B2 application key"},
	"azureAccountName":   {env: "AZURE_ACCOUNT_NAME", label: "Azure account name"},
	"azureAccountKey":    {env: "AZURE_ACCOUNT_KEY", label: "Azure account key"},
	"restUser":           {env: "RESTIC_REST_USERNAME", label: "REST server user"},
	"restPassword":       {env: "RESTIC_REST_PASSWORD", label: "REST server password"},
	"pbsFingerprint":     {env: "PBS_FINGERPRINT", label: "server fingerprint"},
	"heartbeatUrl":       {env: "DISKYARD_HEARTBEAT_URL", label: "heartbeat URL", heartbeat: true},
	"heartbeatToken":     {env: "DISKYARD_HEARTBEAT_TOKEN", label: "heartbeat token", heartbeat: true},
	"heartbeatVerifyUrl": {env: "DISKYARD_HEARTBEAT_VERIFY_URL", label: "test heartbeat URL", heartbeat: true},
}

// passwordEnv is each kind's password variable.
var passwordEnv = map[string]string{
	system.BackupRestic: "RESTIC_PASSWORD",
	system.BackupBorg:   "BORG_PASSPHRASE",
	system.BackupPBS:    "PBS_PASSWORD",
	system.BackupKopia:  "KOPIA_PASSWORD",
}

// secretsFor lists the page's secrets a backup takes, by the page's name,
// with the variable each is kept in.
func secretsFor(kind, repository string, j *system.BackupJob, hbKind string) map[string]backupSecret {
	out := map[string]backupSecret{}
	add := func(names ...string) {
		for _, n := range names {
			out[n] = backupSecretTable[n]
		}
	}
	pw := backupSecretTable["password"]
	pw.env = passwordEnv[kind]
	out["password"] = pw
	switch kind {
	case system.BackupRestic:
		switch {
		case strings.HasPrefix(repository, "s3:"):
			add("awsAccessKeyId", "awsSecretAccessKey")
		case strings.HasPrefix(repository, "b2:"):
			add("b2AccountId", "b2AccountKey")
		case strings.HasPrefix(repository, "azure:"):
			add("azureAccountName", "azureAccountKey")
		case strings.HasPrefix(repository, "rest:"):
			add("restUser", "restPassword")
		}
	case system.BackupPBS:
		add("pbsFingerprint")
	}
	if j != nil && hbKind != "" {
		add("heartbeatUrl")
		if hbKind == system.HeartbeatGatus {
			add("heartbeatToken")
		} else {
			add("heartbeatVerifyUrl")
		}
	}
	return out
}

// envFileLine writes one variable so backup.ReadEnvFile reads it back
// exactly: in single quotes, or, for a value holding one, in double quotes
// with \ " $ and ` escaped.
func envFileLine(name, value string) string {
	if !strings.Contains(value, "'") {
		return name + "='" + value + "'\n"
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`")
	return name + `="` + r.Replace(value) + "\"\n"
}

// readBackupVars reads the variables of a backup's env file, when it is one
// diskyard wrote; nil for none.
func (a *App) readBackupVars(b *system.BackupConfig) (map[string]string, error) {
	if b == nil || b.EnvFile == "" {
		return nil, nil
	}
	path := a.Sys.HostPath(b.EnvFile)
	if !a.ownSecret(path) {
		return nil, nil
	}
	vars, err := backup.ReadEnvFile(path)
	if err != nil {
		return nil, a.settingsError("secret for backup "+b.Name+" could not be read", err)
	}
	out := map[string]string{}
	for _, v := range vars {
		out[v.Name] = v.Value
	}
	return out, nil
}

// --- the page's shape ---

// BackupInput is a backup as the page sends it. Secrets holds what was
// typed, by the page's name (password, awsAccessKeyId, heartbeatUrl, ...):
// a secret not listed keeps what is stored, while the repository stays the
// same; one listed empty is removed. There is no field for hooks, an
// exclude file, LVM or pull sources: the page cannot set them.
type BackupInput struct {
	Name        string            `json:"name"`
	Kind        string            `json:"kind"`
	Repository  string            `json:"repository"`
	MaxAgeHours int               `json:"maxAgeHours"`
	Namespace   string            `json:"namespace"`
	Host        string            `json:"host"`
	BackupID    string            `json:"backupId"`
	Secrets     map[string]string `json:"secrets"`
	// Job, restic only, makes diskyard run the backup; null watches it.
	Job *JobInput `json:"job"`
}

// JobInput is a backup job as the page sends it.
type JobInput struct {
	Schedule       ScheduleInput    `json:"schedule"`
	Host           string           `json:"host"`
	Tags           []string         `json:"tags"`
	Sources        []JobSourceInput `json:"sources"`
	Excludes       []string         `json:"excludes"`
	LimitUploadKiB int              `json:"limitUploadKiB"`
	Retention      *RetentionInput  `json:"retention"`
	Verify         *VerifyInput     `json:"verify"`
	// Heartbeat says where each run reports; its URL and token are secrets.
	Heartbeat *JobHeartbeatInput `json:"heartbeat"`
}

// ScheduleInput is a job's schedule as the page sends it.
type ScheduleInput struct {
	At         string   `json:"at"`
	Days       []string `json:"days"`
	DayOfMonth int      `json:"dayOfMonth"`
}

// JobSourceInput is a folder on this server, inside the share roots.
type JobSourceInput struct {
	Path           string `json:"path"`
	RequireContent bool   `json:"requireContent"`
}

// RetentionInput is how many snapshots a job keeps.
type RetentionInput struct {
	KeepLast    int    `json:"keepLast"`
	KeepDaily   int    `json:"keepDaily"`
	KeepWeekly  int    `json:"keepWeekly"`
	KeepMonthly int    `json:"keepMonthly"`
	KeepYearly  int    `json:"keepYearly"`
	PruneOn     string `json:"pruneOn"`
	MaxUnused   string `json:"maxUnused"`
}

// VerifyInput is a job's scheduled test of its repository.
type VerifyInput struct {
	Schedule       ScheduleInput `json:"schedule"`
	ReadDataSubset string        `json:"readDataSubset"`
	RestoreSample  bool          `json:"restoreSample"`
	SampleUnder    []string      `json:"sampleUnder"`
}

// JobHeartbeatInput is where a job reports: gatus, healthchecks or
// uptime-kuma.
type JobHeartbeatInput struct {
	Kind           string `json:"kind"`
	Endpoint       string `json:"endpoint"`
	VerifyEndpoint string `json:"verifyEndpoint"`
}

// BackupSetting is a backup set on the page, as the page edits it: the
// input's shape, with which secrets are set and never their values.
type BackupSetting struct {
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	Repository  string          `json:"repository"`
	MaxAgeHours int             `json:"maxAgeHours"`
	Namespace   string          `json:"namespace"`
	Host        string          `json:"host"`
	BackupID    string          `json:"backupId"`
	Secrets     map[string]bool `json:"secrets"`
	Job         *JobInput       `json:"job"`
	// Shadowed is set when the config has a backup of the same name, so
	// this one is not in force.
	Shadowed bool `json:"shadowed"`
}

// BackupSettings is GET /api/settings/backups.
type BackupSettings struct {
	// Backups are those set on the page, in the order they were added.
	Backups []BackupSetting `json:"backups"`
	// ConfigNames are the backups set in the config file, which the page
	// shows but cannot change.
	ConfigNames []string `json:"configNames"`
	// ShareRoots are where a job's folders may be.
	ShareRoots []string `json:"shareRoots"`
	// Max is how many backups may be in force at once.
	Max int `json:"max"`
}

func scheduleIn(s system.JobSchedule) ScheduleInput {
	return ScheduleInput{At: s.At, Days: append([]string{}, s.Days...), DayOfMonth: s.DayOfMonth}
}

func scheduleOf(s ScheduleInput) system.JobSchedule {
	return system.JobSchedule{At: strings.TrimSpace(s.At), Days: append([]string(nil), s.Days...), DayOfMonth: s.DayOfMonth}
}

func (a *App) backupSetting(b system.BackupConfig) (BackupSetting, error) {
	s := BackupSetting{Name: b.Name, Kind: b.Kind, Repository: redactURLPassword(b.Repository), MaxAgeHours: b.MaxAgeHours,
		Namespace: b.Namespace, Host: b.Host, BackupID: b.BackupID, Secrets: map[string]bool{}}
	vars, err := a.readBackupVars(&b)
	if err != nil {
		return s, err
	}
	hbKind := ""
	if b.Job != nil && b.Job.Heartbeat != nil {
		hbKind = b.Job.Heartbeat.Kind
	}
	for name, sec := range secretsFor(b.Kind, b.Repository, b.Job, hbKind) {
		if _, ok := vars[sec.env]; ok {
			s.Secrets[name] = true
		}
	}
	if j := b.Job; j != nil {
		in := &JobInput{Schedule: scheduleIn(j.Schedule), Host: j.Host, Tags: append([]string{}, j.Tags...),
			Sources: []JobSourceInput{}, Excludes: append([]string{}, j.Excludes...), LimitUploadKiB: j.LimitUploadKiB}
		for _, src := range j.Sources {
			in.Sources = append(in.Sources, JobSourceInput{Path: src.Path, RequireContent: src.RequireContent})
		}
		if r := j.Retention; r != nil {
			in.Retention = &RetentionInput{KeepLast: r.KeepLast, KeepDaily: r.KeepDaily, KeepWeekly: r.KeepWeekly,
				KeepMonthly: r.KeepMonthly, KeepYearly: r.KeepYearly, PruneOn: r.PruneOn, MaxUnused: r.MaxUnused}
		}
		if v := j.Verify; v != nil {
			in.Verify = &VerifyInput{Schedule: scheduleIn(v.Schedule), ReadDataSubset: v.ReadDataSubset,
				RestoreSample: v.RestoreSample, SampleUnder: append([]string{}, v.SampleUnder...)}
		}
		if h := j.Heartbeat; h != nil {
			in.Heartbeat = &JobHeartbeatInput{Kind: h.Kind, Endpoint: h.Endpoint, VerifyEndpoint: h.VerifyEndpoint}
		}
		s.Job = in
	}
	return s, nil
}

// BackupSettings describes the backups set on the page, for editing.
func (a *App) BackupSettings() (BackupSettings, error) {
	v := BackupSettings{Backups: []BackupSetting{}, ConfigNames: []string{}, ShareRoots: append([]string{}, a.Sys.Cfg.ShareRoots...), Max: system.MaxBackups}
	for _, b := range a.Sys.Cfg.Backups {
		v.ConfigNames = append(v.ConfigNames, b.Name)
	}
	d, err := a.loadSettings()
	if err != nil {
		return v, err
	}
	page, err := a.pageBackupsIn(d)
	if err != nil {
		return v, err
	}
	f := a.mergeBackups(page)
	for _, b := range page {
		s, err := a.backupSetting(b)
		if err != nil {
			return v, err
		}
		s.Shadowed = !f.page[strings.ToLower(b.Name)]
		v.Backups = append(v.Backups, s)
	}
	return v, nil
}

// --- checking what the page sends ---

var (
	pageHostPart = `[A-Za-z0-9][A-Za-z0-9-]{0,62}(?:\.[A-Za-z0-9][A-Za-z0-9-]{0,62})*`
	pageUserPart = `[A-Za-z0-9_][A-Za-z0-9._-]{0,31}`
	// A remote path in the characters a remote shell does not treat
	// specially (the pull rule), not starting with "-".
	pagePathPart = `[A-Za-z0-9._/+@%=,~][A-Za-z0-9._/+@%=,:~-]*`
	resticSFTPRe = regexp.MustCompile(`^sftp:(?:` + pageUserPart + `@)?` + pageHostPart + `:` + pagePathPart + `$`)
	resticS3Re   = regexp.MustCompile(`^s3:[A-Za-z0-9][A-Za-z0-9._~:/?=&%+-]*$`)
	resticB2Re   = regexp.MustCompile(`^b2:[A-Za-z0-9][A-Za-z0-9-]{0,62}(?::[A-Za-z0-9._/+-]*)?$`)
	resticAzRe   = regexp.MustCompile(`^azure:[a-z0-9][a-z0-9-]{0,62}:/[A-Za-z0-9._/+-]*$`)
	borgSSHRe    = regexp.MustCompile(`^ssh://(?:` + pageUserPart + `@)?` + pageHostPart + `(?::[0-9]{1,5})?/` + pagePathPart + `$`)
	borgSCPRe    = regexp.MustCompile(`^(?:` + pageUserPart + `@)?` + pageHostPart + `:` + pagePathPart + `$`)
	pbsRepoRe    = regexp.MustCompile(`^(?:[A-Za-z0-9._-]{1,64}@[A-Za-z0-9._-]{1,32}(?:![A-Za-z0-9._-]{1,64})?@)?` + pageHostPart + `(?::[0-9]{1,5})?:[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
)

// checkPageRepository is the page's rule for a repository, on top of the
// config's: only forms whose tool reaches the repository over its own
// protocol, a plain host name for ssh, so nothing typed on the page can make
// a tool start another program or read a file as an option.
func checkPageRepository(kind, repo string) error {
	if len(repo) > 1024 {
		return invalid("The repository is longer than 1024 characters.")
	}
	cleanAbs := filepath.IsAbs(repo) && filepath.Clean(repo) == repo
	switch kind {
	case system.BackupRestic:
		switch {
		case cleanAbs:
			return nil
		case strings.HasPrefix(repo, "sftp:"):
			if resticSFTPRe.MatchString(repo) {
				return nil
			}
			return invalid("An sftp repository is sftp:user@host:/path, with a host name or IP address and a path of letters, digits and ._/+@%%=,:~- only.")
		case strings.HasPrefix(repo, "rest:"):
			u, err := url.Parse(strings.TrimPrefix(repo, "rest:"))
			switch {
			case err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.HasPrefix(u.Host, "-") || strings.ContainsAny(repo, " \t"):
				return invalid("A REST server repository is rest:https://host:port/path.")
			case u.User != nil:
				return invalid("Put the REST server's user and password in their own boxes, not in the address.")
			}
			return nil
		case strings.HasPrefix(repo, "s3:"):
			if resticS3Re.MatchString(repo) {
				return nil
			}
			return invalid("An S3 repository is s3:https://host/bucket or s3:host/bucket/path.")
		case strings.HasPrefix(repo, "b2:"):
			if resticB2Re.MatchString(repo) {
				return nil
			}
			return invalid("A B2 repository is b2:bucket or b2:bucket:path.")
		case strings.HasPrefix(repo, "azure:"):
			if resticAzRe.MatchString(repo) {
				return nil
			}
			return invalid("An Azure repository is azure:container:/path.")
		}
		return invalid("Here a restic repository is a folder on this server (such as /mnt/backup/restic), or starts with sftp:, rest:, s3:, b2: or azure:. Others, such as rclone:, are set in the config file, since they can start other programs.")
	case system.BackupBorg:
		if cleanAbs || borgSSHRe.MatchString(repo) || borgSCPRe.MatchString(repo) {
			return nil
		}
		return invalid("A Borg repository is a folder on this server, ssh://user@host:port/path or user@host:path, with a host name or IP address and a path of letters, digits and ._/+@%%=,:~- only.")
	case system.BackupPBS:
		if pbsRepoRe.MatchString(repo) {
			return nil
		}
		return invalid("A Proxmox Backup Server repository is user@realm@host:datastore (or user@realm!token@host:port:datastore).")
	}
	// kopia: a clean absolute path, the config's own rule.
	return nil
}

var sourceIndexRe = regexp.MustCompile(`sources\[(\d+)\]`)

// backupWords turns a config validation message into one for the page: no
// "config:" or backup prefix, folders counted from 1, the page's words for
// the config's field names, and no secret value.
func backupWords(msg, name string, values ...string) string {
	for _, v := range values {
		if len(v) > 1 {
			msg = strings.ReplaceAll(msg, v, "[redacted]")
		}
	}
	msg = strings.TrimPrefix(msg, "config: ")
	msg = strings.TrimPrefix(msg, fmt.Sprintf("backup %q: ", name))
	msg = strings.TrimPrefix(msg, "job: ")
	msg = sourceIndexRe.ReplaceAllStringFunc(msg, func(m string) string {
		n, _ := strconv.Atoi(sourceIndexRe.FindStringSubmatch(m)[1]) // the pattern holds only digits
		return fmt.Sprintf("folder %d", n+1)
	})
	for _, r := range [][2]string{
		{"max_age_hours", "the age limit"}, {"day_of_month", "day of the month"}, {"keep_last", "keep last"},
		{"keep_daily", "keep daily"}, {"keep_weekly", "keep weekly"}, {"keep_monthly", "keep monthly"},
		{"keep_yearly", "keep yearly"}, {"keep_ counts", "keep counts"}, {"prune_on", "free space on"},
		{"max_unused", "the unused space allowed"}, {"read_data_subset", "the share of data read"},
		{"restore_sample", "restoring a file"}, {"sample_under", "the folders to restore from"},
		{"limit_upload_kib", "the upload limit"}, {"backup_id", "the backup group"},
		{"verify_endpoint", "the test endpoint"}, {"verify schedule", "test schedule"}, {"verify: ", "test: "},
	} {
		msg = strings.ReplaceAll(msg, r[0], r[1])
	}
	if msg == "" {
		return msg
	}
	r := []rune(msg)
	r[0] = unicode.ToUpper(r[0])
	msg = string(r)
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	return msg
}

// builtBackup is a backup made from what the page sent, before it is kept.
type builtBackup struct {
	cfg system.BackupConfig
	// vars are the env file's variables, by name, in a fixed order.
	vars    map[string]string
	changes []string
	// typed are the values typed this time, to scrub from messages.
	typed []string
	// all are every secret value, kept and typed.
	all []string
}

// buildBackup makes the config entry for in, checking it with the page's
// rules and then the config's, against the other backups in force. old is
// the page's entry being changed, nil for a new one. A secret not typed is
// kept only while the repository stays the same: a password is never sent
// to an address it was not typed for.
func (a *App) buildBackup(in BackupInput, old *system.BackupConfig, others []system.BackupConfig) (builtBackup, error) {
	var out builtBackup
	name := strings.TrimSpace(in.Name)
	cfg := system.BackupConfig{Name: name, Kind: in.Kind, Repository: strings.TrimSpace(in.Repository), MaxAgeHours: in.MaxAgeHours,
		Namespace: strings.TrimSpace(in.Namespace), Host: strings.TrimSpace(in.Host), BackupID: strings.TrimSpace(in.BackupID)}
	if old != nil {
		cfg.Name = old.Name
		if in.Kind != old.Kind {
			return out, invalid("A backup's kind cannot be changed. Add a new backup instead, then delete this one.")
		}
	}
	if err := checkPageRepository(cfg.Kind, cfg.Repository); err != nil && cfg.Repository != "" {
		return out, err
	}
	hbKind := ""
	if ji := in.Job; ji != nil {
		j := &system.BackupJob{Schedule: scheduleOf(ji.Schedule), Host: strings.TrimSpace(ji.Host), LimitUploadKiB: ji.LimitUploadKiB}
		for _, t := range ji.Tags {
			if t = strings.TrimSpace(t); t != "" {
				j.Tags = append(j.Tags, t)
			}
		}
		for _, e := range ji.Excludes {
			if e = strings.TrimSpace(e); e != "" {
				j.Excludes = append(j.Excludes, e)
			}
		}
		for _, s := range ji.Sources {
			j.Sources = append(j.Sources, system.JobSource{Path: strings.TrimSpace(s.Path), RequireContent: s.RequireContent})
		}
		for i, s := range j.Sources {
			if err := a.Sys.CheckPath(s.Path); err != nil {
				return out, invalid("Folder %d: %s. A backup set here can only take folders inside the share roots (%s); others are set in the config file.",
					i+1, strings.TrimSuffix(a.Sys.Scrub(err.Error()), "."), strings.Join(a.Sys.Cfg.ShareRoots, ", "))
			}
		}
		if r := ji.Retention; r != nil {
			j.Retention = &system.JobRetention{KeepLast: r.KeepLast, KeepDaily: r.KeepDaily, KeepWeekly: r.KeepWeekly,
				KeepMonthly: r.KeepMonthly, KeepYearly: r.KeepYearly, PruneOn: r.PruneOn, MaxUnused: strings.TrimSpace(r.MaxUnused)}
		}
		if v := ji.Verify; v != nil {
			j.Verify = &system.JobVerify{Schedule: scheduleOf(v.Schedule), ReadDataSubset: strings.TrimSpace(v.ReadDataSubset), RestoreSample: v.RestoreSample}
			for _, p := range v.SampleUnder {
				if p = strings.TrimSpace(p); p != "" {
					j.Verify.SampleUnder = append(j.Verify.SampleUnder, p)
				}
			}
		}
		if h := ji.Heartbeat; h != nil {
			hbKind = h.Kind
			j.Heartbeat = &system.JobHeartbeat{Kind: h.Kind, URLEnv: backupSecretTable["heartbeatUrl"].env}
			if h.Kind == system.HeartbeatGatus {
				j.Heartbeat.TokenEnv = backupSecretTable["heartbeatToken"].env
				j.Heartbeat.Endpoint = strings.TrimSpace(h.Endpoint)
				j.Heartbeat.VerifyEndpoint = strings.TrimSpace(h.VerifyEndpoint)
			}
		}
		cfg.Job = j
	}

	// The secrets.
	oldVars, err := a.readBackupVars(old)
	if err != nil {
		return out, err
	}
	for name := range in.Secrets {
		if _, ok := backupSecretTable[name]; !ok {
			return out, invalid("There is no secret called %s.", name)
		}
	}
	takes := secretsFor(cfg.Kind, cfg.Repository, cfg.Job, hbKind)
	moved := old != nil && old.Repository != cfg.Repository
	vars := map[string]string{}
	names := make([]string, 0, len(takes))
	for n := range takes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		sec := takes[n]
		cur, had := oldVars[sec.env]
		v, given := in.Secrets[n]
		switch {
		case given && strings.TrimSpace(v) != "":
			if err := checkSecretValue(sec.label, v); err != nil {
				return out, err
			}
			v = strings.TrimSpace(v)
			vars[sec.env] = v
			out.typed = append(out.typed, v)
			if had {
				out.changes = append(out.changes, sec.label+" replaced")
			} else {
				out.changes = append(out.changes, sec.label+" set")
			}
		case given:
			if had {
				out.changes = append(out.changes, sec.label+" removed")
			}
		case had && moved && !sec.heartbeat:
			return out, invalid("The repository changed, so type its %s again: a secret is only sent to the address it was typed for.", sec.label)
		case had:
			vars[sec.env] = cur
		}
	}
	for _, v := range vars {
		out.all = append(out.all, v)
	}
	if h := cfg.Job; h != nil && h.Heartbeat != nil {
		hb := h.Heartbeat
		u := vars[hb.URLEnv]
		if u == "" {
			return out, invalid("Type the heartbeat URL, where each run reports.")
		}
		if hb.Kind == system.HeartbeatGatus && vars[hb.TokenEnv] == "" {
			return out, invalid("Type the Gatus token for the heartbeat.")
		}
		for _, env := range []string{hb.URLEnv, backupSecretTable["heartbeatVerifyUrl"].env} {
			if val := vars[env]; val != "" {
				if err := heartbeat.CheckURL(val); err != nil {
					return out, invalid("The heartbeat URL %s.", backupWords(err.Error(), cfg.Name, out.all...))
				}
			}
		}
		if hb.Kind != system.HeartbeatGatus && vars[backupSecretTable["heartbeatVerifyUrl"].env] != "" {
			hb.VerifyURLEnv = backupSecretTable["heartbeatVerifyUrl"].env
		}
	}
	if len(vars) > 0 {
		// Validation wants to know there is an env file; the real one is
		// written once everything else is right.
		cfg.EnvFile = "/pending"
	}

	// The config's own rules, against the other backups in force.
	all := append(append([]system.BackupConfig(nil), others...), cfg)
	if err := system.ValidateBackups(all); err != nil {
		return out, invalid("%s", backupWords(err.Error(), cfg.Name, out.all...))
	}
	cfg = all[len(all)-1]
	if cfg.Repository == "" {
		return out, invalid("Type where the backup is kept.")
	}
	if j := cfg.Job; j != nil && (len(j.Before) > 0 || len(j.After) > 0 || j.ExcludeFile != "") {
		return out, invalid("Commands to run before and after, and an exclude file, are set in the config file only.")
	}
	out.cfg, out.vars = cfg, vars
	return out, nil
}

// writeBackupVars writes a backup's variables to a new env file under
// secrets/ and reads it back as a run will. "" when there are none.
func (a *App) writeBackupVars(vars map[string]string) (string, error) {
	if len(vars) == 0 {
		return "", nil
	}
	names := make([]string, 0, len(vars))
	for n := range vars {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# Written by diskyard from its web page. Do not edit; change the backup on the page.\n")
	for _, n := range names {
		b.WriteString(envFileLine(n, vars[n]))
	}
	path, err := a.writeSecretFile(sectionBackups, []byte(b.String()))
	if err != nil {
		return "", err
	}
	back, err := backup.ReadEnvFile(path)
	ok := err == nil && len(back) == len(vars)
	for _, v := range back {
		ok = ok && vars[v.Name] == v.Value
	}
	if !ok {
		a.removeSecrets(path)
		if err == nil {
			err = errors.New("it does not read back as written")
		}
		return "", a.settingsError("secret could not be written", err)
	}
	return path, nil
}

// backupTarget is the audit line's target: name, kind and what changed.
func backupTarget(name, kind string, changes []string) string {
	t := name + " (" + kind + ")"
	if len(changes) > 0 {
		t += ": " + strings.Join(changes, ", ")
	}
	return t
}

func backupChanges(before, after system.BackupConfig) []string {
	var out []string
	add := func(label string, differ bool) {
		if differ {
			out = append(out, label+" changed")
		}
	}
	add("repository", before.Repository != after.Repository)
	add("age limit", before.MaxAgeHours != after.MaxAgeHours)
	add("namespace", before.Namespace != after.Namespace)
	add("host", before.Host != after.Host)
	add("backup group", before.BackupID != after.BackupID)
	switch {
	case before.Job == nil && after.Job != nil:
		out = append(out, "job added")
	case before.Job != nil && after.Job == nil:
		out = append(out, "job removed")
	case before.Job != nil:
		b, n := before.Job, after.Job
		add("schedule", job.Describe(b.Schedule) != job.Describe(n.Schedule))
		add("folders", !slices.EqualFunc(b.Sources, n.Sources, func(x, y system.JobSource) bool { return x == y }))
		add("excludes", !slices.Equal(b.Excludes, n.Excludes))
		add("tags", !slices.Equal(b.Tags, n.Tags) || b.Host != n.Host)
		add("upload limit", b.LimitUploadKiB != n.LimitUploadKiB)
		add("retention", (b.Retention == nil) != (n.Retention == nil) || (b.Retention != nil && *b.Retention != *n.Retention))
		add("test", !sameVerify(b.Verify, n.Verify))
		add("heartbeat", !(b.Heartbeat == nil && n.Heartbeat == nil) && (b.Heartbeat == nil || n.Heartbeat == nil || *b.Heartbeat != *n.Heartbeat))
	}
	return out
}

func sameVerify(a, b *system.JobVerify) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Schedule.At == b.Schedule.At && slices.Equal(a.Schedule.Days, b.Schedule.Days) && a.Schedule.DayOfMonth == b.Schedule.DayOfMonth &&
		a.ReadDataSubset == b.ReadDataSubset && a.RestoreSample == b.RestoreSample && slices.Equal(a.SampleUnder, b.SampleUnder)
}

// findPageBackup finds a page backup by name, ignoring case.
func findPageBackup(list []system.BackupConfig, name string) int {
	for i, b := range list {
		if strings.EqualFold(b.Name, name) {
			return i
		}
	}
	return -1
}

func inConfig(cfg []system.BackupConfig, name string) bool {
	return findPageBackup(cfg, name) >= 0
}

// --- changes ---

// SaveBackup adds a backup (name "") or changes the page's backup called
// name, checks it with the page's rules and the config's validation, writes
// its secrets to a new env file under secrets/, and saves it. The status
// check, the scheduler, the alerts and the units see it from their next look:
// nothing is restarted. A save that fails changes nothing.
func (a *App) SaveBackup(ctx context.Context, name string, in BackupInput) (BackupSetting, error) {
	action, asked := "backup.settings.add", in.Name
	if name != "" {
		action, asked = "backup.settings.change", name
	}
	var out BackupSetting
	var saved string
	err := a.settingsChangeOf(ctx, backupSettings, action, asked, func() (string, error) {
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		page, err := a.pageBackupsIn(d)
		if err != nil {
			return "", err
		}
		var old *system.BackupConfig
		at := -1
		if name != "" {
			if inConfig(a.Sys.Cfg.Backups, name) {
				return "", errBackupInConfig(name)
			}
			if at = findPageBackup(page, name); at < 0 {
				return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no backup called %q set on this page.", name)}
			}
			o := page[at]
			old = &o
			if n := strings.TrimSpace(in.Name); n != "" && !strings.EqualFold(n, o.Name) {
				return "", invalid("A backup's name cannot be changed: its history is kept under it. Add a new backup instead, then delete this one.")
			}
		} else {
			n := strings.TrimSpace(in.Name)
			if inConfig(a.Sys.Cfg.Backups, n) {
				return "", invalid("There is already a backup called %s in the config file; choose another name.", n)
			}
			if findPageBackup(page, n) >= 0 {
				return "", invalid("There is already a backup called %s; choose another name.", n)
			}
		}
		others := append([]system.BackupConfig(nil), a.Sys.Cfg.Backups...)
		for i, b := range page {
			if i != at && !inConfig(a.Sys.Cfg.Backups, b.Name) {
				others = append(others, b)
			}
		}
		built, err := a.buildBackup(in, old, others)
		if err != nil {
			return "", err
		}
		path, err := a.writeBackupVars(built.vars)
		if err != nil {
			return "", err
		}
		cfg := built.cfg
		cfg.EnvFile = ""
		if path != "" {
			cfg.EnvFile = a.hostVisible(path)
		}
		next := append([]system.BackupConfig(nil), page...)
		if at >= 0 {
			next[at] = cfg
		} else {
			next = append(next, cfg)
		}
		if err := d.put(sectionBackups, next); err != nil {
			a.removeSecrets(path)
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			a.removeSecrets(path)
			return "", err
		}
		if old != nil && old.EnvFile != "" {
			a.removeSecrets(a.Sys.HostPath(old.EnvFile))
		}
		saved = cfg.Name
		if out, err = a.backupSetting(cfg); err != nil {
			return "", err
		}
		changes := built.changes
		if old == nil {
			changes = append([]string{"added"}, changes...)
			if cfg.Job != nil {
				changes = append(changes, "runs "+job.Describe(cfg.Job.Schedule))
			}
		} else {
			changes = append(backupChanges(*old, cfg), changes...)
		}
		return backupTarget(cfg.Name, cfg.Kind, changes), nil
	})
	if err == nil {
		a.backupsChanged(saved)
	}
	return out, err
}

// RemoveBackup deletes a backup set on the page and its secrets. A job's
// state directory (history, logs, records) is moved aside to
// <state>/backup-removed/<name>-<time>, kept for a person to read or delete,
// so a backup made later with the same name starts with no history of its
// own and waits for its first scheduled time. Refused while a run holds the
// job's lock.
func (a *App) RemoveBackup(ctx context.Context, name string) error {
	err := a.settingsChangeOf(ctx, backupSettings, "backup.settings.remove", name, func() (string, error) {
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		page, err := a.pageBackupsIn(d)
		if err != nil {
			return "", err
		}
		at := findPageBackup(page, name)
		// One the config file has too is not in force: deleting the page's
		// entry removes it and its secrets and leaves the job's state alone,
		// which is the config's job's now.
		shadowed := inConfig(a.Sys.Cfg.Backups, name)
		if shadowed && at < 0 {
			return "", errBackupInConfig(name)
		}
		if at < 0 {
			return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no backup called %q set on this page.", name)}
		}
		gone := page[at]
		var unlock func()
		dir := a.jobDir(gone.Name)
		if gone.Job != nil && !shadowed {
			if a.Sys.Root != "" {
				a.jobs.mu.Lock()
				running := a.jobs.fake[gone.Name] != ""
				a.jobs.mu.Unlock()
				if running {
					return "", &Error{Code: CodeRunning, Msg: fmt.Sprintf("Backup %s is running now; wait for it to finish, then delete it.", gone.Name)}
				}
			}
			if _, err := os.Stat(dir); err == nil {
				unlock, err = sched.Lock(ctx, dir)
				if errors.Is(err, sched.ErrRunning) {
					return "", &Error{Code: CodeRunning, Msg: fmt.Sprintf("Backup %s is running now; wait for it to finish, then delete it.", gone.Name)}
				}
				if err != nil {
					return "", &Error{Code: CodeInternal, Msg: "The backup's state could not be locked: " + a.Sys.Scrub(err.Error())}
				}
				defer unlock()
			}
		}
		next := append(append([]system.BackupConfig(nil), page[:at]...), page[at+1:]...)
		var section any = next
		if len(next) == 0 {
			section = nil
		}
		if err := d.put(sectionBackups, section); err != nil {
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			return "", err
		}
		if gone.EnvFile != "" {
			a.removeSecrets(a.Sys.HostPath(gone.EnvFile))
		}
		changes := []string{}
		if shadowed {
			changes = append(changes, "not in use (the config file's stays)")
		}
		if unlock != nil {
			kept := filepath.Join(a.stateDir(), "backup-removed", gone.Name+"-"+a.now().UTC().Format("20060102T150405Z"))
			if err := os.MkdirAll(filepath.Dir(kept), 0o700); err == nil {
				err = os.Rename(dir, kept)
			}
			if err != nil {
				a.logger().Printf("warning: the history of the deleted backup %s could not be moved aside: %s", gone.Name, a.Sys.Scrub(err.Error()))
			} else {
				changes = append(changes, "history kept in "+a.hostVisible(kept))
			}
		}
		return backupTarget(gone.Name, gone.Kind, changes), nil
	})
	if err == nil {
		a.backupsChanged("")
	}
	return err
}

// backupsChanged gives the status check the new list at once, so a new or
// changed backup is read now and a deleted one leaves the page.
func (a *App) backupsChanged(name string) {
	h := &a.health
	h.backupsMu.Lock()
	_, err := a.backupChecker()
	h.backupsMu.Unlock()
	if err != nil {
		a.logger().Printf("backups: %s", a.Sys.Scrub(err.Error()))
	}
	a.Publish(EventBackups, map[string]string{"name": name})
}

// BackupTest is what testing a backup's settings found.
type BackupTest struct {
	// OK is whether the repository could be read.
	OK      bool   `json:"ok"`
	State   string `json:"state"`
	Summary string `json:"summary"`
	Error   string `json:"error"`
}

// TestBackup reads the repository of a backup as the page has it now,
// before it is saved, exactly as the status check reads it, and says what
// it found or the tool's own error, with no secret in it. name is the page's
// backup being edited, whose stored secrets are used for those not typed
// (under the same rule as a save), or "" for a new one. It changes nothing.
// Audited as backup.test.
func (a *App) TestBackup(ctx context.Context, name string, in BackupInput) (BackupTest, error) {
	t, err := a.testBackup(ctx, name, in)
	target := strings.TrimSpace(in.Name)
	if name != "" {
		target = name
	}
	result := outcome(err)
	if err == nil && !t.OK {
		result = "failed"
	}
	if lerr := a.record(ctx, "backup.test", target, result, nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
	return t, err
}

func (a *App) testBackup(ctx context.Context, name string, in BackupInput) (BackupTest, error) {
	if a.NoOutbound {
		return BackupTest{}, invalid("%s", backupSettings.demo)
	}
	d, err := a.loadSettings()
	if err != nil {
		return BackupTest{}, err
	}
	page, err := a.pageBackupsIn(d)
	if err != nil {
		return BackupTest{}, err
	}
	var old *system.BackupConfig
	if name != "" {
		if inConfig(a.Sys.Cfg.Backups, name) {
			return BackupTest{}, errBackupInConfig(name)
		}
		at := findPageBackup(page, name)
		if at < 0 {
			return BackupTest{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no backup called %q set on this page.", name)}
		}
		old = &page[at]
	}
	// The test is checked alone: whether the name is free is the save's
	// question. It reads the repository, so a job's own settings (its
	// folders, not chosen yet on the form's first step) play no part.
	in.Job = nil
	if old != nil && old.Job != nil {
		o := *old
		o.Job = nil
		old = &o
	}
	built, err := a.buildBackup(in, old, nil)
	if err != nil {
		return BackupTest{}, err
	}
	path, err := a.writeBackupVars(built.vars)
	if err != nil {
		return BackupTest{}, err
	}
	defer a.removeSecrets(path)
	cfg := built.cfg
	cfg.EnvFile = path
	h := &a.health
	h.backupsMu.Lock()
	c, err := a.backupChecker()
	h.backupsMu.Unlock()
	if err != nil {
		return BackupTest{}, err
	}
	if r, ok := a.Sys.Runner.(interface {
		AddRepo(kind, repository, name string)
	}); ok {
		r.AddRepo(cfg.Kind, cfg.Repository, cfg.Name)
	}
	if err := a.makeToolDirs(cfg.Kind); err != nil {
		return BackupTest{}, err
	}
	s, err := c.Try(ctx, cfg)
	if err != nil {
		return BackupTest{}, invalid("%s", backupWords(err.Error(), cfg.Name, built.all...))
	}
	clean := func(msg string) string {
		msg = backup.Redact(a.Sys.Scrub(msg), built.all)
		return strings.ReplaceAll(msg, cfg.Repository, redactURLPassword(cfg.Repository))
	}
	t := BackupTest{State: s.State, Summary: clean(s.Summary), Error: clean(s.Error)}
	t.OK = s.State == backup.StateOK || s.State == backup.StateStale || s.State == backup.StateNever
	return t, nil
}

// CheckBackup asks the status check to read one backup in force again now.
// It changes nothing, so it is not in the audit log.
func (a *App) CheckBackup(ctx context.Context, name string) error {
	f, err := a.backups()
	if err != nil {
		return err
	}
	if findPageBackup(f.list, name) < 0 {
		return &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no backup called %q.", name)}
	}
	h := &a.health
	h.backupsMu.Lock()
	c, err := a.backupChecker()
	running := h.running
	h.backupsMu.Unlock()
	if err != nil {
		return err
	}
	if running {
		c.RecheckOne(f.list[findPageBackup(f.list, name)].Name)
		return nil
	}
	c.CheckOnce(ctx)
	return nil
}
