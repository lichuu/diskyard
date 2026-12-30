package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// A backup job names the program that makes its backups in its spec:
// "engine": "restic" or "rustic". A job without one is from before there
// was a choice and uses restic for as long as its owner leaves it so. A new
// job always names one; when its creator does not, ChooseBackupEngine does.

// DefaultBackupEngine is the program a new backup of paths to repo uses
// when nobody names one: Rustic where it is installed and can write the
// repository with the job's exclude patterns and the repository's stored
// credentials, typed ones on top; restic otherwise.
func (e *Engine) DefaultBackupEngine(ctx context.Context, repo string, paths, exclude []string, typed map[string]string) string {
	if e.host == nil || driver.CanWrite(domain.BackupEngineRustic, repo, paths, exclude) != nil ||
		driver.CanOpen(domain.BackupEngineRustic, repo, e.repoEnv(ctx, repo, typed, nil)) != nil {
		return domain.BackupEngineRestic
	}
	found, err := e.host.BackupEngines(ctx)
	if err != nil || !slices.Contains(found, domain.BackupEngineRustic) {
		return domain.BackupEngineRestic
	}
	return domain.BackupEngineRustic
}

// ChooseBackupEngine names the program in the spec of a new backup or
// verify job that names none; a program named by the creator stays. A
// verify job reads its repository with the program of the backup job that
// writes it. Call it only for a job that is being created: a stored job, or
// one in a declarative file or an imported configuration, keeps what it
// says.
//
// typed are the storage credentials given with the job, not stored yet.
func (e *Engine) ChooseBackupEngine(ctx context.Context, kind string, spec json.RawMessage, typed map[string]string) (json.RawMessage, error) {
	if _, named := namedEngine(spec); kind != "backup.restic" && kind != "backup.verify" || named {
		return spec, nil
	}
	var s backupSpec
	var m map[string]any
	if json.Unmarshal(spec, &s) != nil || decodeSpec(spec, &m) != nil || m == nil {
		return spec, nil // validation says what is wrong with it
	}
	engine := ""
	if kind == "backup.restic" {
		engine = e.DefaultBackupEngine(ctx, s.Repo, sourcePaths(ctx, e.store, s), s.Exclude, typed)
	} else if engine = RepoBackupEngine(ctx, e.store, s.Repo); engine == "" {
		return spec, nil
	}
	m["engine"] = engine
	return json.Marshal(m)
}

// repoEnv is the storage credentials of a restic repository: the stored
// ones with typed on top, without those in clear. It is nil, not known,
// when there are none; an SFTP repository without an SSH key is known to
// have none, and uses root's own SSH setup.
func (e *Engine) repoEnv(ctx context.Context, repo string, typed map[string]string, clear []string) map[string]string {
	env := map[string]string{}
	if e.store != nil {
		for k, v := range RepoCredentials(ctx, e.store, "restic", repo, "").Env {
			env[k] = v
		}
	}
	for _, k := range clear {
		delete(env, k)
	}
	for k, v := range typed {
		if v != "" {
			env[k] = v
		}
	}
	if len(env) == 0 && domain.RepoBackend("restic", repo) != "sftp" {
		return nil
	}
	return env
}

// checkProgramChange reports why the program that an edit gives a job
// cannot do it. Only a change is checked: a job that keeps its program can
// be edited while the agent is away.
func (e *Engine) checkProgramChange(ctx context.Context, kind string, cur, next json.RawMessage, typed map[string]string, clear []string) error {
	tool, repo := JobRepo(kind, next)
	engine := jobEngine(next)
	if tool != "restic" || engine == jobEngine(cur) {
		return nil
	}
	if err := driver.CanOpen(engine, repo, e.repoEnv(ctx, repo, typed, clear)); err != nil {
		return invalidf("%v", err)
	}
	if e.host == nil {
		return nil
	}
	if found, err := e.host.BackupEngines(ctx); err == nil && !slices.Contains(found, engine) {
		return invalidf("%s is not installed", engine)
	}
	return nil
}

// SetProgram has the job id use another program, restic or rustic, for its
// repository. The repository and its snapshots stay as they are.
func (e *Engine) SetProgram(ctx context.Context, id, program string, admin bool, actor string) (domain.Job, error) {
	if program == "" || domain.ValidateBackupEngine(program) != nil {
		return domain.Job{}, invalidf("the program is restic or rustic")
	}
	cur, err := e.store.GetJob(ctx, id)
	if err != nil {
		return domain.Job{}, err
	}
	if tool, _ := JobRepo(cur.Kind, cur.Spec); tool != "restic" {
		return domain.Job{}, invalidf("%s has no program to choose: only a job on a restic repository has one", cur.Name)
	}
	if jobEngine(cur.Spec) == program {
		return cur, nil
	}
	var m map[string]any
	if err := decodeSpec(cur.Spec, &m); err != nil {
		return domain.Job{}, err
	}
	m["engine"] = program
	spec, err := json.Marshal(m)
	if err != nil {
		return domain.Job{}, err
	}
	return e.UpdateJob(ctx, id, JobChange{ExpectedUpdatedAt: cur.UpdatedAt, Spec: spec, Admin: admin, Actor: actor})
}

// sourcePaths are the folders a backup job names, its share's included.
func sourcePaths(ctx context.Context, st *store.Store, s backupSpec) []string {
	if s.ShareID == "" || st == nil {
		return s.Paths
	}
	if p, err := st.SharePathByID(ctx, s.ShareID); err == nil {
		return []string{p}
	}
	return nil
}

// RepoBackupEngine is the program of the backup job that writes repo, or ""
// when there is no such job. Where jobs differ, the first one counts.
func RepoBackupEngine(ctx context.Context, st *store.Store, repo string) string {
	if st == nil || strings.TrimSpace(repo) == "" {
		return ""
	}
	list, err := st.ListJobs(ctx)
	if err != nil {
		return ""
	}
	want := driver.RepositoryKey(repo)
	for _, j := range list {
		if _, r := JobRepo(j.Kind, j.Spec); j.Kind == "backup.restic" && r != "" && driver.RepositoryKey(r) == want {
			return jobEngine(j.Spec)
		}
	}
	return ""
}

// pruneCheckedKeyPrefix keeps, by job, the repository that has been checked
// before a prune of the job: the backup engine reports it
// (driver.RunBackup) and the job mirrors it.
const pruneCheckedKeyPrefix = store.JobFlagPruneChecked

// pruneCheckedValue is what the flag holds for repo: its RepositoryKey, so
// that any way of writing the address matches and another repository does
// not. 2.1.0 stored the address as written, which never matches this: such
// a job checks once more.
func pruneCheckedValue(repo string) string {
	return "repository " + driver.RepositoryKey(repo)
}

func pruneChecked(ctx context.Context, st *store.Store, jobID, repo string) bool {
	v, err := st.GetMetaFlag(ctx, pruneCheckedKeyPrefix+jobID)
	return err == nil && v != "" && v == pruneCheckedValue(repo)
}

// setPruneChecked records that repo has been checked before a prune of
// the job.
func setPruneChecked(ctx context.Context, st *store.Store, jobID, repo string) error {
	return st.SetMetaFlag(ctx, pruneCheckedKeyPrefix+jobID, pruneCheckedValue(repo))
}

// forgetPruneChecked has the next Rustic run check the repository again.
func forgetPruneChecked(ctx context.Context, st *store.Store, jobID string) error {
	v, err := st.GetMetaFlag(ctx, pruneCheckedKeyPrefix+jobID)
	if err == nil && v == "" {
		return nil
	}
	return st.SetMetaFlag(ctx, pruneCheckedKeyPrefix+jobID, "")
}

// keepBackupEngine carries a job's program into an edit that does
// not name one, as keepSecretName does: an edit of something else, by a
// client that does not know the field, must not switch it.
func keepBackupEngine(kind string, cur, next json.RawMessage) (json.RawMessage, error) {
	old, _ := namedEngine(cur)
	if tool, _ := JobRepo(kind, next); tool != "restic" || old == "" {
		return next, nil
	}
	var m map[string]any
	if err := decodeSpec(next, &m); err != nil || m == nil {
		return nil, invalidf("spec must be a JSON object")
	}
	if _, named := namedEngine(next); named {
		return next, nil
	}
	m["engine"] = old
	return json.Marshal(m)
}

// namedEngine is the program a backup, verify or watch job's spec names. A spec
// that leaves "engine" out, or gives null or "", names none. A value that
// is not a string counts as named, so that validation refuses it.
func namedEngine(spec json.RawMessage) (engine string, named bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(spec, &m) != nil {
		return "", false
	}
	raw, ok := m["engine"]
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return "", false
	}
	if json.Unmarshal(raw, &engine) != nil {
		return string(raw), true
	}
	return engine, engine != ""
}

// jobEngine is the program that runs a job: the one its spec names, or
// restic.
func jobEngine(spec json.RawMessage) string {
	engine, _ := namedEngine(spec)
	return domain.BackupEngineName(engine)
}
