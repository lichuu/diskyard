package jobs_test

import (
	"context"
	"encoding/json"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
)

func TestPullKeyStaysWithItsServer(t *testing.T) {
	_, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	spec := func(host string, port int) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"sshHost": host, "port": port, "remotePath": "/src", "destPath": "/srv/media/in"})
		return b
	}
	if err := st.PutSecret(ctx, jobs.JobSecretName("p1"), []byte("key")); err != nil {
		t.Fatal(err)
	}
	cur := spec("u@nas.example", 0)
	check := func(next json.RawMessage, replaced, admin bool) error {
		return jobs.CheckSecretUse(ctx, st, domain.Job{ID: "p1", Kind: jobs.PullSSHKind, Spec: next}, cur, replaced, admin)
	}
	if check(spec("u@evil.example", 0), false, false) == nil || check(spec("u@nas.example", 2222), false, false) == nil {
		t.Error("the stored key moved to another server")
	}
	for name, err := range map[string]error{
		"default port spelled out": check(spec("u@nas.example", 22), false, false),
		"new key":                  check(spec("u@evil.example", 0), true, false),
		"admin":                    check(spec("u@evil.example", 0), false, true),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
