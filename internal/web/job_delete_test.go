package web_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

type blockedJob struct {
	started chan context.Context
	release chan struct{}
}

func (*blockedJob) Kind() string                   { return "test.delete" }
func (*blockedJob) Validate(json.RawMessage) error { return nil }
func (b *blockedJob) Run(ctx context.Context, _ string, _ json.RawMessage, _ io.Writer) (string, error) {
	b.started <- ctx
	select {
	case <-b.release:
		return "ok", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestRefusedDeleteKeepsRunningJob(t *testing.T) {
	srv, _ := newTestServer(t, false)
	c := setupAdmin(t, srv)
	ctx := t.Context()
	d := &blockedJob{make(chan context.Context, 1), make(chan struct{})}
	defer close(d.release)
	srv.Jobs.Register(d)
	j := domain.Job{ID: "managed", Name: "managed", Kind: d.Kind(), Enabled: true, Spec: json.RawMessage(`{}`)}
	if err := srv.Store.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	if err := srv.Store.SetDeclarativeLock(ctx, &store.DeclarativeLock{Source: "test", Jobs: []string{j.ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Jobs.Trigger(ctx, j.ID, "manual"); err != nil {
		t.Fatal(err)
	}
	var running context.Context
	select {
	case running = <-d.started:
	case <-time.After(3 * time.Second):
		t.Fatal("driver did not start")
	}
	rec := doJSON(srv.Handler(), "DELETE", "/api/v1/jobs/"+j.ID, nil, c, "")
	if running.Err() != nil || rec.Code != http.StatusConflict {
		t.Fatalf("refused delete: status %d, running context %v", rec.Code, running.Err())
	}
	if err := srv.Store.SetDeclarativeLock(ctx, nil); err != nil {
		t.Fatal(err)
	}
	rec = doJSON(srv.Handler(), "DELETE", "/api/v1/jobs/"+j.ID, nil, c, "")
	if running.Err() == nil || rec.Code != http.StatusOK {
		t.Fatalf("allowed delete: status %d, running context %v", rec.Code, running.Err())
	}
}
