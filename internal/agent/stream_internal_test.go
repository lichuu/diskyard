package agent

import (
	"context"
	"io"
	"net/http/httptest"
	"testing"
	"time"
)

func TestStreamRunReleasesDestinationOnPanic(t *testing.T) {
	var s Server
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected a panic from the driver")
			}
		}()
		s.streamRun(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), "repo", func(io.Writer) (any, error) {
			panic("driver failed")
		})
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release, err := s.dests.take(ctx, "repo", io.Discard)
	if err != nil {
		t.Fatalf("the failed request left the repository busy: %v", err)
	}
	release()
}

func TestStreamRunSkipsCanceledRequests(t *testing.T) {
	for _, dest := range []string{"", "repo"} {
		var s Server
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		req := httptest.NewRequest("POST", "/", nil).WithContext(ctx)
		s.streamRun(httptest.NewRecorder(), req, dest, func(io.Writer) (any, error) {
			t.Errorf("started a canceled run for %q", dest)
			return nil, nil
		})
	}
}
