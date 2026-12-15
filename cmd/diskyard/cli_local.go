package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"sync"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

// localTransport serves the command line's API requests in this process,
// through the same routes the web console uses (web.Server.LocalHandler):
// same validation, same refusals (declarative lock, migration guard), same
// audit log, with the entry's actor marked as the command line. The database
// and agent are opened on the first request and kept for the process.
type localTransport struct {
	op   cliOpener
	once sync.Once
	h    http.Handler
	st   *store.Store
	eng  *jobs.Engine
	err  error
}

var (
	localTransportsMu sync.Mutex
	localTransports   []*localTransport
)

func newLocalTransport(op cliOpener) *localTransport {
	t := &localTransport{op: op}
	localTransportsMu.Lock()
	localTransports = append(localTransports, t)
	localTransportsMu.Unlock()
	return t
}

// closeLocalTransports waits for jobs started in this process and closes the
// databases the command line opened.
func closeLocalTransports() {
	localTransportsMu.Lock()
	defer localTransportsMu.Unlock()
	for _, t := range localTransports {
		if t.st != nil {
			_ = t.st.Close()
		}
	}
	localTransports = nil
}

// cliActor names the person running the command line in the audit log, as
// V1 did ("via cli"): the sudo caller when there is one.
func cliActor() string {
	name := os.Getenv("SUDO_USER")
	if name == "" {
		if u, err := user.Current(); err == nil {
			name = u.Username
		}
	}
	if name == "" {
		name = "unknown"
	}
	return "cli:" + name
}

func cliPrincipal() auth.Principal {
	return auth.Principal{Actor: cliActor(), Role: "admin", AuthMethod: "cli"}
}

func (t *localTransport) open() {
	st, host, err := t.op.openAll()
	if err != nil {
		t.err = err
		return
	}
	host = web.JudgeAcknowledgedErrors(host, st)
	ev := web.NewEventBroker()
	t.st = st
	t.eng = jobs.NewEngine(st, host, ev.Publish)
	srv := web.NewServer(st, host, auth.NewManager(st), t.eng, alerts.NewEngine(st, host, ev.Publish), metrics.NewCollector(st, host, false), ev, version, "cli", false)
	t.h = srv.LocalHandler(cliPrincipal())
}

func (t *localTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.once.Do(t.open)
	if t.err != nil {
		return nil, t.err
	}
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

// localClient is an API client served in this process.
func (t *localTransport) client() *apiClient {
	return &apiClient{baseURL: "http://diskyard.local", local: true, http: &http.Client{Transport: t}}
}
