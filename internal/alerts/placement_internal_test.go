package alerts

// The verdict-to-alert mapping, checked one verdict kind at a time: what
// level each verdict raises, what the words say, and that the only promise is
// the enforced one: moves are refused, writes are not stopped.

import (
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

func TestPlacementBranchAlertMapping(t *testing.T) {
	w := driver.PlacementRuleWatch{ID: "r1", ClientPath: "/srv/imports"}
	for _, tc := range []struct {
		kind    domain.VerdictKind
		level   string
		blocked bool
	}{
		{domain.VerdictSame, "", false},
		{domain.VerdictWrong, "critical", true},
		{domain.VerdictMissing, "critical", true},
		{domain.VerdictNotMounted, "critical", true},
		{domain.VerdictAmbiguous, "critical", true},
		{domain.VerdictDegraded, "warning", false},
		{domain.VerdictReadOnly, "warning", false},
	} {
		level, msg := placementBranchAlert(w, driver.PlacementBranchWatch{
			Dir: "/mnt/fast/imports", Tier: "primary",
			Verdict: domain.Verdict{Kind: tc.kind, Reason: "the filesystem uuid is different."},
		})
		if level != tc.level {
			t.Errorf("%s: level %q, want %q", tc.kind, level, tc.level)
		}
		if tc.level == "" {
			if msg != "" {
				t.Errorf("%s: same storage must say nothing, got %q", tc.kind, msg)
			}
			continue
		}
		if !strings.Contains(msg, "the filesystem uuid is different") {
			t.Errorf("%s: reason lost: %q", tc.kind, msg)
		}
		if !strings.Contains(msg, "primary branch /mnt/fast/imports") || !strings.Contains(msg, "/srv/imports") {
			t.Errorf("%s: message must name the folder and branch: %q", tc.kind, msg)
		}
		if strings.Contains(msg, "..") {
			t.Errorf("%s: doubled punctuation in %q", tc.kind, msg)
		}
		blocked := strings.Contains(msg, "Moves for this folder are refused until this is resolved; writes are not stopped.")
		if blocked != tc.blocked {
			t.Errorf("%s: blocked promise present=%v, want %v (%q)", tc.kind, blocked, tc.blocked, msg)
		}
	}
}

// A verdict kind this build has never heard of is not "same": it fails
// closed, as critical, because an unconfirmed folder is not an approved one.
func TestPlacementBranchAlertUnknownVerdictFailsClosed(t *testing.T) {
	level, msg := placementBranchAlert(driver.PlacementRuleWatch{ID: "r", ClientPath: "/srv/x"},
		driver.PlacementBranchWatch{Dir: "/mnt/a", Tier: "primary", Verdict: domain.Verdict{Kind: "something-new"}})
	if level != "critical" || !strings.Contains(msg, "cannot be confirmed") {
		t.Fatalf("unknown verdict must fail closed: %q %q", level, msg)
	}
}

func TestPlacementViewAlert(t *testing.T) {
	if level, _ := placementViewAlert(driver.PlacementRuleWatch{ID: "r", ViewOK: true}); level != "" {
		t.Fatalf("a view that is up must raise nothing, got %q", level)
	}
	level, msg := placementViewAlert(driver.PlacementRuleWatch{ID: "r", ClientPath: "/srv/x", ViewReason: "/srv/x is not mounted"})
	if level != "critical" {
		t.Fatalf("a view that is not up as recorded is critical, got %q", level)
	}
	if !strings.Contains(msg, "/srv/x is not mounted") || !strings.Contains(msg, "/srv/x") {
		t.Fatalf("view alert lost the reason or the path: %q", msg)
	}
	if _, msg := placementViewAlert(driver.PlacementRuleWatch{ID: "r", ClientPath: "/srv/x"}); !strings.Contains(msg, "no reason was given") {
		t.Fatalf("a view problem without a reason must still be readable: %q", msg)
	}
}
