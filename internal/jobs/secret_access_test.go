package jobs_test

import (
	"context"
	"encoding/json"
	"strings"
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

// A job reads its spec with encoding/json, which takes keys in any case. What
// a reader sees must hide the same addresses.
func TestRedactJobHidesAddressesHoweverTheyAreWritten(t *testing.T) {
	for name, spec := range map[string]string{
		"as documented":    `{"repo":"rest:https://bob:k3y@b.example/","pingUrl":"https://p.example/k3y","report":{"url":"https://r.example/k3y"}}`,
		"@ in a password":  `{"repo":"rest:https://bob:x@k3y@b.example/"}`,
		"/ in a password":  `{"repo":"rest:https://bob:x/k3y@b.example/"}`,
		"other case":       `{"Repo":"rest:https://bob:k3y@b.example/","PINGURL":"https://p.example/k3y","Report":{"URL":"https://r.example/k3y"}}`,
		"both cases":       `{"pingUrl":"https://p.example/k3y","pingurl":"https://p.example/k3y"}`,
		"a key twice":      `{"pingUrl":"https://p.example/k3y","pingUrl":""}`,
		"a huge number":    `{"pingUrl":"https://p.example/k3y","n":1e700}`,
		"cut off":          `{"pingUrl":"https://p.example/k3y"`,
		"not an object":    `["https://p.example/k3y"]`,
		"empty":            ``,
		"more behind it":   `{"pingUrl":""}{"pingUrl":"https://p.example/k3y"}`,
		"report is a list": `{"pingUrl":"https://p.example/k3y","report":[]}`,
	} {
		got := jobs.RedactJob(domain.Job{Spec: json.RawMessage(spec)}).Spec
		if !json.Valid(got) || strings.Contains(string(got), "k3y") {
			t.Errorf("%s: a reader sees %s", name, got)
		}
	}
	for _, spec := range []string{`{"keep":12345678901234567890,"paths":["/srv/a"],"repo":"/mnt/repo"}`, `null`} {
		if got := string(jobs.RedactJob(domain.Job{Spec: json.RawMessage(spec)}).Spec); got != spec {
			t.Errorf("%s became %s", spec, got)
		}
	}
}
