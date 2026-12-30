package auth

import (
	"strings"
	"testing"
	"time"
)

func TestOIDCStateIsGoodOnceInTimeAndOnlyHere(t *testing.T) {
	m, other := NewManager(nil), NewManager(nil)
	now := time.Now()
	state := m.newOIDCState(now)
	body, sig, _ := strings.Cut(state, ".")
	otherBody, _, _ := strings.Cut(m.newOIDCState(now), ".")
	for name, bad := range map[string]string{
		"empty":            "",
		"unsigned":         body,
		"cut":              state[:len(state)-1],
		"longer":           state + "A",
		"another's body":   otherBody + "." + sig,
		"another server's": other.newOIDCState(now),
	} {
		if m.takeOIDCState(bad, now) {
			t.Errorf("%s state %q was taken", name, bad)
		}
	}
	if m.takeOIDCState(state, now.Add(oidcSignInTime+2*time.Second)) {
		t.Error("taken after its time")
	}
	if !m.takeOIDCState(state, now.Add(oidcSignInTime-2*time.Second)) {
		t.Error("refused in time")
	}
	if m.takeOIDCState(state, now) {
		t.Error("taken twice")
	}
	if v, n := m.oidcSecrets(state); v == n || len(v) != 43 || strings.Contains(state, v) {
		t.Errorf("verifier %q, nonce %q", v, n)
	}
	for range maxOIDCUsed + 50 {
		if !m.takeOIDCState(m.newOIDCState(now), now) {
			t.Fatal("refused a fresh one")
		}
	}
	if len(m.oidcUsed) > maxOIDCUsed {
		t.Errorf("%d states remembered", len(m.oidcUsed))
	}
}
