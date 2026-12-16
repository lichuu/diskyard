package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// secretDest names where a job sends its stored password or key: the
// repository and the tool that opens it, or the SSH server.
func secretDest(kind string, spec json.RawMessage) string {
	if kind == PullSSHKind {
		var s PullSSHSpec
		if json.Unmarshal(spec, &s) != nil {
			return ""
		}
		if s.Port == 0 {
			s.Port = defaultSSHPort
		}
		return fmt.Sprintf("ssh %s %d", strings.TrimSpace(s.SSHHost), s.Port)
	}
	tool, repo := JobRepo(kind, spec)
	return tool + " " + repo
}

// CheckSecretUse refuses a change by someone who is not an admin that would
// hand a stored password or key to a server it was not given for: naming
// another job's secret, or pointing this job's own at another address
// without typing it again. cur is the stored spec (nil for a new job);
// replaced says the change brings a new secret or clears the stored one.
func CheckSecretUse(ctx context.Context, st *store.Store, j domain.Job, cur json.RawMessage, replaced, admin bool) error {
	if admin {
		return nil
	}
	dest := secretDest(j.Kind, j.Spec)
	moved := cur != nil && secretDest(j.Kind, cur) != dest
	name := specField(j.Spec, "secretName")
	if moved && !replaced {
		// A run looks for the job's own secret even when the spec names none.
		_, err := st.GetSecret(ctx, JobSecretName(j.ID))
		if err == nil || name != "" && name == specField(cur, "secretName") {
			return &AdminOnlyError{Msg: "type the password or key again: the stored one is only sent to the address it was given for"}
		}
	}
	if name == "" || name == JobSecretName(j.ID) || !moved && cur != nil && name == specField(cur, "secretName") {
		return nil
	}
	if tool, repo := JobRepo(j.Kind, j.Spec); tool == "restic" && name == "restic:"+repo {
		return nil
	}
	// Another job's secret may be shared by a job that opens the same
	// repository.
	all, err := st.ListJobs(ctx)
	if err != nil {
		return err
	}
	for _, o := range all {
		if o.ID != j.ID && specField(o.Spec, "secretName") == name && secretDest(o.Kind, o.Spec) == dest {
			return nil
		}
	}
	return &AdminOnlyError{Msg: "only an admin can have a job use another job's stored password or key"}
}

// RedactJob returns j as someone who may not change jobs sees it: without
// the credentials its addresses can hold (a password in a repository URL, the
// key in a ping or report address).
func RedactJob(j domain.Job) domain.Job {
	var m map[string]any
	if json.Unmarshal(j.Spec, &m) != nil || m == nil {
		return j
	}
	changed := false
	if repo, ok := m["repo"].(string); ok && redactRepo(repo) != repo {
		m["repo"], changed = redactRepo(repo), true
	}
	if ping, ok := m["pingUrl"].(string); ok && ping != "" {
		m["pingUrl"], changed = redactAddress(ping), true
	}
	if r, ok := m["report"].(map[string]any); ok {
		if u, ok := r["url"].(string); ok && u != "" {
			r["url"], changed = redactAddress(u), true
		}
	}
	if !changed {
		return j
	}
	if b, err := json.Marshal(m); err == nil {
		j.Spec = b
	}
	return j
}

// RedactJobs is RedactJob on a list.
func RedactJobs(list []domain.Job) []domain.Job {
	out := make([]domain.Job, len(list))
	for i, j := range list {
		out[i] = RedactJob(j)
	}
	return out
}
