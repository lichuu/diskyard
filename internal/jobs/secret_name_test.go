package jobs

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRepoJobsRejectForeignSecretNames(t *testing.T) {
	t.Parallel()
	restic := &resticBackupDriver{}
	watch := &backupWatchDriver{}
	for _, name := range []string{"admin_password_hash", "oidc_client_secret", "alert_route:abc", "remote_mount:x", "webpush:vapid_private_key"} {
		rs, _ := json.Marshal(map[string]any{"repo": "/srv/repo", "paths": []string{"/srv/media"}, "secretName": name})
		if err := restic.Validate(rs); err == nil || !strings.Contains(err.Error(), "secretName") {
			t.Errorf("backup.restic accepted secretName %q (err=%v)", name, err)
		}
		ws, _ := json.Marshal(map[string]any{"tool": "pbs", "repo": "u@pbs@evil.example:store", "secretName": name})
		if err := watch.Validate(ws); err == nil || !strings.Contains(err.Error(), "secretName") {
			t.Errorf("backup.watch accepted secretName %q (err=%v)", name, err)
		}
	}
	for _, name := range []string{"", "job:abc:secret", "restic:/srv/repo"} {
		rs, _ := json.Marshal(map[string]any{"repo": "/srv/repo", "paths": []string{"/srv/media"}, "secretName": name})
		if err := restic.Validate(rs); err != nil {
			t.Errorf("backup.restic rejected secretName %q: %v", name, err)
		}
		ws, _ := json.Marshal(map[string]any{"tool": "restic", "repo": "/srv/repo", "secretName": name})
		if err := watch.Validate(ws); err != nil {
			t.Errorf("backup.watch rejected secretName %q: %v", name, err)
		}
	}
	// A job stored before validation existed must not load the foreign secret at run time.
	rs := json.RawMessage(`{"repo":"/srv/repo","paths":["/srv/media"],"secretName":"admin_password_hash"}`)
	if _, err := restic.Run(t.Context(), "j1", rs, &strings.Builder{}); err == nil {
		t.Error("backup.restic Run loaded a foreign secret")
	}
}
