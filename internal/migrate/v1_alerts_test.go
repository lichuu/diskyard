package migrate

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// V1 email with several recipients and implicit TLS, remind_hours, the push
// contact, and browser push subscriptions with their key all reach V2.
func TestMigrateAlertSettingsEmailAndPush(t *testing.T) {
	v1Dir := writeV1Config(t, map[string]any{
		"alerts": map[string]any{
			"email":        map[string]any{"host": "smtp.example.com", "from": "nas@example.com", "to": []string{"a@example.com", "b@example.com"}, "tls": "tls"},
			"remind_hours": 6,
		},
		"push": map[string]any{"contact": "mailto:owner@example.com"},
	})
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	writeTestFile(t, filepath.Join(v1Dir, "push-vapid.key"), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), 0o600)
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)
	b64 := base64.RawURLEncoding.EncodeToString
	doc := map[string]any{"subscriptions": []map[string]any{
		{"id": "1", "endpoint": "https://fcm.googleapis.com/fcm/send/abc", "p256dh": b64(ua.PublicKey().Bytes()), "auth": b64(authSecret), "label": "Pixel", "owner": "admin"},
		{"id": "2", "endpoint": "https://evil.example.com/push", "p256dh": b64(ua.PublicKey().Bytes()), "auth": b64(authSecret), "label": "Bad", "owner": "admin"},
	}}
	raw, _ := json.Marshal(doc)
	writeTestFile(t, filepath.Join(v1Dir, "push.json"), string(raw), 0o600)

	rep := analyze(t, v1Dir)
	pr, ok := plannedRoute(rep, "v1-alert-smtp")
	if !ok {
		t.Fatalf("email not planned: %v", rep.Warnings)
	}
	if pr.route.Endpoint != "smtp.example.com:465" || domain.SMTPSecurity(pr.route.Endpoint, pr.route.Config) != domain.SMTPTLS {
		t.Fatalf("email security: %+v", pr.route)
	}
	if got, err := domain.ParseMailRecipients(pr.route.Config["to"]); err != nil || len(got) != 2 {
		t.Fatalf("recipients %v %v", got, err)
	}
	ex := rep.AlertExtras
	if ex == nil || ex.RemindHours == nil || *ex.RemindHours != 6 || ex.PushContact != "mailto:owner@example.com" || ex.PushSubscriptions != 1 || !ex.PushKey {
		t.Fatalf("extras: %+v", ex)
	}
	if !strings.Contains(strings.Join(rep.CompatNotes, "\n"), "Bad") {
		t.Fatalf("skipped subscription not reported: %v", rep.CompatNotes)
	}

	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := applyPlan(ctx, st, rep, &ApplyResult{}); err != nil {
		t.Fatal(err)
	}
	settings, _ := st.GetAlertSettings(ctx)
	if settings.RemindHours != 6 || settings.PushContact != "mailto:owner@example.com" {
		t.Fatalf("settings %+v", settings)
	}
	subs, _ := st.ListPushSubscriptions(ctx, "")
	if len(subs) != 1 || subs[0].Endpoint != "https://fcm.googleapis.com/fcm/send/abc" {
		t.Fatalf("subs %+v", subs)
	}
	keys, err := st.EnsureVAPIDKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := key.PublicKey.ECDH()
	if keys.PublicKey != b64(pub.Bytes()) {
		t.Fatal("V1 push key not carried: phones would stop getting notifications")
	}
}

// Without the key, subscriptions cannot work: the preview says so.
func TestMigratePushWithoutKeyIsReported(t *testing.T) {
	v1Dir := writeV1Config(t, map[string]any{})
	writeTestFile(t, filepath.Join(v1Dir, "push.json"), `{"subscriptions":[{"endpoint":"https://fcm.googleapis.com/x","p256dh":"a","auth":"b"}]}`, 0o600)
	rep := analyze(t, v1Dir)
	if rep.AlertExtras.PushSubscriptions != 0 || !strings.Contains(strings.Join(rep.Warnings, "\n"), "push subscriptions cannot be carried") {
		t.Fatalf("missing key not reported: %+v %v", rep.AlertExtras, rep.Warnings)
	}
}
