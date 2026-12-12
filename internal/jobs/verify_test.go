package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestPickRandomVerifyFile(t *testing.T) {
	lsOutput := strings.Join([]string{
		`{"message_type":"snapshot","time":"2026-06-15T02:00:00Z","paths":["/srv/media"],"id":"abcdef0123456789"}`,
		`{"name":"media","type":"dir","path":"/srv/media","size":0,"struct_type":"node"}`,
		`{"name":"huge.mkv","type":"file","path":"/srv/media/huge.mkv","size":60000000,"struct_type":"node"}`,
		`{"name":"link","type":"symlink","path":"/srv/media/link","size":12,"struct_type":"node"}`,
		`{"name":"escape","type":"file","path":"/srv/media/../etc/passwd","size":100,"struct_type":"node"}`,
		`{"name":"notes.txt","type":"file","path":"/srv/media/notes.txt","size":1024,"struct_type":"node"}`,
		`{"name":"exact.bin","type":"file","path":"/srv/media/exact.bin","size":52428800,"struct_type":"node"}`,
	}, "\n")

	const cap50MB int64 = 50 * 1024 * 1024

	t.Run("selects_eligible_and_respects_size_cap", func(t *testing.T) {
		got0, ok, err := pickRandomVerifyFile([]byte(lsOutput), cap50MB, func(n int) int {
			if n != 2 {
				t.Errorf("expected 2 eligible files, got %d", n)
			}
			return 0
		})
		if err != nil || !ok {
			t.Fatalf("pick 0: ok=%v err=%v", ok, err)
		}
		if got0.Path != "/srv/media/notes.txt" || got0.Size != 1024 {
			t.Fatalf("unexpected candidate 0: %+v", got0)
		}

		got1, ok, err := pickRandomVerifyFile([]byte(lsOutput), cap50MB, func(n int) int { return 1 })
		if err != nil || !ok {
			t.Fatalf("pick 1: ok=%v err=%v", ok, err)
		}
		if got1.Path != "/srv/media/exact.bin" || got1.Size != cap50MB {
			t.Fatalf("unexpected candidate 1: %+v", got1)
		}
	})

	t.Run("all_files_exceed_cap", func(t *testing.T) {
		_, ok, err := pickRandomVerifyFile([]byte(lsOutput), 512, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok {
			t.Fatal("expected no eligible files under 512 bytes")
		}
	})

	t.Run("malformed_ndjson", func(t *testing.T) {
		if _, _, err := pickRandomVerifyFile([]byte("{\"type\":\"file\"}\nnot-json\n"), cap50MB, nil); err == nil {
			t.Fatal("expected error for malformed NDJSON")
		}
	})
}

func TestBackupVerifyDriverRun(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	const repoSecret = "ultra-secret-restic-passphrase-99"
	if err := st.PutSecret(ctx, "job:verify1:secret", []byte(repoSecret)); err != nil {
		t.Fatalf("put job secret: %v", err)
	}
	const backupRepoSecret = "repo-fallback-secret-42"
	if err := st.PutSecret(ctx, "restic:/mnt/backup-repo", []byte(backupRepoSecret)); err != nil {
		t.Fatalf("put restic repo secret: %v", err)
	}

	var pingMu sync.Mutex
	var pingPaths []string
	var pingBodies []string
	pingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		pingMu.Lock()
		pingPaths = append(pingPaths, r.URL.Path)
		pingBodies = append(pingBodies, string(body))
		pingMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer pingSrv.Close()

	resetPings := func() {
		pingMu.Lock()
		pingPaths = nil
		pingBodies = nil
		pingMu.Unlock()
	}
	getPings := func() ([]string, []string) {
		pingMu.Lock()
		defer pingMu.Unlock()
		return slices.Clone(pingPaths), slices.Clone(pingBodies)
	}

	t.Run("check_and_random_file_restore_with_sha256_cleanup_and_ping", func(t *testing.T) {
		resetPings()
		sampleContent := []byte("diskyard restic verify sample file contents\n")
		wantHash := sha256.Sum256(sampleContent)
		wantPrefix := hex.EncodeToString(wantHash[:])[:12]

		var createdTmpDir string
		var calls [][]string
		var envs [][]string

		drv := &backupVerifyDriver{
			store:      st,
			httpClient: pingSrv.Client(),
			randFn:     func(n int) int { return 0 },
			mkTempDir: func() (string, error) {
				d, err := os.MkdirTemp("", "diskyard-verify-test-*")
				createdTmpDir = d
				return d, err
			},
			runCmd: func(_ context.Context, binary string, args []string, extraEnv []string) ([]byte, error) {
				if binary != "restic" {
					t.Fatalf("expected restic binary, got %q", binary)
				}
				calls = append(calls, slices.Clone(args))
				envs = append(envs, slices.Clone(extraEnv))

				switch args[0] {
				case "check":
					return []byte("no errors were found"), nil
				case "ls":
					return []byte(
						`{"message_type":"snapshot","id":"11223344"}` + "\n" +
							`{"type":"file","path":"/srv/photos/family.txt","size":` + jsonInt(len(sampleContent)) + `}` + "\n" +
							`{"type":"file","path":"/srv/photos/huge.iso","size":999999999}` + "\n",
					), nil
				case "restore":
					targetIdx := slices.Index(args, "--target")
					if targetIdx < 0 || targetIdx+1 >= len(args) {
						return nil, errors.New("missing --target")
					}
					targetDir := args[targetIdx+1]
					dest := filepath.Join(targetDir, "srv", "photos", "family.txt")
					if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
						return nil, err
					}
					if err := os.WriteFile(dest, sampleContent, 0o600); err != nil {
						return nil, err
					}
					return []byte("restored 1 file"), nil
				default:
					return nil, errors.New("unexpected restic subcommand: " + args[0])
				}
			},
		}

		var logBuf bytes.Buffer
		spec := json.RawMessage(`{"repo":"s3:backups.example.com/nas","readDataSubset":"5%","maxSampleMB":10,"pingUrl":"` + pingSrv.URL + `/check-uuid"}`)
		sum, err := drv.Run(ctx, "verify1", spec, &logBuf)
		if err != nil {
			t.Fatalf("Run verify: %v", err)
		}

		wantSummary := "Verified repo integrity + test-restored /srv/photos/family.txt (44 bytes, sha256:" + wantPrefix + ")"
		if sum != wantSummary {
			t.Fatalf("summary = %q, want %q", sum, wantSummary)
		}

		if len(calls) != 3 {
			t.Fatalf("expected 3 restic calls (check, ls, restore), got %d: %v", len(calls), calls)
		}
		if !slices.Equal(calls[0], []string{"check", "--read-data-subset=5%"}) {
			t.Fatalf("unexpected check args: %v", calls[0])
		}
		if !slices.Equal(calls[1], []string{"ls", "--json", "latest"}) {
			t.Fatalf("unexpected ls args: %v", calls[1])
		}
		if calls[2][0] != "restore" || calls[2][1] != "latest" || !slices.Contains(calls[2], "--verify") || !slices.Contains(calls[2], "--include") || !slices.Contains(calls[2], "/srv/photos/family.txt") {
			t.Fatalf("unexpected restore args: %v", calls[2])
		}

		for i, env := range envs {
			if !slices.Contains(env, "RESTIC_REPOSITORY=s3:backups.example.com/nas") {
				t.Fatalf("call %d missing RESTIC_REPOSITORY: %v", i, env)
			}
			if !slices.Contains(env, "RESTIC_PASSWORD="+repoSecret) {
				t.Fatalf("call %d missing RESTIC_PASSWORD: %v", i, env)
			}
		}

		// Temp directory must be removed after Run returns.
		if createdTmpDir == "" {
			t.Fatal("expected temp dir to be created")
		}
		if _, err := os.Stat(createdTmpDir); !os.IsNotExist(err) {
			t.Fatalf("temp dir %s was not cleaned up (stat err=%v)", createdTmpDir, err)
		}

		// Secret must NEVER appear in logs or ping payloads.
		if strings.Contains(logBuf.String(), repoSecret) {
			t.Fatalf("secret leaked into verify logs: %s", logBuf.String())
		}
		paths, bodies := getPings()
		if !slices.Equal(paths, []string{"/check-uuid"}) {
			t.Fatalf("expected success ping to /check-uuid, got %v", paths)
		}
		if len(bodies) != 1 || bodies[0] != wantSummary {
			t.Fatalf("unexpected ping body: %v", bodies)
		}
		if strings.Contains(bodies[0], repoSecret) {
			t.Fatalf("secret leaked into ping body: %s", bodies[0])
		}
	})

	t.Run("check_failure_pings_fail_url_and_redacts_secret", func(t *testing.T) {
		resetPings()
		drv := &backupVerifyDriver{
			store:      st,
			httpClient: pingSrv.Client(),
			runCmd: func(_ context.Context, _ string, args []string, extraEnv []string) ([]byte, error) {
				if !slices.Contains(extraEnv, "RESTIC_PASSWORD="+backupRepoSecret) {
					t.Fatalf("expected restic:<repo> fallback secret in env, got %v", extraEnv)
				}
				return []byte("pack damaged (" + backupRepoSecret + ")"), errors.New("exit status 1: " + backupRepoSecret)
			},
		}

		var logBuf bytes.Buffer
		spec := json.RawMessage(`{"repo":"/mnt/backup-repo","pingUrl":"` + pingSrv.URL + `/hc/abc/"}`)
		_, err := drv.Run(ctx, "other-job", spec, &logBuf)
		if err == nil {
			t.Fatal("expected error on restic check failure")
		}
		if strings.Contains(err.Error(), backupRepoSecret) {
			t.Fatalf("secret leaked into returned error: %v", err)
		}
		if strings.Contains(logBuf.String(), backupRepoSecret) {
			t.Fatalf("secret leaked into logs: %s", logBuf.String())
		}
		paths, bodies := getPings()
		if !slices.Equal(paths, []string{"/hc/abc/fail"}) {
			t.Fatalf("expected fail ping to /hc/abc/fail, got %v", paths)
		}
		if len(bodies) != 1 || strings.Contains(bodies[0], backupRepoSecret) {
			t.Fatalf("secret leaked into fail ping body: %v", bodies)
		}
	})

	t.Run("restore_missing_file_cleans_up_temp_dir_and_pings_fail", func(t *testing.T) {
		resetPings()
		var createdTmpDir string
		drv := &backupVerifyDriver{
			store:      st,
			httpClient: pingSrv.Client(),
			randFn:     func(int) int { return 0 },
			mkTempDir: func() (string, error) {
				d, err := os.MkdirTemp("", "diskyard-verify-fail-*")
				createdTmpDir = d
				return d, err
			},
			runCmd: func(_ context.Context, _ string, args []string, _ []string) ([]byte, error) {
				switch args[0] {
				case "check":
					return []byte("ok"), nil
				case "ls":
					return []byte(`{"type":"file","path":"/srv/docs/a.txt","size":10}` + "\n"), nil
				case "restore":
					// Intentionally do not write the restored file.
					return []byte(""), nil
				default:
					return nil, errors.New("unexpected cmd")
				}
			},
		}
		var logBuf bytes.Buffer
		spec := json.RawMessage(`{"repo":"/mnt/backup-repo","pingUrl":"` + pingSrv.URL + `/ping2"}`)
		_, err := drv.Run(ctx, "verify1", spec, &logBuf)
		if err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("expected missing restored file error, got %v", err)
		}
		if _, statErr := os.Stat(createdTmpDir); !os.IsNotExist(statErr) {
			t.Fatalf("temp dir %s not cleaned up after restore failure", createdTmpDir)
		}
		paths, _ := getPings()
		if !slices.Equal(paths, []string{"/ping2/fail"}) {
			t.Fatalf("expected /ping2/fail ping, got %v", paths)
		}
	})

	t.Run("verify_random_file_false_skips_ls_and_restore", func(t *testing.T) {
		resetPings()
		var calls int
		drv := &backupVerifyDriver{
			store: st,
			runCmd: func(_ context.Context, _ string, args []string, _ []string) ([]byte, error) {
				calls++
				if args[0] != "check" {
					t.Fatalf("unexpected command when verifyRandomFile=false: %v", args)
				}
				return []byte("no errors"), nil
			},
		}
		var logBuf bytes.Buffer
		sum, err := drv.Run(ctx, "verify1", json.RawMessage(`{"repo":"/mnt/backup-repo","verifyRandomFile":false}`), &logBuf)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if calls != 1 || sum != "Verified repo integrity" {
			t.Fatalf("calls=%d sum=%q", calls, sum)
		}
	})

	t.Run("engine_runs_backup_verify_job", func(t *testing.T) {
		eng := NewEngine(st, driver.NewMock(), nil)
		eng.Register(&backupVerifyDriver{
			store: st,
			runCmd: func(_ context.Context, _ string, args []string, _ []string) ([]byte, error) {
				return []byte("ok"), nil
			},
		})
		job := domain.Job{
			ID:       "verify-eng-1",
			Name:     "Weekly Integrity Check",
			Kind:     "backup.verify",
			Schedule: "0 3 * * 0",
			Enabled:  true,
			Spec:     json.RawMessage(`{"repo":"/mnt/backup-repo","verifyRandomFile":false}`),
		}
		if err := st.UpsertJob(ctx, job); err != nil {
			t.Fatalf("UpsertJob: %v", err)
		}
		run, err := eng.Trigger(ctx, job.ID, "manual")
		if err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		deadline := time.Now().Add(3 * time.Second)
		var fin domain.JobRun
		for time.Now().Before(deadline) {
			runs, _ := st.ListJobRuns(ctx, job.ID, 5)
			for _, r := range runs {
				if r.ID == run.ID && r.Status != "running" {
					fin = r
					break
				}
			}
			if fin.ID != "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if fin.Status != "ok" || fin.Summary != "Verified repo integrity" {
			t.Fatalf("expected ok verify run, got %+v", fin)
		}
	})
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestEscapeResticPattern(t *testing.T) {
	cases := map[string]string{
		"/srv/photos/family.txt": "/srv/photos/family.txt",
		"/srv/a[1].txt":          `/srv/a\[1\].txt`,
		"/srv/what?*.md":         `/srv/what\?\*.md`,
		`/srv/back\slash`:        `/srv/back\\slash`,
	}
	for in, want := range cases {
		if got := escapeResticPattern(in); got != want {
			t.Fatalf("escapeResticPattern(%q) = %q, want %q", in, got, want)
		}
	}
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

func TestBackupVerifyRestoreSizeMismatchFails(t *testing.T) {
	drv := &backupVerifyDriver{
		randFn: func(int) int { return 0 },
		runCmd: func(_ context.Context, _ string, args []string, _ []string) ([]byte, error) {
			switch args[0] {
			case "check":
				return nil, nil
			case "ls":
				return []byte(`{"type":"file","path":"/srv/empty.txt","size":0}` + "\n"), nil
			case "restore":
				target := args[slices.Index(args, "--target")+1]
				dest := filepath.Join(target, "srv", "empty.txt")
				if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
					return nil, err
				}
				return nil, os.WriteFile(dest, []byte("unexpected"), 0o600)
			}
			return nil, errors.New("unexpected cmd")
		},
	}
	_, err := drv.Run(context.Background(), "", json.RawMessage(`{"repo":"/mnt/repo"}`), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("expected size mismatch for zero-byte sample, got %v", err)
	}
}

// verifyHostSpy is the mock host plus a record of the verification the
// root agent was asked to run.
type verifyHostSpy struct {
	*driver.MockHost
	mu               sync.Mutex
	repo, pw, subset string
	random           bool
	maxMB, calls     int
	log, summary     string
	err              error
}

func (h *verifyHostSpy) VerifyResticBackup(_ context.Context, repo string, creds domain.RepoCredentials, subset string, random bool, maxMB int, logOut io.Writer) (string, error) {
	password := creds.Password
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	h.repo, h.pw, h.subset, h.random, h.maxMB = repo, password, subset, random, maxMB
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

	t.Run("success_runs_on_host_not_locally", func(t *testing.T) {
		host := &verifyHostSpy{MockHost: driver.NewMock(), log: "no errors were found\n",
			summary: "Verified repo integrity + test-restored /srv/a.txt (3 bytes, sha256:abcdefabcdef)"}
		drv := &backupVerifyDriver{store: st, host: host, httpClient: pingSrv.Client(),
			runCmd: func(context.Context, string, []string, []string) ([]byte, error) {
				t.Fatal("restic must not run inside the web process when a host is set")
				return nil, nil
			}}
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
		if host.random || host.maxMB != defaultVerifyMaxSampleMB {
			t.Fatalf("host got random=%v maxMB=%d", host.random, host.maxMB)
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
