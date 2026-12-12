package migrate

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// AlertExtrasMigration reports the V1 alert state that is not a destination:
// the reminder interval, browser and phone push, and open problems.
type AlertExtrasMigration struct {
	RemindHours *int   `json:"remindHours,omitempty"`
	PushContact string `json:"pushContact,omitempty"`
	// PushSubscriptions is how many V1 browser/phone subscriptions will be
	// carried; they keep working because the V1 push key is carried too.
	PushSubscriptions int      `json:"pushSubscriptions"`
	PushKey           bool     `json:"pushKey"`
	Notes             []string `json:"notes,omitempty"`
}

// alertExtrasPlan is what Apply stores.
type alertExtrasPlan struct {
	settings *domain.AlertSettings
	vapidDER []byte
	subs     []store.PushSubscription
}

// v1StoredPush is one entry of V1's push.json.
type v1StoredPush struct {
	ID       string `json:"id"`
	Endpoint string `json:"endpoint"`
	P256DH   string `json:"p256dh"`
	Auth     string `json:"auth"`
	Label    string `json:"label"`
	Owner    string `json:"owner"`
}

// migrateAlertExtras reads remind_hours, push.contact, push.json and the push
// key. ac is the alerts block in effect (config.json wins over settings.json).
func migrateAlertExtras(rep *MigrationReport, plan *migrationPlan, ac *v1AlertConfig) {
	ex := &AlertExtrasMigration{}
	rep.AlertExtras = ex
	settings := domain.DefaultAlertSettings()
	changed := false
	if ac != nil && ac.RemindHours != nil {
		h := *ac.RemindHours
		ex.RemindHours = &h
		settings.RemindHours = min(max(h, 0), domain.MaxRemindHours)
		changed = true
	}
	if contact := v1PushContact(rep.Discovered.ConfigPath); contact != "" {
		s := settings
		s.PushContact = contact
		if err := s.Validate(); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("V1 push.contact %q is not valid in V2 (%v); set it again under System → Alerts.", contact, err))
		} else {
			settings.PushContact, ex.PushContact, changed = contact, contact, true
		}
	}
	if changed {
		plan.alertExtras.settings = &settings
	}

	dirs := []string{rep.StateDir}
	if rep.V1Dir != rep.StateDir {
		dirs = append(dirs, rep.V1Dir)
	}
	find := func(name string) string {
		for _, d := range dirs {
			if p := filepath.Join(d, name); fileExists(p) {
				return p
			}
		}
		return ""
	}

	pushPath, keyPath := find("push.json"), find("push-vapid.key")
	var subs []v1StoredPush
	if pushPath != "" {
		raw, err := os.ReadFile(pushPath)
		var doc struct {
			Subscriptions []v1StoredPush `json:"subscriptions"`
		}
		if err == nil {
			err = json.Unmarshal(raw, &doc)
		}
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Could not read V1 browser push subscriptions (%s): %v. Turn push on again on each phone and browser.", pushPath, err))
		} else {
			subs = doc.Subscriptions
		}
	}
	if len(subs) > 0 {
		der, err := readV1PushKey(keyPath)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%d V1 browser/phone push subscriptions cannot be carried: %v. Turn push on again on each device under System → Alerts.", len(subs), err))
			subs = nil
		} else {
			plan.alertExtras.vapidDER = der
			ex.PushKey = true
		}
	}
	for _, s := range subs {
		if !v1PushEndpoint(s.Endpoint) {
			ex.Notes = append(ex.Notes, fmt.Sprintf("Push subscription %q skipped: unsupported V1 push service", s.Label))
			continue
		}
		if err := alerts.ValidatePushSubscription(s.Endpoint, s.P256DH, s.Auth); err != nil {
			ex.Notes = append(ex.Notes, fmt.Sprintf("Push subscription %q skipped: %v", s.Label, err))
			continue
		}
		owner := strings.TrimSpace(s.Owner)
		if owner == "" {
			owner = "admin"
		}
		plan.alertExtras.subs = append(plan.alertExtras.subs, store.PushSubscription{
			Actor: owner, Endpoint: s.Endpoint, P256DH: s.P256DH, Auth: s.Auth, UserAgent: s.Label,
		})
	}
	ex.PushSubscriptions = len(plan.alertExtras.subs)

	if p := find("alerts.json"); p != "" {
		ex.Notes = append(ex.Notes, "Open V1 problems (alerts.json) are not copied: V2 checks everything again within two minutes and raises what is still wrong, so each is announced once more.")
	}
	if len(ex.Notes) > 0 {
		rep.CompatNotes = append(rep.CompatNotes, ex.Notes...)
	}
}

// v1PushContact reads "push": {"contact": ...} from V1's config.json.
func v1PushContact(configPath string) string {
	if configPath == "" {
		return ""
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	var c struct {
		Push *struct {
			Contact string `json:"contact"`
		} `json:"push"`
	}
	if json.Unmarshal(raw, &c) != nil || c.Push == nil {
		return ""
	}
	return strings.TrimSpace(c.Push.Contact)
}

// readV1PushKey returns the PKCS #8 DER of V1's VAPID key (a PEM "PRIVATE
// KEY" file). Browser subscriptions are bound to this key: without it they
// stop working.
func readV1PushKey(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("the V1 push key (push-vapid.key) is missing")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("the V1 push key cannot be read: %w", err)
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("the V1 push key is not a PEM private key")
	}
	if _, err := x509.ParsePKCS8PrivateKey(block.Bytes); err != nil {
		return nil, errors.New("the V1 push key is damaged")
	}
	return block.Bytes, nil
}

// applyAlertExtras stores the settings, the push key and subscriptions.
func applyAlertExtras(ctx context.Context, st *store.Store, plan *migrationPlan) error {
	ex := plan.alertExtras
	if ex.settings != nil {
		if err := st.SaveAlertSettings(ctx, *ex.settings); err != nil {
			return fmt.Errorf("migrate alert settings: %w", err)
		}
	}
	if len(ex.subs) == 0 {
		return nil
	}
	if err := st.ImportVAPIDKey(ctx, ex.vapidDER); err != nil {
		return fmt.Errorf("migrate push key: %w", err)
	}
	for _, s := range ex.subs {
		if _, err := st.SavePushSubscription(ctx, s); err != nil {
			return fmt.Errorf("migrate push subscription: %w", err)
		}
	}
	return nil
}

// Preserve the provider restrictions used when V1 accepted subscriptions.
func v1PushEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "fcm.googleapis.com" || host == "updates.push.services.mozilla.com" ||
		strings.HasSuffix(host, ".push.apple.com") || strings.HasSuffix(host, ".notify.windows.com")
}
