package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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

func TestBackupWatchValidate(t *testing.T) {
	drv := &backupWatchDriver{}
	eng := NewEngine(nil, driver.NewMock(), nil)

	cases := []struct {
		name    string
		spec    string
		wantErr bool
	}{
		{
			name:    "valid_borg",
			spec:    `{"tool":"borg","repo":"ssh://backup@nas2/./repo","maxAgeHours":48,"secretName":"job:1:secret"}`,
			wantErr: false,
		},
		{
			name:    "valid_kopia_default_max_age",
			spec:    `{"tool":"kopia","repo":"/etc/kopia/repository.config"}`,
			wantErr: false,
		},
		{
			name:    "valid_pbs",
			spec:    `{"tool":"pbs","repo":"backup@pbs!watcher@pbs.local:8007:nas-store","maxAgeHours":24}`,
			wantErr: false,
		},
		{
			name:    "valid_restic",
			spec:    `{"tool":"restic","repo":"s3:bucket/nas","maxAgeHours":24,"secretName":"job:1:secret"}`,
			wantErr: false,
		},
		{
			name:    "unsupported_tool_tar",
			spec:    `{"tool":"tar","repo":"/mnt/backup"}`,
			wantErr: true,
		},
		{
			name:    "unsupported_tool_shell_injection",
			spec:    `{"tool":"borg;id","repo":"/mnt/borg"}`,
			wantErr: true,
		},
		{
			name:    "empty_tool",
			spec:    `{"tool":"","repo":"/mnt/borg"}`,
			wantErr: true,
		},
		{
			name:    "empty_repo",
			spec:    `{"tool":"borg","repo":""}`,
			wantErr: true,
		},
		{
			name:    "whitespace_repo",
			spec:    `{"tool":"kopia","repo":"   "}`,
			wantErr: true,
		},
		{
			name:    "leading_dash_repo_option_injection",
			spec:    `{"tool":"borg","repo":"--rsh=sh"}`,
			wantErr: true,
		},
		{
			name:    "control_char_in_repo",
			spec:    `{"tool":"pbs","repo":"user@pbs:store\n--extra"}`,
			wantErr: true,
		},
		{
			name:    "negative_max_age",
			spec:    `{"tool":"borg","repo":"/mnt/borg","maxAgeHours":-5}`,
			wantErr: true,
		},
		{
			name:    "malformed_json",
			spec:    `{"tool":"borg"`,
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
			// Verify engine registration matches driver validation.
			engErr := eng.ValidateJob(domain.Job{
				Name:     "watch-" + tc.name,
				Kind:     "backup.watch",
				Schedule: "0 */6 * * *",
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

func TestParseResticSnapshotsJSON(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("fresh", func(t *testing.T) {
		raw := []byte(`[
			{"id": "aaa111", "time": "2026-06-14T02:00:00Z", "hostname": "nas", "paths": ["/srv/media"]},
			{"id": "bbb222", "time": "2026-06-15T09:30:00.123456789Z", "hostname": "nas", "paths": ["/srv/media"]},
			{"id": "ccc333", "time": "2026-06-15T04:00:00+00:00", "hostname": "nas", "paths": ["/srv/media"]}
		]`)
		newest, count, err := parseResticSnapshotsJSON(raw)
		if err != nil {
			t.Fatalf("parseResticSnapshotsJSON: %v", err)
		}
		want := time.Date(2026, 6, 15, 9, 30, 0, 123_456_789, time.UTC)
		if count != 3 || !newest.Equal(want) {
			t.Fatalf("got count=%d newest=%v, want count=3 newest=%v", count, newest, want)
		}
		sum, err := evaluateWatchFreshness("restic", "s3:bucket/nas", newest, count, 24, now)
		if err != nil {
			t.Fatalf("expected fresh restic repo, got err: %v", err)
		}
		if !strings.Contains(sum, "restic OK: 3 snapshot(s)") {
			t.Fatalf("unexpected summary: %q", sum)
		}
	})

	t.Run("stale_overdue", func(t *testing.T) {
		raw := []byte(`[{"id": "old1", "time": "2026-06-10T00:00:00Z"}]`)
		newest, count, err := parseResticSnapshotsJSON(raw)
		if err != nil {
			t.Fatalf("parseResticSnapshotsJSON: %v", err)
		}
		_, err = evaluateWatchFreshness("restic", "s3:bucket/nas", newest, count, 48, now)
		if err == nil || !strings.Contains(err.Error(), "overdue") {
			t.Fatalf("expected overdue error, got %v", err)
		}
	})

	t.Run("empty", func(t *testing.T) {
		newest, count, err := parseResticSnapshotsJSON([]byte(`[]`))
		if err != nil {
			t.Fatalf("parseResticSnapshotsJSON empty: %v", err)
		}
		if count != 0 || !newest.IsZero() {
			t.Fatalf("expected 0 snapshots, got count=%d newest=%v", count, newest)
		}
		_, err = evaluateWatchFreshness("restic", "s3:bucket/nas", newest, count, 48, now)
		if err == nil || !strings.Contains(err.Error(), "no snapshots") {
			t.Fatalf("expected no snapshots error, got %v", err)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		for _, bad := range []string{
			`not json`,
			`null`,
			`{"snapshots": []}`,
			`[{"id": "r1"}]`,
			`[{"id": "r1", "time": "not-a-timestamp"}]`,
		} {
			if _, _, err := parseResticSnapshotsJSON([]byte(bad)); err == nil {
				t.Fatalf("expected error for malformed restic JSON %s", bad)
			}
		}
	})
}

func TestParseBorgListJSON(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("fresh", func(t *testing.T) {
		raw := []byte(`{
			"archives": [
				{"name": "nas-2026-06-13", "time": "2026-06-13T02:00:00.000000"},
				{"name": "nas-2026-06-15", "time": "2026-06-15T06:00:00.000000"},
				{"name": "nas-2026-06-14", "start": "2026-06-14T02:00:00+00:00"}
			],
			"repository": {"id": "abc123"}
		}`)
		newest, count, err := parseBorgListJSON(raw)
		if err != nil {
			t.Fatalf("parseBorgListJSON: %v", err)
		}
		want := time.Date(2026, 6, 15, 6, 0, 0, 0, time.UTC)
		if count != 3 || !newest.Equal(want) {
			t.Fatalf("got count=%d newest=%v, want count=3 newest=%v", count, newest, want)
		}
		sum, err := evaluateWatchFreshness("borg", "/mnt/borg", newest, count, 48, now)
		if err != nil {
			t.Fatalf("expected fresh borg repo, got err: %v", err)
		}
		if !strings.Contains(sum, "borg OK: 3 snapshot(s)") {
			t.Fatalf("unexpected summary: %q", sum)
		}
	})

	t.Run("stale_overdue", func(t *testing.T) {
		raw := []byte(`{"archives": [{"name": "old", "time": "2026-06-10T00:00:00.000000"}]}`)
		newest, count, err := parseBorgListJSON(raw)
		if err != nil {
			t.Fatalf("parseBorgListJSON: %v", err)
		}
		_, err = evaluateWatchFreshness("borg", "/mnt/borg", newest, count, 48, now)
		if err == nil || !strings.Contains(err.Error(), "overdue") {
			t.Fatalf("expected overdue error, got %v", err)
		}
	})

	t.Run("empty", func(t *testing.T) {
		newest, count, err := parseBorgListJSON([]byte(`{"archives": []}`))
		if err != nil {
			t.Fatalf("parseBorgListJSON empty: %v", err)
		}
		if count != 0 || !newest.IsZero() {
			t.Fatalf("expected 0 snapshots, got count=%d newest=%v", count, newest)
		}
		_, err = evaluateWatchFreshness("borg", "/mnt/borg", newest, count, 48, now)
		if err == nil || !strings.Contains(err.Error(), "no snapshots") {
			t.Fatalf("expected no snapshots error, got %v", err)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		for _, bad := range []string{
			`not json`,
			`{}`,
			`{"archives": [{"name": "no-time"}]}`,
			`{"archives": [{"name": "bad-time", "time": "yesterday"}]}`,
		} {
			if _, _, err := parseBorgListJSON([]byte(bad)); err == nil {
				t.Fatalf("expected error for malformed borg JSON %s", bad)
			}
		}
	})
}

func TestParseKopiaSnapshotsJSON(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("fresh", func(t *testing.T) {
		raw := []byte(`[
			{"id": "k1", "startTime": "2026-06-14T01:00:00Z", "endTime": "2026-06-14T01:05:00Z"},
			{"id": "k2", "startTime": "2026-06-15T10:00:00.500Z"},
			{"id": "k3", "startTime": "2026-06-15T08:00:00Z", "endTime": "2026-06-15T08:15:00Z"}
		]`)
		newest, count, err := parseKopiaSnapshotsJSON(raw)
		if err != nil {
			t.Fatalf("parseKopiaSnapshotsJSON: %v", err)
		}
		want := time.Date(2026, 6, 15, 10, 0, 0, 500_000_000, time.UTC)
		if count != 3 || !newest.Equal(want) {
			t.Fatalf("got count=%d newest=%v, want count=3 newest=%v", count, newest, want)
		}
		sum, err := evaluateWatchFreshness("kopia", "/etc/kopia/repo.config", newest, count, 24, now)
		if err != nil {
			t.Fatalf("expected fresh kopia repo, got err: %v", err)
		}
		if !strings.Contains(sum, "kopia OK: 3 snapshot(s)") {
			t.Fatalf("unexpected summary: %q", sum)
		}
	})

	t.Run("stale_overdue", func(t *testing.T) {
		raw := []byte(`[{"id": "k1", "startTime": "2026-06-12T00:00:00Z", "endTime": "2026-06-12T00:10:00Z"}]`)
		newest, count, err := parseKopiaSnapshotsJSON(raw)
		if err != nil {
			t.Fatalf("parseKopiaSnapshotsJSON: %v", err)
		}
		_, err = evaluateWatchFreshness("kopia", "/etc/kopia/repo.config", newest, count, 48, now)
		if err == nil || !strings.Contains(err.Error(), "overdue") {
			t.Fatalf("expected overdue error, got %v", err)
		}
	})

	t.Run("empty", func(t *testing.T) {
		newest, count, err := parseKopiaSnapshotsJSON([]byte(`[]`))
		if err != nil {
			t.Fatalf("parseKopiaSnapshotsJSON empty: %v", err)
		}
		if count != 0 || !newest.IsZero() {
			t.Fatalf("expected 0 snapshots, got count=%d newest=%v", count, newest)
		}
		_, err = evaluateWatchFreshness("kopia", "/etc/kopia/repo.config", newest, count, 48, now)
		if err == nil || !strings.Contains(err.Error(), "no snapshots") {
			t.Fatalf("expected no snapshots error, got %v", err)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		for _, bad := range []string{
			`not json`,
			`null`,
			`{"snapshots": []}`,
			`[{"id": "k1"}]`,
			`[{"id": "k1", "endTime": "invalid-date"}]`,
		} {
			if _, _, err := parseKopiaSnapshotsJSON([]byte(bad)); err == nil {
				t.Fatalf("expected error for malformed kopia JSON %s", bad)
			}
		}
	})
}

func TestParsePBSSnapshotsJSON(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	tsFresh := now.Add(-3 * time.Hour).Unix()
	tsOlder := now.Add(-30 * time.Hour).Unix()
	tsStale := now.Add(-72 * time.Hour).Unix()

	t.Run("fresh", func(t *testing.T) {
		raw, _ := json.Marshal([]map[string]any{
			{"backup-type": "host", "backup-id": "nas01", "backup-time": tsOlder},
			{"backup-type": "host", "backup-id": "nas01", "backup-time": tsFresh},
		})
		newest, count, err := parsePBSSnapshotsJSON(raw)
		if err != nil {
			t.Fatalf("parsePBSSnapshotsJSON: %v", err)
		}
		want := time.Unix(tsFresh, 0).UTC()
		if count != 2 || !newest.Equal(want) {
			t.Fatalf("got count=%d newest=%v, want count=2 newest=%v", count, newest, want)
		}
		sum, err := evaluateWatchFreshness("pbs", "user@pbs@host:store", newest, count, 24, now)
		if err != nil {
			t.Fatalf("expected fresh PBS repo, got err: %v", err)
		}
		if !strings.Contains(sum, "pbs OK: 2 snapshot(s)") {
			t.Fatalf("unexpected summary: %q", sum)
		}
	})

	t.Run("stale_overdue", func(t *testing.T) {
		raw, _ := json.Marshal([]map[string]any{
			{"backup-type": "vm", "backup-id": "100", "backup-time": tsStale},
		})
		newest, count, err := parsePBSSnapshotsJSON(raw)
		if err != nil {
			t.Fatalf("parsePBSSnapshotsJSON: %v", err)
		}
		_, err = evaluateWatchFreshness("pbs", "user@pbs@host:store", newest, count, 48, now)
		if err == nil || !strings.Contains(err.Error(), "overdue") {
			t.Fatalf("expected overdue error, got %v", err)
		}
	})

	t.Run("empty", func(t *testing.T) {
		newest, count, err := parsePBSSnapshotsJSON([]byte(`[]`))
		if err != nil {
			t.Fatalf("parsePBSSnapshotsJSON empty: %v", err)
		}
		if count != 0 || !newest.IsZero() {
			t.Fatalf("expected 0 snapshots, got count=%d newest=%v", count, newest)
		}
		_, err = evaluateWatchFreshness("pbs", "user@pbs@host:store", newest, count, 48, now)
		if err == nil || !strings.Contains(err.Error(), "no snapshots") {
			t.Fatalf("expected no snapshots error, got %v", err)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		for _, bad := range []string{
			`not json`,
			`null`,
			`{"data": []}`,
			`[{"backup-type": "host", "backup-id": "nas01"}]`,
			`[{"backup-type": "host", "backup-id": "nas01", "backup-time": 0}]`,
			`[{"backup-type": "host", "backup-id": "nas01", "backup-time": -10}]`,
			`[{"backup-type": "host", "backup-id": "nas01", "backup-time": "not-a-time"}]`,
		} {
			if _, _, err := parsePBSSnapshotsJSON([]byte(bad)); err == nil {
				t.Fatalf("expected error for malformed PBS JSON %s", bad)
			}
		}
	})
}

func TestBackupWatchDriverRunAndSecretHandling(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	const secretVal = "super-secret-watch-token"
	if err := st.PutSecret(ctx, "job:watch1:secret", []byte(secretVal)); err != nil {
		t.Fatalf("put secret: %v", err)
	}
	if err := SaveRepoCredentials(ctx, st, "restic", "s3:backups.example.com/nas", map[string]string{"AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "aws-secret-key"}, nil); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("restic_fresh_passes_repo_and_password_in_env_not_logs", func(t *testing.T) {
		var gotBin string
		var gotArgs, gotEnv []string
		drv := &backupWatchDriver{
			store: st,
			now:   func() time.Time { return now },
			runCmd: func(_ context.Context, binary string, args []string, extraEnv []string) ([]byte, error) {
				gotBin, gotArgs, gotEnv = binary, args, extraEnv
				return []byte(`[{"id":"r1","time":"2026-06-15T10:00:00Z"}]`), nil
			},
		}
		var logBuf bytes.Buffer
		sum, err := drv.Run(ctx, "watch1", json.RawMessage(`{"tool":"restic","repo":"s3:backups.example.com/nas","maxAgeHours":24,"secretName":"job:watch1:secret"}`), &logBuf)
		if err != nil {
			t.Fatalf("Run restic fresh: %v", err)
		}
		if !strings.Contains(sum, "restic OK: 1 snapshot(s)") {
			t.Fatalf("unexpected summary: %q", sum)
		}
		if gotBin != "restic" || !slices.Equal(gotArgs, []string{"snapshots", "--json"}) {
			t.Fatalf("unexpected command: %s %v", gotBin, gotArgs)
		}
		if !slices.Contains(gotEnv, "RESTIC_REPOSITORY=s3:backups.example.com/nas") {
			t.Fatalf("expected RESTIC_REPOSITORY in env, got %v", gotEnv)
		}
		if !slices.Contains(gotEnv, "RESTIC_PASSWORD="+secretVal) {
			t.Fatalf("expected RESTIC_PASSWORD in env, got %v", gotEnv)
		}
		if !slices.Contains(gotEnv, "AWS_SECRET_ACCESS_KEY=aws-secret-key") {
			t.Fatalf("expected the stored S3 key in env, got %v", gotEnv)
		}
		if strings.Contains(logBuf.String(), secretVal) {
			t.Fatalf("secret leaked into job log: %s", logBuf.String())
		}
	})

	t.Run("missing_inputs_are_named", func(t *testing.T) {
		drv := &backupWatchDriver{store: st, now: func() time.Time { return now },
			runCmd: func(context.Context, string, []string, []string) ([]byte, error) {
				t.Fatal("the tool ran without its inputs")
				return nil, nil
			}}
		for spec, want := range map[string]string{
			`{"tool":"restic","repo":"/mnt/no-password"}`:                                        "repository password not set",
			`{"tool":"restic","repo":"b2:bucket:nas","secretName":"job:watch1:secret"}`:          "Application key ID (keyID), Application key not set",
			`{"tool":"restic","repo":"s3:other.example.com/x","secretName":"job:watch1:secret"}`: "Access key ID, Secret access key not set",
		} {
			if _, err := drv.Run(ctx, "watch1", json.RawMessage(spec), io.Discard); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: err=%v, want %q", spec, err, want)
			}
		}
	})

	t.Run("restic_overdue_fails", func(t *testing.T) {
		drv := &backupWatchDriver{
			store: st,
			now:   func() time.Time { return now },
			runCmd: func(_ context.Context, _ string, _ []string, _ []string) ([]byte, error) {
				return []byte(`[{"id":"old","time":"2026-06-10T10:00:00Z"}]`), nil
			},
		}
		var logBuf bytes.Buffer
		_, err := drv.Run(ctx, "watch1", json.RawMessage(`{"tool":"restic","repo":"/mnt/restic","maxAgeHours":24,"secretName":"job:watch1:secret"}`), &logBuf)
		if err == nil || !strings.Contains(err.Error(), "restic backup overdue") {
			t.Fatalf("expected restic overdue error, got %v", err)
		}
	})

	t.Run("borg_fresh_passes_secret_in_env_not_logs", func(t *testing.T) {
		var gotBin string
		var gotArgs, gotEnv []string
		drv := &backupWatchDriver{
			store: st,
			now:   func() time.Time { return now },
			runCmd: func(_ context.Context, binary string, args []string, extraEnv []string) ([]byte, error) {
				gotBin, gotArgs, gotEnv = binary, args, extraEnv
				return []byte(`{"archives":[{"name":"a1","time":"2026-06-15T09:00:00.000000"}]}`), nil
			},
		}
		var logBuf bytes.Buffer
		sum, err := drv.Run(ctx, "watch1", json.RawMessage(`{"tool":"borg","repo":"/srv/borg","maxAgeHours":24,"secretName":"job:watch1:secret"}`), &logBuf)
		if err != nil {
			t.Fatalf("Run borg fresh: %v", err)
		}
		if !strings.Contains(sum, "borg OK: 1 snapshot(s)") {
			t.Fatalf("unexpected summary: %q", sum)
		}
		if gotBin != "borg" || !slices.Equal(gotArgs, []string{"list", "--json", "--", "/srv/borg"}) {
			t.Fatalf("unexpected command: %s %v", gotBin, gotArgs)
		}
		if !slices.Contains(gotEnv, "BORG_PASSPHRASE="+secretVal) {
			t.Fatalf("expected BORG_PASSPHRASE in env, got %v", gotEnv)
		}
		// Borg 1.x lists times in local time with no zone: they must come in UTC.
		if !slices.Contains(gotEnv, "TZ=UTC") {
			t.Fatalf("expected TZ=UTC in env, got %v", gotEnv)
		}
		if strings.Contains(logBuf.String(), secretVal) {
			t.Fatalf("secret leaked into job log: %s", logBuf.String())
		}
	})

	t.Run("kopia_fresh_command_and_env", func(t *testing.T) {
		var gotBin string
		var gotArgs, gotEnv []string
		drv := &backupWatchDriver{
			store: st,
			now:   func() time.Time { return now },
			runCmd: func(_ context.Context, binary string, args []string, extraEnv []string) ([]byte, error) {
				gotBin, gotArgs, gotEnv = binary, args, extraEnv
				return []byte(`[{"id":"k1","endTime":"2026-06-15T11:30:00Z"}]`), nil
			},
		}
		var logBuf bytes.Buffer
		sum, err := drv.Run(ctx, "watch1", json.RawMessage(`{"tool":"kopia","repo":"/etc/kopia/repo.config","maxAgeHours":12,"secretName":"job:watch1:secret"}`), &logBuf)
		if err != nil {
			t.Fatalf("Run kopia fresh: %v", err)
		}
		if !strings.Contains(sum, "kopia OK: 1 snapshot(s)") {
			t.Fatalf("unexpected summary: %q", sum)
		}
		if gotBin != "kopia" || !slices.Equal(gotArgs, []string{"snapshot", "list", "--all", "--json", "--config-file=/etc/kopia/repo.config"}) {
			t.Fatalf("unexpected command: %s %v", gotBin, gotArgs)
		}
		if !slices.Contains(gotEnv, "KOPIA_PASSWORD="+secretVal) {
			t.Fatalf("expected KOPIA_PASSWORD in env, got %v", gotEnv)
		}
	})

	t.Run("pbs_stale_fails_job_run_in_engine", func(t *testing.T) {
		eng := NewEngine(st, driver.NewMock(), nil)
		// Override the registered backup.watch driver with a deterministic stub for PBS.
		var gotBin string
		var gotArgs, gotEnv []string
		eng.Register(&backupWatchDriver{
			store: st,
			now:   func() time.Time { return now },
			runCmd: func(_ context.Context, binary string, args []string, extraEnv []string) ([]byte, error) {
				gotBin, gotArgs, gotEnv = binary, args, extraEnv
				staleTS := now.Add(-60 * time.Hour).Unix()
				return json.Marshal([]map[string]any{
					{"backup-type": "host", "backup-id": "nas", "backup-time": staleTS},
				})
			},
		})
		job := domain.Job{
			ID:       "pbs-watch-stale",
			Name:     "PBS Offsite Watch",
			Kind:     "backup.watch",
			Schedule: "0 */6 * * *",
			Enabled:  true,
			Spec:     json.RawMessage(`{"tool":"pbs","repo":"watcher@pbs@pbs.local:8007:nas","maxAgeHours":48,"secretName":"job:watch1:secret"}`),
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
		if fin.Status != "failed" || !strings.Contains(fin.Summary, "pbs backup overdue") {
			t.Fatalf("expected failed overdue job run, got %+v", fin)
		}
		if gotBin != "proxmox-backup-client" || !slices.Equal(gotArgs, []string{"snapshot", "list", "--output-format=json", "--repository=watcher@pbs@pbs.local:8007:nas"}) {
			t.Fatalf("unexpected PBS command: %s %v", gotBin, gotArgs)
		}
		if !slices.Contains(gotEnv, "PBS_PASSWORD="+secretVal) {
			t.Fatalf("expected PBS_PASSWORD in env, got %v", gotEnv)
		}
	})
}

// watchHostSpy is the mock host returning a fixed listing and recording the
// listing the root agent was asked for.
type watchHostSpy struct {
	*driver.MockHost
	mu                  sync.Mutex
	tool, repo, pw, out string
	err                 error
	calls               int
}

func (h *watchHostSpy) WatchExternalBackup(_ context.Context, tool, repo string, creds domain.RepoCredentials, _ string) (string, error) {
	password := creds.Password
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	h.tool, h.repo, h.pw = tool, repo, password
	return h.out, h.err
}

func TestBackupWatchDelegatesToHost(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	const secret = "host-watch-secret-55"
	if err := st.PutSecret(ctx, "job:hw1:secret", []byte(secret)); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	noLocal := func(context.Context, string, []string, []string) ([]byte, error) {
		t.Fatal("backup tools must not run inside the web process when a host is set")
		return nil, nil
	}

	cases := []struct {
		tool, repo, out, wantSum, wantErr string
	}{
		{"restic", "/srv/backups/restic", `[{"id":"r1","time":"2026-06-15T10:00:00Z"},{"id":"r0","time":"2026-06-14T10:00:00Z"}]`, "restic OK: 2 snapshot(s)", ""},
		{"borg", "/srv/borg", `{"archives":[{"name":"a1","time":"2026-06-15T09:00:00.000000"}]}`, "borg OK: 1 snapshot(s)", ""},
		{"kopia", "default", `[{"id":"k1","endTime":"2026-06-15T11:30:00Z"}]`, "kopia OK: 1 snapshot(s)", ""},
		{"pbs", "backup@pbs@pbs.local:8007:nas", `[{"backup-type":"host","backup-id":"nas","backup-time":` + jsonInt(int(now.Add(-60*time.Hour).Unix())) + `}]`, "", "pbs backup overdue"},
		{"restic", "/srv/empty", `[]`, "", "has no snapshots"},
	}
	for _, c := range cases {
		host := &watchHostSpy{MockHost: driver.NewMock(), out: c.out}
		drv := &backupWatchDriver{store: st, host: host, now: func() time.Time { return now }, runCmd: noLocal}
		spec := `{"tool":"` + c.tool + `","repo":"` + c.repo + `","maxAgeHours":24,"secretName":"job:hw1:secret"}`
		sum, err := drv.Run(ctx, "hw1", json.RawMessage(spec), io.Discard)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("%s %s: want %q error, got %q, %v", c.tool, c.repo, c.wantErr, sum, err)
			}
		} else if err != nil || !strings.Contains(sum, c.wantSum) {
			t.Fatalf("%s %s: got %q, %v", c.tool, c.repo, sum, err)
		}
		if host.calls != 1 || host.tool != c.tool || host.repo != c.repo || host.pw != secret {
			t.Fatalf("%s: host got tool=%q repo=%q pw=%q calls=%d", c.tool, host.tool, host.repo, host.pw, host.calls)
		}
	}

	t.Run("host_error_is_redacted", func(t *testing.T) {
		host := &watchHostSpy{MockHost: driver.NewMock(),
			err: errors.New("borg list failed: passphrase " + secret + " rejected for ssh://u:pw@h/repo")}
		drv := &backupWatchDriver{store: st, host: host, runCmd: noLocal}
		var logBuf bytes.Buffer
		_, err := drv.Run(ctx, "hw1", json.RawMessage(`{"tool":"borg","repo":"ssh://h/repo","secretName":"job:hw1:secret"}`), &logBuf)
		if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(logBuf.String(), secret) || strings.Contains(err.Error(), "u:pw@") {
			t.Fatalf("want redacted error, got %v / %s", err, logBuf.String())
		}
	})

	t.Run("engine_wires_host_into_watch", func(t *testing.T) {
		host := &watchHostSpy{MockHost: driver.NewMock(), out: `[{"id":"r1","time":"` + time.Now().UTC().Add(-time.Hour).Format(time.RFC3339) + `"}]`}
		eng := NewEngine(st, host, nil)
		job := domain.Job{ID: "hw-eng", Name: "watch via agent", Kind: "backup.watch", Enabled: true,
			Spec: json.RawMessage(`{"tool":"restic","repo":"/srv/backups/restic","secretName":"job:hw1:secret"}`)}
		if err := st.UpsertJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		run, err := eng.Trigger(ctx, job.ID, "manual")
		if err != nil {
			t.Fatal(err)
		}
		fin := waitJobRun(t, st, job.ID, run.ID)
		if fin.Status != "ok" || !strings.Contains(fin.Summary, "restic OK: 1 snapshot(s)") {
			t.Fatalf("run = %+v", fin)
		}
		host.mu.Lock()
		defer host.mu.Unlock()
		if host.calls != 1 {
			t.Fatalf("engine's backup.watch did not go through the host (calls=%d)", host.calls)
		}
	})
}

func TestBackupWatchPathsValidate(t *testing.T) {
	drv := &backupWatchDriver{}
	for spec, ok := range map[string]bool{
		`{"tool":"restic","repo":"/r","paths":["/mnt/a/photos"]}`:  true,
		`{"tool":"pbs","repo":"u@pbs:store","paths":["/mnt/a"]}`:   true,
		`{"tool":"restic","repo":"/r","paths":["photos"]}`:         false,
		`{"tool":"restic","repo":"/r","paths":["/mnt/a/../etc"]}`:  false,
		`{"tool":"restic","repo":"/r","paths":["/mnt/a/photos/"]}`: false,
		`{"tool":"restic","repo":"/r","paths":["/mnt/a\nphotos"]}`: false,
		`{"tool":"restic","repo":"/r","paths":[""]}`:               false,
	} {
		if err := drv.Validate(json.RawMessage(spec)); (err == nil) != ok {
			t.Errorf("%s: %v", spec, err)
		}
	}
}

// With paths, every folder must be in a recent snapshot of its own; the
// run records each folder's snapshot time for Protection.
func TestBackupWatchChecksDeclaredFolders(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.PutSecret(ctx, "job:w:secret", []byte("pw")); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	run := func(t *testing.T, spec, listing string) (string, string, error) {
		t.Helper()
		drv := &backupWatchDriver{store: st, now: func() time.Time { return now },
			runCmd: func(context.Context, string, []string, []string) ([]byte, error) { return []byte(listing), nil }}
		var logBuf bytes.Buffer
		sum, err := drv.Run(ctx, "w", json.RawMessage(spec), &logBuf)
		return sum, logBuf.String(), err
	}
	// Two sets of snapshots in one repository: photos nightly, documents
	// once, long ago; the newest snapshot holds only photos.
	resticListing := `[
		{"time":"2026-06-15T02:00:00Z","hostname":"nas","paths":["/mnt/a/photos"]},
		{"time":"2026-06-01T02:00:00Z","hostname":"nas","paths":["/mnt/a/documents"]},
		{"time":"2026-06-15T00:00:00Z","hostname":"other","paths":["/mnt/a/music"]},
		{"time":"2026-06-15T01:00:00Z","hostname":"nas","paths":["/mnt/b"]}
	]`
	restic := func(paths, extra string) string {
		return `{"tool":"restic","repo":"/r","secretName":"job:w:secret","maxAgeHours":24,"paths":` + paths + extra + `}`
	}

	t.Run("covered", func(t *testing.T) {
		sum, _, err := run(t, restic(`["/mnt/a/photos","/mnt/b/films"]`, ""), resticListing)
		if err != nil || !strings.Contains(sum, "restic OK: 2 folder(s)") || !strings.Contains(sum, "2026-06-15T01:00:00Z") {
			t.Fatalf("%q %v", sum, err)
		}
		res, ok := LoadWatchResult(ctx, st, "w")
		if !ok || !res.CheckedAt.Equal(now) || !res.Folders["/mnt/a/photos"].Equal(time.Date(2026, 6, 15, 2, 0, 0, 0, time.UTC)) ||
			!res.Folders["/mnt/b/films"].Equal(time.Date(2026, 6, 15, 1, 0, 0, 0, time.UTC)) {
			t.Fatalf("%+v %v", res, ok)
		}
	})
	t.Run("old snapshot of one folder although another is recent", func(t *testing.T) {
		_, _, err := run(t, restic(`["/mnt/a/photos","/mnt/a/documents"]`, ""), resticListing)
		if err == nil || !strings.Contains(err.Error(), "the newest snapshot of /mnt/a/documents is 346.0h old") || strings.Contains(err.Error(), "/mnt/a/photos") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("folder in no snapshot", func(t *testing.T) {
		_, _, err := run(t, restic(`["/mnt/a"]`, ""), resticListing)
		if err == nil || !strings.Contains(err.Error(), "no snapshot holds /mnt/a") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("similarly named folder", func(t *testing.T) {
		_, _, err := run(t, restic(`["/mnt/a/photos-old"]`, ""), resticListing)
		if err == nil || !strings.Contains(err.Error(), "no snapshot holds /mnt/a/photos-old") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("other host's snapshot does not count", func(t *testing.T) {
		if _, _, err := run(t, restic(`["/mnt/a/music"]`, ""), resticListing); err != nil {
			t.Fatalf("without host: %v", err)
		}
		_, _, err := run(t, restic(`["/mnt/a/music"]`, `,"host":"nas"`), resticListing)
		if err == nil || !strings.Contains(err.Error(), "no snapshot holds /mnt/a/music") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("kopia source path", func(t *testing.T) {
		listing := `[{"source":{"host":"nas","path":"/mnt/a/photos"},"startTime":"2026-06-15T03:00:00Z","endTime":"2026-06-15T03:10:00Z"},
			{"source":{"host":"nas","path":"/mnt/a/photos-old"},"startTime":"2026-05-01T03:00:00Z","endTime":"2026-05-01T03:10:00Z"}]`
		sum, _, err := run(t, `{"tool":"kopia","repo":"default","paths":["/mnt/a/photos/2024"]}`, listing)
		if err != nil || !strings.Contains(sum, "kopia OK: 1 folder(s)") {
			t.Fatalf("%q %v", sum, err)
		}
		_, _, err = run(t, `{"tool":"kopia","repo":"default","paths":["/mnt/a/photos-old"]}`, listing)
		if err == nil || !strings.Contains(err.Error(), "the newest snapshot of /mnt/a/photos-old") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("borg by declaration, said in the log", func(t *testing.T) {
		sum, log, err := run(t, `{"tool":"borg","repo":"/srv/borg","paths":["/mnt/a/photos"]}`,
			`{"archives":[{"name":"a1","time":"2026-06-15T09:00:00.000000"}]}`)
		if err != nil || !strings.Contains(sum, "folders not confirmed") || !strings.Contains(log, "/mnt/a/photos not confirmed") {
			t.Fatalf("%q %q %v", sum, log, err)
		}
		if res, ok := LoadWatchResult(ctx, st, "w"); !ok || !res.Folders["/mnt/a/photos"].Equal(time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)) {
			t.Fatalf("%+v", res)
		}
		if _, _, err := run(t, `{"tool":"borg","repo":"/srv/borg","paths":["/mnt/a/photos"]}`, `{"archives":[]}`); err == nil {
			t.Fatal("an empty Borg repository covered a folder")
		}
	})
	t.Run("pbs by declaration", func(t *testing.T) {
		sum, _, err := run(t, `{"tool":"pbs","repo":"u@pbs:store","paths":["/mnt/a"]}`,
			`[{"backup-type":"host","backup-id":"nas","backup-time":1781488800}]`)
		if err != nil || !strings.Contains(sum, "folders not confirmed") {
			t.Fatalf("%q %v", sum, err)
		}
	})
}

// A repository that never answers fails the watch, so it can raise an alert.
func TestBackupWatchGivesUpOnASilentRepository(t *testing.T) {
	d := &backupWatchDriver{
		timeout: 20 * time.Millisecond,
		runCmd: func(ctx context.Context, _ string, _ []string, _ []string) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	spec := json.RawMessage(`{"tool":"borg","repo":"/srv/borg"}`)
	if _, err := d.Run(context.Background(), "j", spec, io.Discard); err == nil || !strings.Contains(err.Error(), "did not answer within") {
		t.Fatalf("want a timeout error, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.Run(ctx, "j", spec, io.Discard); err == nil || strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("a cancelled run is not a silent repository: %v", err)
	}
}
