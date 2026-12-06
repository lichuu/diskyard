package app

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func codeOf(err error) string {
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

func TestKeyCreateVerifyRevoke(t *testing.T) {
	f := newFixture(t)
	actx := WithActor(ctx, Actor{Name: "admin", Via: "web"})
	if keys, err := f.app.Keys(); err != nil || len(keys) != 0 {
		t.Fatalf("no file should be no keys: %v %v", keys, err)
	}
	key, info, err := f.app.CreateKey(actx, "backup-script", "")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^dy_[a-z2-7]{52}$`).MatchString(key) {
		t.Fatalf("key %q", key)
	}
	if info.Role != KeyRoleViewer || info.Name != "backup-script" || !strings.HasPrefix(key, info.Prefix) || len(info.Prefix) != 10 ||
		info.LastUsedAt != nil || info.CreatedAt.IsZero() || !regexp.MustCompile(`^[a-z2-7]{8}$`).MatchString(info.ID) {
		t.Fatalf("info %+v", info)
	}
	fi, err := os.Stat(f.app.KeysPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("keys.json mode: %v %v", fi, err)
	}
	data, _ := os.ReadFile(f.app.KeysPath())
	if bytes.Contains(data, []byte(key)) || bytes.Contains(data, []byte(key[len(info.Prefix):])) {
		t.Fatal("the key itself is stored")
	}

	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	got, ok, err := f.app.AuthenticateKey(key, now)
	if err != nil || !ok || got.ID != info.ID || got.Role != KeyRoleViewer {
		t.Fatalf("verify: %+v %v %v", got, ok, err)
	}
	for _, wrong := range []string{"", key + "x", key[:len(key)-1], strings.ToUpper(key), "dy_" + strings.Repeat("a", 52)} {
		if _, ok, err := f.app.AuthenticateKey(wrong, now); ok || err != nil {
			t.Errorf("%q accepted (%v)", wrong, err)
		}
	}

	admin, _, err := f.app.CreateKey(actx, "Assistant", KeyRoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.app.CreateKey(actx, "assistant", KeyRoleViewer); codeOf(err) != CodeInvalid {
		t.Fatalf("duplicate name (case-insensitive): %v", err)
	}
	for _, bad := range [][2]string{{"", "viewer"}, {"has space", "viewer"}, {"-dash", "viewer"}, {strings.Repeat("a", 64), "viewer"}, {"ok", "root"}} {
		if _, _, err := f.app.CreateKey(actx, bad[0], bad[1]); codeOf(err) != CodeInvalid {
			t.Errorf("%q %q: %v", bad[0], bad[1], err)
		}
	}
	keys, _ := f.app.Keys()
	if len(keys) != 2 || keys[0].Name != "Assistant" || keys[1].Name != "backup-script" {
		t.Fatalf("list %+v", keys)
	}

	if err := f.app.RevokeKey(actx, info.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := f.app.AuthenticateKey(key, now); ok {
		t.Fatal("a revoked key still works")
	}
	if _, ok, _ := f.app.AuthenticateKey(admin, now); !ok {
		t.Fatal("revoking one key revoked another")
	}
	if err := f.app.RevokeKey(actx, info.ID); codeOf(err) != CodeNotFound {
		t.Fatalf("revoke twice: %v", err)
	}
	if err := f.app.RevokeKeyNamed(actx, "ASSISTANT"); err != nil {
		t.Fatal(err)
	}

	var got2 []string
	for _, e := range auditLines(t, f.app) {
		got2 = append(got2, e.Action+" "+e.Target+" "+e.Outcome+" "+e.Actor)
	}
	want := []string{
		"key.create backup-script (viewer) ok admin",
		"key.create Assistant (admin) ok admin",
		"key.create assistant (viewer) invalid admin",
		"key.create  (viewer) invalid admin",
		"key.create has space (viewer) invalid admin",
		"key.create -dash (viewer) invalid admin",
		"key.create " + strings.Repeat("a", 64) + " (viewer) invalid admin",
		"key.create ok (root) invalid admin",
		"key.revoke backup-script (viewer) ok admin",
		"key.revoke " + info.ID + " not_found admin",
		"key.revoke Assistant (admin) ok admin",
	}
	if strings.Join(got2, "\n") != strings.Join(want, "\n") {
		t.Fatalf("audit:\n%s\nwant\n%s", strings.Join(got2, "\n"), strings.Join(want, "\n"))
	}
	audit, _ := os.ReadFile(f.app.AuditPath())
	if bytes.Contains(audit, []byte(key[3:])) || bytes.Contains(audit, []byte(admin[3:])) {
		t.Fatal("a key reached the audit log")
	}
}

func TestKeyLimit(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < MaxKeys; i++ {
		if _, _, err := f.app.CreateKey(ctx, fmt.Sprintf("k%d", i), ""); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := f.app.CreateKey(ctx, "one-too-many", "")
	if codeOf(err) != CodeInvalid || !strings.Contains(err.Error(), "32") {
		t.Fatalf("33rd key: %v", err)
	}
}

func TestKeysFileDamaged(t *testing.T) {
	for name, content := range map[string]string{
		"not json":      "{",
		"null":          "null",
		"no list":       `{}`,
		"unknown field": `{"keys":[],"extra":1}`,
		"trailing":      `{"keys":[]} {}`,
		"bad entry":     `{"keys":[{"id":"abcdefgh","name":"x","role":"root","prefix":"dy_abcdefg","hash":"` + strings.Repeat("0", 64) + `","createdAt":"2026-01-01T00:00:00Z","lastUsedAt":null}]}`,
		"short hash":    `{"keys":[{"id":"abcdefgh","name":"x","role":"viewer","prefix":"dy_abcdefg","hash":"00","createdAt":"2026-01-01T00:00:00Z","lastUsedAt":null}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if err := os.WriteFile(f.app.KeysPath(), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := f.app.Keys(); codeOf(err) != CodeInternal || !strings.Contains(err.Error(), "damaged") {
				t.Errorf("list: %v", err)
			}
			if _, _, err := f.app.AuthenticateKey("dy_x", time.Now()); err == nil {
				t.Error("verify read a damaged file as no keys")
			}
			if _, _, err := f.app.CreateKey(ctx, "new", ""); err == nil {
				t.Error("create saved over a damaged file")
			}
			if data, _ := os.ReadFile(f.app.KeysPath()); string(data) != content {
				t.Error("the damaged file was changed")
			}
		})
	}
}

func TestKeyLastUsedAtMostOnceAMinute(t *testing.T) {
	f := newFixture(t)
	var logs bytes.Buffer
	f.app.Log = log.New(&logs, "", 0)
	key, _, err := f.app.CreateKey(ctx, "k", "")
	if err != nil {
		t.Fatal(err)
	}
	stamp := func() *time.Time {
		keys, err := f.app.Keys()
		if err != nil {
			t.Fatal(err)
		}
		return keys[0].LastUsedAt
	}
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	if _, ok, _ := f.app.AuthenticateKey(key, t0); !ok {
		t.Fatal("refused")
	}
	if got := stamp(); got == nil || !got.Equal(t0) {
		t.Fatalf("first use: %v", got)
	}
	mod := func() time.Time {
		fi, err := os.Stat(f.app.KeysPath())
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime()
	}
	before := mod()
	time.Sleep(20 * time.Millisecond)
	for i := 1; i < 60; i++ {
		_, _, _ = f.app.AuthenticateKey(key, t0.Add(time.Duration(i)*time.Second))
	}
	if !mod().Equal(before) || !stamp().Equal(t0) {
		t.Fatal("lastUsedAt was written again within a minute")
	}
	_, _, _ = f.app.AuthenticateKey(key, t0.Add(time.Minute))
	if got := stamp(); !got.Equal(t0.Add(time.Minute)) {
		t.Fatalf("after a minute: %v", got)
	}

	// While a change holds the lock the update is skipped, not waited for.
	unlock, err := f.app.Store.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, ok, _ := f.app.AuthenticateKey(key, t0.Add(3*time.Minute)); !ok || time.Since(start) > time.Second {
		t.Fatal("a held lock held up the request")
	}
	unlock()
	if got := stamp(); !got.Equal(t0.Add(time.Minute)) {
		t.Fatalf("written without the lock: %v", got)
	}

	// A write that fails does not fail the request, and is tried at most
	// once a minute.
	if os.Geteuid() == 0 {
		return // root writes into a read-only directory
	}
	dir := filepath.Dir(f.app.KeysPath())
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, ok, err := f.app.AuthenticateKey(key, t0.Add(5*time.Minute)); !ok || err != nil {
		t.Fatalf("a failed write failed the request: %v %v", ok, err)
	}
	_, _, _ = f.app.AuthenticateKey(key, t0.Add(5*time.Minute+30*time.Second))
	if n := strings.Count(logs.String(), "could not be recorded"); n != 1 {
		t.Fatalf("%d warnings:\n%s", n, logs.String())
	}
}
