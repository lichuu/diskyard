package jobs

import (
	"bytes"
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
// key in a ping or report address). A spec that cannot be read is left out.
func RedactJob(j domain.Job) domain.Job {
	var m map[string]any
	// Numbers stay as they were written: one that no float64 holds would
	// otherwise fail the decode.
	dec := json.NewDecoder(bytes.NewReader(j.Spec))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		j.Spec = json.RawMessage("{}")
		return j
	}
	if m == nil {
		return j
	}
	redactField(m, "repo", domain.HideRepoLogin)
	redactField(m, "pingUrl", redactAddress)
	for k, v := range m {
		if r, ok := v.(map[string]any); ok && strings.EqualFold(k, "report") {
			redactField(r, "url", redactAddress)
		}
	}
	// Written again even when nothing was hidden: a key given twice keeps
	// only the value that was looked at.
	b, err := json.Marshal(m)
	if err != nil {
		b = []byte("{}")
	}
	j.Spec = b
	return j
}

// redactField hides the field name of m, in any case: a job reads its spec
// with encoding/json, which takes "PingURL" for pingUrl.
func redactField(m map[string]any, name string, hide func(string) string) {
	for k, v := range m {
		if s, ok := v.(string); ok && s != "" && strings.EqualFold(k, name) {
			m[k] = hide(s)
		}
	}
}

// RedactJobs is RedactJob on a list.
func RedactJobs(list []domain.Job) []domain.Job {
	out := make([]domain.Job, len(list))
	for i, j := range list {
		out[i] = RedactJob(j)
	}
	return out
}
