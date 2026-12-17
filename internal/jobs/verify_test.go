package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func TestBackupVerifyValidate(t *testing.T) {
	drv := &backupVerifyDriver{}
	eng := NewEngine(nil, driver.NewMock(), nil)

	cases := []struct {
		name    string
		spec    string
		wantErr bool
	}{
		{
			name:    "valid_minimal_defaults",
			spec:    `{"repo":"s3:s3.amazonaws.com/nas-backup"}`,
			wantErr: false,
		},
		{
			name:    "valid_full_spec",
			spec:    `{"repo":"/mnt/offsite/restic","readDataSubset":"10%","verifyRandomFile":true,"maxSampleMB":25,"pingUrl":"https://hc-ping.com/12345678-abcd"}`,
			wantErr: false,
		},
		{
			name:    "valid_fraction_subset_and_disabled_random_file",
			spec:    `{"repo":"rest:http://backup.local:8000/nas","readDataSubset":"1/5","verifyRandomFile":false}`,
			wantErr: false,
		},
		{
			name:    "valid_byte_unit_subset",
			spec:    `{"repo":"/mnt/repo","readDataSubset":"512M"}`,
			wantErr: false,
		},
		{
			name:    "invalid_unlimited_subset",
			spec:    `{"repo":"/mnt/repo","readDataSubset":"unlimited"}`,
			wantErr: true,
		},
		{
			name:    "invalid_zero_group_subset",
			spec:    `{"repo":"/mnt/repo","readDataSubset":"0/5"}`,
			wantErr: true,
		},
		{
			name:    "invalid_group_exceeds_total_subset",
			spec:    `{"repo":"/mnt/repo","readDataSubset":"6/5"}`,
			wantErr: true,
		},
		{
			name:    "invalid_percent_over_100_subset",
			spec:    `{"repo":"/mnt/repo","readDataSubset":"150%"}`,
			wantErr: true,
		},
		{
			name:    "invalid_zero_percent_subset",
			spec:    `{"repo":"/mnt/repo","readDataSubset":"0%"}`,
			wantErr: true,
		},
		{
			name:    "valid_job_secret_name",
			spec:    `{"repo":"/mnt/repo","secretName":"job:abc:secret"}`,
			wantErr: false,
		},
		{
			name:    "foreign_secret_name_rejected",
			spec:    `{"repo":"/mnt/repo","secretName":"oidc_client_secret"}`,
			wantErr: true,
		},
		{
			name:    "empty_repo",
			spec:    `{"repo":""}`,
			wantErr: true,
		},
		{
			name:    "leading_dash_repo",
			spec:    `{"repo":"--option=evil"}`,
			wantErr: true,
		},
		{
			name:    "control_char_repo",
			spec:    `{"repo":"/mnt/repo\n--extra"}`,
			wantErr: true,
		},
		{
			name:    "invalid_read_data_subset_flag",
			spec:    `{"repo":"/mnt/repo","readDataSubset":"--evil"}`,
			wantErr: true,
		},
		{
			name:    "invalid_read_data_subset_text",
			spec:    `{"repo":"/mnt/repo","readDataSubset":"half"}`,
			wantErr: true,
		},
		{
			name:    "read_data_subset_size_without_unit",
			spec:    `{"repo":"/mnt/repo","readDataSubset":"500"}`,
			wantErr: true,
		},
		{
			name:    "negative_max_sample_mb",
			spec:    `{"repo":"/mnt/repo","maxSampleMB":-1}`,
			wantErr: true,
		},
		{
			name:    "invalid_ping_url_scheme",
			spec:    `{"repo":"/mnt/repo","pingUrl":"ftp://example.com/ping"}`,
			wantErr: true,
		},
		{
			name:    "invalid_ping_url_no_host",
			spec:    `{"repo":"/mnt/repo","pingUrl":"https:///nohost"}`,
			wantErr: true,
		},
		{
			name:    "malformed_json",
			spec:    `{"repo":`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := drv.Validate(json.RawMessage(tc.spec))
			if tc.wantErr && err == nil {
				t.Fatalf("Validate(%s): expected error, got nil", tc.spec)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Validate(%s): unexpected error: %v", tc.spec, err)
			}
			engErr := eng.ValidateJob(domain.Job{
				Name:     "verify-" + tc.name,
				Kind:     "backup.verify",
				Schedule: "0 4 * * 0",
				Spec:     json.RawMessage(tc.spec),
			})
			if tc.wantErr && engErr == nil {
				t.Fatalf("Engine.ValidateJob(%s): expected error, got nil", tc.spec)
			}
			if !tc.wantErr && engErr != nil {
				t.Fatalf("Engine.ValidateJob(%s): unexpected error: %v", tc.spec, engErr)
			}
		})
	}
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestRedactRepo(t *testing.T) {
	cases := map[string]string{
		"rest:https://alice:hunter2@backup.local:8000/nas": "rest:https://***@backup.local:8000/nas",
		"s3:s3.amazonaws.com/bucket":                       "s3:s3.amazonaws.com/bucket",
		"/mnt/repo":                                        "/mnt/repo",
	}
	for in, want := range cases {
		if got := redactRepo(in); got != want {
			t.Fatalf("redactRepo(%q) = %q, want %q", in, got, want)
		}
	}
}

// verifyHostSpy is the mock host plus a record of the verification the
// root agent was asked to run.
type verifyHostSpy struct {
	*driver.MockHost
	mu               sync.Mutex
	repo, pw, subset string
	engine           string
	random           bool
	maxMB, calls     int
	log, summary     string
	err              error
}

func (h *verifyHostSpy) VerifyResticBackup(_ context.Context, repo string, creds domain.RepoCredentials, engine, subset string, random bool, maxMB int, logOut io.Writer) (string, error) {
	password := creds.Password
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	h.repo, h.pw, h.subset, h.random, h.maxMB, h.engine = repo, password, subset, random, maxMB, engine
	_, _ = io.WriteString(logOut, h.log)
	return h.summary, h.err
}

func TestBackupVerifyDelegatesToHost(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	const secret = "host-verify-secret-77"
	if err := st.PutSecret(ctx, "job:hv1:secret", []byte(secret)); err != nil {
		t.Fatal(err)
	}
	var pingMu sync.Mutex
	var pings, bodies []string
	pingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		pingMu.Lock()
		pings, bodies = append(pings, r.URL.Path), append(bodies, string(body))
		pingMu.Unlock()
	}))
	defer pingSrv.Close()

	t.Run("success_runs_on_host", func(t *testing.T) {
		host := &verifyHostSpy{MockHost: driver.NewMock(), log: "no errors were found\n",
			summary: "Verified repo integrity + test-restored /srv/a.txt (3 bytes, sha256:abcdefabcdef)"}
		drv := &backupVerifyDriver{store: st, host: host, httpClient: pingSrv.Client()}
		var logBuf bytes.Buffer
		sum, err := drv.Run(ctx, "hv1", json.RawMessage(`{"repo":"/srv/backups/restic","readDataSubset":"2/7","maxSampleMB":7,"pingUrl":"`+pingSrv.URL+`/ok"}`), &logBuf)
		if err != nil || sum != host.summary {
			t.Fatalf("Run = %q, %v", sum, err)
		}
		if host.calls != 1 || host.repo != "/srv/backups/restic" || host.pw != secret || host.subset != "2/7" || !host.random || host.maxMB != 7 {
			t.Fatalf("host got %+v", host)
		}
		if !strings.Contains(logBuf.String(), "no errors were found") {
			t.Fatalf("host log missing from job log: %s", logBuf.String())
		}
		pingMu.Lock()
		defer pingMu.Unlock()
		if !slices.Equal(pings, []string{"/ok"}) || bodies[0] != host.summary {
			t.Fatalf("pings=%v bodies=%v", pings, bodies)
		}
	})

	t.Run("defaults_reach_host", func(t *testing.T) {
		host := &verifyHostSpy{MockHost: driver.NewMock(), summary: "Verified repo integrity"}
		drv := &backupVerifyDriver{store: st, host: host}
		if _, err := drv.Run(ctx, "hv1", json.RawMessage(`{"repo":"s3:h/b","verifyRandomFile":false}`), io.Discard); err != nil {
			t.Fatal(err)
		}
		if host.random || host.maxMB != defaultVerifyMaxSampleMB || host.engine != "" {
			t.Fatalf("host got random=%v maxMB=%d engine=%q", host.random, host.maxMB, host.engine)
		}
	})

	t.Run("rustic_engine_reaches_host", func(t *testing.T) {
		host := &verifyHostSpy{MockHost: driver.NewMock(), err: errors.New("check failed")}
		drv := &backupVerifyDriver{store: st, host: host}
		var logBuf bytes.Buffer
		_, err := drv.Run(ctx, "hv1", json.RawMessage(`{"repo":"/srv/backups/restic","engine":"rustic"}`), &logBuf)
		if host.engine != "rustic" || err == nil || err.Error() != "rustic verification failed: check failed" {
			t.Fatalf("host got engine %q, run: %v", host.engine, err)
		}
		if !strings.HasPrefix(logBuf.String(), "Running rustic integrity check on /srv/backups/restic\n") ||
			!strings.Contains(logBuf.String(), "Rustic verification failed: check failed") {
			t.Fatalf("log:\n%s", logBuf.String())
		}
		for _, spec := range []string{`{"repo":"/r","engine":"borg"}`, `{"repo":"/r","engine":"Rustic"}`, `{"repo":"/r","engine":" rustic"}`} {
			if err := drv.Validate(json.RawMessage(spec)); err == nil {
				t.Errorf("%s was accepted", spec)
			}
		}
		for _, spec := range []string{`{"repo":"/r"}`, `{"repo":"/r","engine":"restic"}`, `{"repo":"/r","engine":"rustic"}`} {
			if err := drv.Validate(json.RawMessage(spec)); err != nil {
				t.Errorf("%s: %v", spec, err)
			}
		}
	})

	t.Run("failure_redacts_and_pings_fail", func(t *testing.T) {
		pingMu.Lock()
		pings, bodies = nil, nil
		pingMu.Unlock()
		host := &verifyHostSpy{MockHost: driver.NewMock(),
			log: "Fatal: wrong password " + secret + " for rest:https://bob:hunter2@b.local/\n",
			err: errors.New("restic check failed: exit status 1: " + secret + " rest:https://bob:hunter2@b.local/")}
		drv := &backupVerifyDriver{store: st, host: host, httpClient: pingSrv.Client()}
		var logBuf bytes.Buffer
		_, err := drv.Run(ctx, "hv1", json.RawMessage(`{"repo":"rest:https://bob:hunter2@b.local/","pingUrl":"`+pingSrv.URL+`/hc"}`), &logBuf)
		if err == nil || !strings.Contains(err.Error(), "restic verification failed") {
			t.Fatalf("want failure, got %v", err)
		}
		pingMu.Lock()
		defer pingMu.Unlock()
		for _, text := range append([]string{err.Error(), logBuf.String()}, bodies...) {
			if strings.Contains(text, secret) || strings.Contains(text, "hunter2") {
				t.Fatalf("secret leaked: %s", text)
			}
		}
		if !slices.Equal(pings, []string{"/hc/fail"}) {
			t.Fatalf("want fail ping, got %v", pings)
		}
	})

	t.Run("repository_password_reaches_host_and_is_redacted", func(t *testing.T) {
		const repoSecret = "repo-fallback-secret-42"
		if err := st.PutSecret(ctx, "restic:/mnt/backup-repo", []byte(repoSecret)); err != nil {
			t.Fatal(err)
		}
		host := &verifyHostSpy{MockHost: driver.NewMock(), log: "pack damaged (" + repoSecret + ")\n",
			err: errors.New("exit status 1: " + repoSecret)}
		drv := &backupVerifyDriver{store: st, host: host}
		var logBuf bytes.Buffer
		_, err := drv.Run(ctx, "other-job", json.RawMessage(`{"repo":"/mnt/backup-repo"}`), &logBuf)
		if err == nil || host.pw != repoSecret {
			t.Fatalf("want a failure with the restic:<repo> password, got %v, password %q", err, host.pw)
		}
		if strings.Contains(err.Error(), repoSecret) || strings.Contains(logBuf.String(), repoSecret) {
			t.Fatalf("secret leaked: %v / %s", err, logBuf.String())
		}
	})

	t.Run("engine_wires_host_into_verify", func(t *testing.T) {
		host := &verifyHostSpy{MockHost: driver.NewMock(), summary: "Verified repo integrity"}
		eng := NewEngine(st, host, nil)
		job := domain.Job{ID: "hv-eng", Name: "verify via agent", Kind: "backup.verify", Enabled: true,
			Spec: json.RawMessage(`{"repo":"/srv/backups/restic","verifyRandomFile":false}`)}
		if err := st.UpsertJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		run, err := eng.Trigger(ctx, job.ID, "manual")
		if err != nil {
			t.Fatal(err)
		}
		fin := waitJobRun(t, st, job.ID, run.ID)
		if fin.Status != "ok" || fin.Summary != "Verified repo integrity" {
			t.Fatalf("run = %+v", fin)
		}
		host.mu.Lock()
		defer host.mu.Unlock()
		if host.calls != 1 {
			t.Fatalf("engine's backup.verify did not go through the host (calls=%d)", host.calls)
		}
	})
}

func waitJobRun(t *testing.T, st *store.Store, jobID, runID string) domain.JobRun {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runs, _ := st.ListJobRuns(context.Background(), jobID, 5)
		for _, r := range runs {
			if r.ID == runID && r.Status != "running" {
				return r
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job run %s did not finish", runID)
	return domain.JobRun{}
}
