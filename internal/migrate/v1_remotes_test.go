package migrate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// addV1PageRemote gives the populated fixture a V1 page remote (S3 on
// MinIO, keys in its env file) and a settings.json mirror that uses it.
func addV1PageRemote(t *testing.T, v1Dir string) {
	t.Helper()
	envPath := filepath.Join(v1Dir, "secrets", "remote-minio.env")
	writeTestFile(t, envPath, "RCLONE_CONFIG_MINIO_TYPE=s3\nRCLONE_CONFIG_MINIO_PROVIDER=Minio\nRCLONE_CONFIG_MINIO_ACCESS_KEY_ID=minio-id\nRCLONE_CONFIG_MINIO_SECRET_ACCESS_KEY=minio-secret\nRCLONE_CONFIG_MINIO_ENDPOINT=http://minio:9000\n", 0o600)
	path := filepath.Join(v1Dir, "settings.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["mirror_remotes"] = []map[string]any{{"name": "minio", "kind": "s3", "provider": "Minio", "endpoint": "http://minio:9000", "env_file": envPath}}
	mirrors, _ := doc["mirrors"].([]any)
	doc["mirrors"] = append(mirrors, map[string]any{"name": "docs-minio", "source": "/srv/photos", "destination": "minio:docs", "mode": "copy", "schedule": map[string]any{"at": "05:00"}})
	out, _ := json.Marshal(doc)
	writeTestFile(t, path, string(out), 0o600)
}

func TestV1MigrationCarriesCloudRemotesAndBackupCredentials(t *testing.T) {
	ctx := context.Background()
	v1Dir, sambaConf, nfsExports := buildPopulatedV1Fixture(t)
	addV1PageRemote(t, v1Dir)
	tmp := t.TempDir()
	// V1's rclone config (root's): b2offsite, used by the photos-b2 mirror,
	// and an unused remote that must not be copied.
	src := filepath.Join(tmp, "v1-rclone.conf")
	writeTestFile(t, src, "[b2offsite]\ntype = b2\naccount = b2-account\nkey = b2-key\n\n[unused]\ntype = local\n", 0o600)
	target := filepath.Join(tmp, "etc", "rclone.conf")
	opts := Options{V1Dir: v1Dir, SambaInclude: sambaConf, NFSExports: nfsExports, RcloneSource: src, RcloneTarget: target}

	rep, err := AnalyzeV1WithOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]CloudRemoteMigration{}
	for _, r := range rep.CloudRemotes {
		got[r.Name] = r
	}
	if got["b2offsite"].Status != "import" || got["b2offsite"].Type != "b2" || got["minio"].Status != "import" || got["minio"].Type != "s3" {
		t.Fatalf("cloud remotes = %+v", rep.CloudRemotes)
	}
	if _, ok := got["unused"]; ok {
		t.Fatalf("an unused remote is planned: %+v", rep.CloudRemotes)
	}
	for _, n := range rep.CompatNotes {
		if strings.Contains(n, "diskyardd environment") || strings.Contains(n, "AWS_ACCESS_KEY_ID") {
			t.Fatalf("S3 keys still reported as dropped: %q", n)
		}
	}

	dbDir := t.TempDir()
	st, err := store.Open(filepath.Join(dbDir, "diskyard.db"), filepath.Join(dbDir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := ApplyV1WithOptions(ctx, ApplyOptions{Options: opts, Store: st, BackupDir: filepath.Join(dbDir, "backups"), DBPath: filepath.Join(dbDir, "diskyard.db")})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if res.CloudRemotesAdded != 2 {
		t.Fatalf("CloudRemotesAdded = %d, want 2", res.CloudRemotesAdded)
	}
	names, err := driver.RcloneRemoteNames(target)
	if err != nil {
		t.Fatal(err)
	}
	if names["b2offsite"] != "b2" || names["minio"] != "s3" || names["unused"] != "" {
		t.Fatalf("V2 rclone config remotes = %v", names)
	}
	conf, _ := os.ReadFile(target)
	for _, want := range []string{"key = b2-key", "secret_access_key = minio-secret", "endpoint = http://minio:9000", "env_auth = false"} {
		if !strings.Contains(string(conf), want) {
			t.Fatalf("V2 rclone config lacks %q:\n%s", want, conf)
		}
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("rclone config mode = %v err=%v, want 0600", fi.Mode().Perm(), err)
	}

	// The S3 key of the restic backup is now the repository's credential.
	env, err := jobs.LoadRepoEnv(ctx, st, "restic", "s3:https://s3.example.com/backups/nas")
	if err != nil || env["AWS_ACCESS_KEY_ID"] != "AKIAEXAMPLE" {
		t.Fatalf("repo credentials = %v err=%v", env, err)
	}
	if _, leaked := env["RESTIC_PASSWORD"]; leaked {
		t.Fatal("the repository password is stored as a storage credential")
	}
	st.Close()

	// Rollback removes the rclone config the migration created.
	if _, err := Rollback(res.BackupDir); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("rclone config still exists after rollback: %v", err)
	}
}

func TestV1MigrationReportsMissingRemote(t *testing.T) {
	v1Dir, sambaConf, nfsExports := buildPopulatedV1Fixture(t)
	tmp := t.TempDir()
	src := filepath.Join(tmp, "empty.conf")
	writeTestFile(t, src, "", 0o600)
	rep, err := AnalyzeV1WithOptions(Options{V1Dir: v1Dir, SambaInclude: sambaConf, NFSExports: nfsExports, RcloneSource: src, RcloneTarget: filepath.Join(tmp, "out.conf")})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.CloudRemotes) != 1 || rep.CloudRemotes[0].Name != "b2offsite" || rep.CloudRemotes[0].Status != "missing" {
		t.Fatalf("cloud remotes = %+v", rep.CloudRemotes)
	}
	found := false
	for _, w := range rep.Warnings {
		found = found || strings.Contains(w, `"b2offsite"`)
	}
	if !found {
		t.Fatalf("no warning names the missing remote: %v", rep.Warnings)
	}
}
