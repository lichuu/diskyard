package job

import (
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/system"
)

// Plan describes, without changing anything, every step of a backup run and
// a verify run with the exact argument lists, the programs as found on this
// host, and notes about anything that would fail now (a missing tool, an
// env file that cannot be read, a heartbeat variable it does not set). No
// secret is shown: environment variables by name only, the repository with
// any URL password hidden.
func (j *Job) Plan(now time.Time) string {
	var b strings.Builder
	var notes []string
	note := func(format string, a ...any) { notes = append(notes, fmt.Sprintf(format, a...)) }
	c := j.cfg()
	repo := RedactURLPassword(j.Entry.Repository)
	show := func(argv []string) string {
		prog := argv[0]
		if !filepath.IsAbs(prog) {
			if p := j.Exec.Path(prog); p != "" {
				prog = p
			} else {
				note("%s is not installed on this host (looked in /usr/sbin, /usr/bin, /sbin, /bin).", argv[0])
			}
		}
		out := append([]string{prog}, argv[1:]...)
		for i, a := range out {
			if a == j.Entry.Repository {
				out[i] = repo
			}
		}
		return display(out)
	}
	when := func(t time.Time) string {
		if t.IsZero() {
			return "none in the next 70 days"
		}
		return t.Format("2006-01-02 15:04 MST")
	}

	host, err := j.resolveHost()
	if err != nil {
		note("%v", err)
		host = "<host>"
	}
	fmt.Fprintf(&b, "Backup job %s: restic, repository %s\n", j.Entry.Name, repo)
	fmt.Fprintf(&b, "Runs: %s (local time); next %s\n", Describe(c.Schedule), when(Next(c.Schedule, now)))
	if c.Verify != nil {
		fmt.Fprintf(&b, "Verify: %s; next %s\n", Describe(c.Verify.Schedule), when(Next(c.Verify.Schedule, now)))
	} else {
		fmt.Fprintf(&b, "Verify: not configured\n")
	}
	tags := "none"
	if len(c.Tags) > 0 {
		tags = strings.Join(c.Tags, ", ")
	}
	fmt.Fprintf(&b, "Host: %s; tags: %s\n", host, tags)

	// The environment, by name.
	var names []string
	cacheSet := false
	skip := map[string]bool{}
	for _, n := range c.Heartbeat.Env() {
		skip[n] = true
	}
	vars := map[string]string{}
	if j.Entry.EnvFile != "" {
		read := j.ReadEnv
		if read == nil {
			read = readEnvDefault
		}
		list, err := read(j.Entry.EnvFile)
		if err != nil {
			note("%v", err)
		}
		for _, v := range list {
			vars[v.Name] = v.Value
			if v.Name == "RESTIC_CACHE_DIR" {
				cacheSet = true
			}
			if !skip[v.Name] {
				names = append(names, v.Name)
			}
		}
	}
	env := "none from an env file"
	if j.Entry.EnvFile != "" {
		env = j.Entry.EnvFile + ": " + strings.Join(names, ", ")
		if len(names) == 0 {
			env = j.Entry.EnvFile + ": none"
		}
	}
	fmt.Fprintf(&b, "restic's environment: %s", env)
	if !cacheSet {
		fmt.Fprintf(&b, "; RESTIC_CACHE_DIR=%s", j.cacheDir())
	}
	b.WriteString("\n")
	if len(skip) > 0 {
		fmt.Fprintf(&b, "Kept from restic (the heartbeat's): %s\n", strings.Join(c.Heartbeat.Env(), ", "))
	}
	fmt.Fprintf(&b, "State and logs: %s\n", j.Dir())

	n := 0
	stepf := func(format string, a ...any) {
		n++
		fmt.Fprintf(&b, "%2d. %s\n", n, fmt.Sprintf(format, a...))
	}
	line := func(format string, a ...any) { fmt.Fprintf(&b, "      %s\n", fmt.Sprintf(format, a...)) }
	srcs := j.sources()
	lvmCleanup := func() {
		for _, s := range srcs {
			if s.Kind() != system.SourceLVM {
				continue
			}
			line("if %s is mounted: %s", s.dir, show(umountArgs(s)))
			line("if %s answers: %s", show(lvsArgs(s)), show(lvremoveArgs(s)))
		}
	}

	fmt.Fprintf(&b, "\ndiskyard backup run %s:\n", j.Entry.Name)
	stepf("cleanup-leftovers: undo what a crashed run left")
	lvmCleanup()
	line("remove %s", j.restoreDir())
	stepf("unlock: remove stale locks from the repository")
	line("%s", show(j.restic("unlock")))
	if len(c.Before) > 0 {
		stepf("before")
		for _, h := range c.Before {
			line("%s", show(h))
		}
	}
	for _, s := range srcs {
		if s.Kind() != system.SourceLVM {
			continue
		}
		stepf("snapshot %s, mounted read-only on %s", s.LVMSnapshot, s.dir)
		line("%s", show(lvcreateArgs(s)))
		line("%s", show(lvchangeArgs(s)))
		line("%s", show(mountArgs(s)))
	}
	ssh := j.Exec.Path("ssh")
	if ssh == "" {
		ssh = "ssh"
	}
	for _, s := range srcs {
		if s.Kind() != system.SourcePull {
			continue
		}
		stepf("pull %s into %s", Label(s.JobSource), s.dir)
		_, from := system.SplitPull(s.Pull)
		if s.Pick == "latest" {
			line("%s", show(lsRemoteArgs(s)))
			line("(the last line by name that matches is the newest)")
			dir, _ := path.Split(from)
			line("a directory: %s", show(rsyncArgs(s, dir+"<newest match>/", ssh)))
			line("a file:      %s", show(rsyncArgs(s, dir+"<newest match>", ssh)))
			continue
		}
		line("%s", show(rsyncArgs(s, from, ssh)))
	}
	var guarded []string
	for _, s := range srcs {
		if s.RequireContent {
			guarded = append(guarded, s.dir)
		}
	}
	if len(guarded) > 0 {
		stepf("guard: %s must answer within 30 seconds and not be empty", strings.Join(guarded, ", "))
	}
	stepf("backup")
	line("%s", show(j.backupArgs(host)))
	line("(exit 3, some files unreadable: the snapshot is kept, the run is a warning and counts as failed)")
	if r := c.Retention; r != nil {
		stepf("forget")
		line("%s", show(j.forgetArgs(host)))
		switch r.PruneOn {
		case "":
		case "daily":
			stepf("prune, on every run")
			line("%s", show(j.pruneArgs()))
		default:
			stepf("prune, on runs that start on a %s", r.PruneOn)
			line("%s", show(j.pruneArgs()))
		}
	}
	if len(c.After) > 0 {
		stepf("after (also after a failure, once the before step was reached)")
		for _, h := range c.After {
			line("%s", show(h))
		}
	}
	if hasLVM(srcs) {
		stepf("cleanup (always, also after a failure or a stop)")
		lvmCleanup()
	}
	stepf("heartbeat: %s", j.planHeartbeat(KindBackup, vars, note))

	fmt.Fprintf(&b, "\ndiskyard backup verify %s:\n", j.Entry.Name)
	if v := c.Verify; v != nil {
		n = 0
		stepf("unlock")
		line("%s", show(j.restic("unlock")))
		stepf("check")
		line("%s", show(j.checkArgs()))
		if v.RestoreSample {
			where := ""
			if len(v.SampleUnder) > 0 {
				where = " under " + strings.Join(v.SampleUnder, ", ")
			}
			stepf("sample: one random file of 1 kB to 50 MB%s from the newest snapshot", where)
			line("%s", show(j.lsArgs(host)))
			line("%s", show(j.restoreArgs("<snapshot id>", "<file>")))
			line("then the restored file must be a regular file of the listed size; %s is removed after", j.restoreDir())
		}
		stepf("heartbeat: %s", j.planHeartbeat(KindVerify, vars, note))
	} else {
		b.WriteString("    not configured: add a verify block to the job\n")
	}
	if len(notes) > 0 {
		b.WriteString("\nNotes:\n")
		seen := map[string]bool{}
		for _, n := range notes {
			if !seen[n] {
				seen[n] = true
				fmt.Fprintf(&b, "  - %s\n", n)
			}
		}
	}
	return b.String()
}

// planHeartbeat describes where a run reports, without the URL or token.
func (j *Job) planHeartbeat(kind string, vars map[string]string, note func(string, ...any)) string {
	h := j.cfg().Heartbeat
	if h == nil {
		return "none configured"
	}
	if j.Entry.EnvFile != "" {
		if _, err := target(h, kind, vars); err != nil {
			note("%v", err)
		}
	}
	switch h.Kind {
	case system.HeartbeatGatus:
		ep := h.Endpoint
		if kind == KindVerify {
			if h.VerifyEndpoint == "" {
				return "none (no verify_endpoint)"
			}
			ep = h.VerifyEndpoint
		}
		return fmt.Sprintf("gatus: POST $%s/api/v1/endpoints/%s/external?success=true|false&duration=<seconds>s&error=<why, at most 300 characters>, Authorization: Bearer $%s", h.URLEnv, url.PathEscape(ep), h.TokenEnv)
	case system.HeartbeatHealthchecks:
		v := h.URLEnv
		if kind == KindVerify {
			if h.VerifyURLEnv == "" {
				return "none (no verify_url_env)"
			}
			v = h.VerifyURLEnv
		}
		return fmt.Sprintf("healthchecks: POST $%s on success, POST $%s/fail with the error as the body on failure", v, v)
	case system.HeartbeatUptimeKuma:
		v := h.URLEnv
		if kind == KindVerify {
			if h.VerifyURLEnv == "" {
				return "none (no verify_url_env)"
			}
			v = h.VerifyURLEnv
		}
		return fmt.Sprintf("uptime-kuma: GET $%s?status=up|down&msg=<OK or the error>&ping=<duration in ms>", v)
	}
	return h.Kind
}

// RedactURLPassword hides the password of a URL-style repository, such as
// restic's rest:https://user:secret@host/: "rest:https://user:***@host/".
func RedactURLPassword(repo string) string {
	i := strings.Index(repo, "://")
	if i < 0 {
		return repo
	}
	rest := repo[i+3:]
	end := len(rest)
	if k := strings.IndexAny(rest, "/?#"); k >= 0 {
		end = k
	}
	at := strings.LastIndex(rest[:end], "@")
	if at < 0 {
		return repo
	}
	user, pass, ok := strings.Cut(rest[:at], ":")
	if !ok || pass == "" {
		return repo
	}
	return repo[:i+3] + user + ":***" + rest[at:]
}
