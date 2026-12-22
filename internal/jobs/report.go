package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// A job of any kind can report how each run ended to an uptime monitor, so
// a run that never happened is noticed as well. Its spec's "report" says
// where; a token is kept with the other secrets.

const (
	reportGatus        = "gatus"
	reportHealthchecks = "healthchecks"
	reportTimeout      = 20 * time.Second
	maxReportError     = 300
)

type jobReport struct {
	// Type is gatus (an external endpoint) or healthchecks (Healthchecks.io
	// and others that take a ping, and /fail for a failure).
	Type string `json:"type"`
	URL  string `json:"url"`
	// HasToken says a token is stored; Diskyard sets it.
	HasToken bool `json:"hasToken,omitempty"`
}

// ReportTokenName is where the token of a job's report is kept.
func ReportTokenName(jobID string) string { return "job:" + jobID + ":report" }

func specReport(spec json.RawMessage) (*jobReport, error) {
	var s struct {
		Report *jobReport `json:"report"`
	}
	if len(spec) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(spec, &s); err != nil {
		return nil, err
	}
	return s.Report, nil
}

func validateReport(spec json.RawMessage) error {
	r, err := specReport(spec)
	if err != nil || r == nil {
		return err
	}
	if r.Type != reportGatus && r.Type != reportHealthchecks {
		return fmt.Errorf("report type must be %s or %s", reportGatus, reportHealthchecks)
	}
	u, err := url.Parse(r.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return errors.New("report url must be an http or https address without a user name")
	}
	return nil
}

// saveReportToken stores the token typed for a job's report and records in
// the spec that there is one. A stored token goes only to the address it was
// given for: another address drops it.
func saveReportToken(ctx context.Context, st store.Secrets, jobID string, cur, next json.RawMessage, token string) (json.RawMessage, error) {
	r, err := specReport(next)
	if err != nil {
		return nil, invalidf("spec must be a JSON object")
	}
	old, _ := specReport(cur)
	if r == nil {
		if token != "" {
			return nil, invalidf("a report token needs a report address")
		}
		if old != nil && old.HasToken {
			return next, st.DeleteSecret(ctx, ReportTokenName(jobID))
		}
		return next, nil
	}
	switch {
	case token != "":
		if err := st.PutSecret(ctx, ReportTokenName(jobID), []byte(token)); err != nil {
			return nil, err
		}
		r.HasToken = true
	case old != nil && old.HasToken && old.URL == r.URL && old.Type == r.Type:
		r.HasToken = true
	default:
		if old != nil && old.HasToken {
			if err := st.DeleteSecret(ctx, ReportTokenName(jobID)); err != nil {
				return nil, err
			}
		}
		r.HasToken = false
	}
	var m map[string]any
	if err := decodeSpec(next, &m); err != nil {
		return nil, err
	}
	m["report"] = r
	return json.Marshal(m)
}

// sendReport tells the job's monitor how a run ended. A monitor that does
// not answer is noted in the run's log and changes nothing else.
func (e *Engine) sendReport(j domain.Job, status, summary string, took time.Duration, logOut io.Writer) {
	r, err := specReport(j.Spec)
	if err != nil || r == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	token := ""
	if r.HasToken {
		b, err := e.store.GetSecret(ctx, ReportTokenName(j.ID))
		if err != nil {
			_, _ = fmt.Fprintf(logOut, "Report not sent: the stored token cannot be read: %v\n", err)
			return
		}
		token = string(b)
	}
	if err := postReport(ctx, *r, token, status == "ok", redactRepo(summary), took); err != nil {
		_, _ = fmt.Fprintf(logOut, "Report not sent: %v\n", err)
	}
}

func postReport(ctx context.Context, r jobReport, token string, ok bool, summary string, took time.Duration) error {
	u, err := url.Parse(r.URL)
	if err != nil {
		return errors.New("the report address is not valid")
	}
	var body io.Reader
	switch r.Type {
	case reportGatus:
		q := u.Query()
		q.Set("success", fmt.Sprint(ok))
		q.Set("duration", fmt.Sprintf("%ds", int(took.Seconds())))
		if !ok {
			q.Set("error", cutText(summary, maxReportError))
		}
		u.RawQuery = q.Encode()
	default:
		if !ok {
			// On the escaped path: a %2F in the address is part of a name.
			u.RawPath = strings.TrimRight(u.EscapedPath(), "/") + "/fail"
			if u.Path, err = url.PathUnescape(u.RawPath); err != nil {
				return errors.New("the report address is not valid")
			}
		}
		body = strings.NewReader(summary)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), body)
	if err != nil {
		return errors.New("the report address is not valid")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return withoutAddress(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s answered HTTP %d", u.Host, resp.StatusCode)
	}
	return nil
}

func cutText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
