package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"diskyard/internal/domain"
)

// Long runs (a backup, a restore, a mirror, a replication, a scrub) answer
// as a stream of JSON lines: the tool's output as it prints it, then one
// last line with the result or the error. The web service shows the output
// while the run goes on instead of only once it ends.
//
// When the caller goes away (the web service stopped or canceled the run),
// the request's context ends and the tool is stopped (see the driver's
// stopGently): a run nobody waits for does not go on.

const streamContentType = "application/x-ndjson"

type streamFrame struct {
	Log    []byte          `json:"log,omitempty"` // bytes as the tool wrote them
	Done   bool            `json:"done,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Busy   bool            `json:"busy,omitempty"` // Error is domain.ErrStorageBusy
}

// streamRun answers a long run: run's output as it comes, then its result.
// A run with a destination (dest, empty for none) waits for the previous
// run to it to end first: after the web service restarts, the run it left
// may still be stopping when the same job starts again.
func (s *Server) streamRun(w http.ResponseWriter, r *http.Request, dest string, run func(logOut io.Writer) (any, error)) {
	w.Header().Set("Content-Type", streamContentType)
	w.WriteHeader(http.StatusOK)
	sw := &streamWriter{enc: json.NewEncoder(w), rc: http.NewResponseController(w)}
	_ = sw.rc.Flush()
	var res any
	release, err := s.dests.take(r.Context(), dest, sw)
	if err == nil {
		// net/http recovers driver panics. Release the destination even
		// then, and before writing the final response to a slow client.
		func() {
			defer release()
			if err = r.Context().Err(); err == nil {
				res, err = run(sw)
			}
		}()
	}
	last := streamFrame{Done: true}
	if err != nil {
		last.Error = err.Error()
		last.Busy = errors.Is(err, domain.ErrStorageBusy)
	} else if res != nil {
		b, merr := json.Marshal(res)
		if merr != nil {
			last.Error = merr.Error()
		}
		last.Result = b
	}
	sw.send(last)
}

// destLocks holds the destinations runs are writing to.
type destLocks struct {
	mu   sync.Mutex
	busy map[string]chan struct{}
}

// take waits until no other run writes to dest, then holds it until
// release is called.
func (l *destLocks) take(ctx context.Context, dest string, logOut io.Writer) (release func(), err error) {
	if dest == "" {
		return func() {}, nil
	}
	told := false
	for {
		l.mu.Lock()
		if l.busy == nil {
			l.busy = map[string]chan struct{}{}
		}
		done, held := l.busy[dest]
		if !held {
			done = make(chan struct{})
			l.busy[dest] = done
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				delete(l.busy, dest)
				l.mu.Unlock()
				close(done)
			}, nil
		}
		l.mu.Unlock()
		if !told {
			// Not dest itself: a repository URL may hold a password.
			_, _ = io.WriteString(logOut, "Waiting for an earlier run to the same destination to end\n")
			told = true
		}
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// streamWriter sends each write as a frame. Tools write from more than one
// goroutine (a send and its receive), so frames are sent one at a time. A
// caller that went away is not an error for the tool: its context ends.
type streamWriter struct {
	mu  sync.Mutex
	enc *json.Encoder
	rc  *http.ResponseController
}

func (s *streamWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		s.send(streamFrame{Log: p})
	}
	return len(p), nil
}

func (s *streamWriter) send(f streamFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enc.Encode(f) == nil {
		_ = s.rc.Flush()
	}
}

// callStream calls a long run, writing its output to logOut as it comes,
// and decodes its result into out.
func (c *Client) callStream(ctx context.Context, path string, in, out any, logOut io.Writer) error {
	resp, err := c.post(ctx, path, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if logOut == nil {
		logOut = io.Discard
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), streamContentType) {
		// An agent from before streaming sends the output with the result.
		var raw json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
			return err
		}
		var withLog struct {
			Log string `json:"log"`
		}
		if json.Unmarshal(raw, &withLog) == nil && withLog.Log != "" {
			_, _ = io.WriteString(logOut, withLog.Log)
		}
		if out != nil {
			return json.Unmarshal(raw, out)
		}
		return nil
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var f streamFrame
		if err := dec.Decode(&f); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return errors.New("diskyardd stopped before the run finished")
			}
			return fmt.Errorf("reading the run's output from diskyardd: %w", err)
		}
		if len(f.Log) > 0 {
			_, _ = logOut.Write(f.Log)
		}
		if !f.Done {
			continue
		}
		if f.Error != "" {
			return rpcError{Error: f.Error, Busy: f.Busy}.asError()
		}
		if out == nil {
			return nil
		}
		if len(f.Result) == 0 || bytes.Equal(f.Result, []byte("null")) {
			return errors.New("diskyardd ended the run without a result")
		}
		return json.Unmarshal(f.Result, out)
	}
}
