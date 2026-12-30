package web_test

import (
	"net/http"
	"path/filepath"
	"testing"

	"diskyard/internal/store"
)

// A demotion or deletion disconnects the assistants a person approved. One
// whose code is redeemed in the same moment must not outlive it.
func TestOAuthCodeRedeemedDuringADemotionGivesNoAccess(t *testing.T) {
	for name, change := range map[string]string{
		"demoted": `UPDATE accounts SET role = 'viewer'`,
		"deleted": `DELETE FROM accounts`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newOAuthEnv(t)
			const redirect = "http://127.0.0.1:9000/cb"
			client := e.registerClient("Helper", redirect)
			code := e.approve(client, redirect, "admin")
			db, err := store.OpenRawForTest(filepath.Join(filepath.Dir(e.st.SettingsBackupDir()), "db.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			// The moment the connection is stored.
			if _, err := db.Exec(`CREATE TRIGGER now AFTER INSERT ON oauth_grants BEGIN ` + change + `; END`); err != nil {
				t.Fatal(err)
			}
			rec := e.token(tokenParams(code, client, redirect, oauthTestVerifier))
			if rec.Code != http.StatusBadRequest || oauthErrCode(t, rec) != "invalid_grant" {
				t.Errorf("token: %d %s", rec.Code, rec.Body)
			}
			var grants, keys int
			if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM oauth_grants), (SELECT COUNT(*) FROM api_keys)`).Scan(&grants, &keys); err != nil {
				t.Fatal(err)
			}
			if grants != 0 || keys != 0 {
				t.Errorf("%d connections and %d access tokens are left", grants, keys)
			}
		})
	}
}
