package alerts

import (
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

func jobFinishedAt(schedule string, finished time.Time) domain.Job {
	return domain.Job{
		ID: "j", Name: "J", Kind: "backup.restic", Schedule: schedule, Enabled: true,
		LastRun: &domain.JobRun{Status: "ok", FinishedAt: finished.UTC().Format(time.RFC3339Nano)},
	}
}

// A weekday-only job that last succeeded on Friday is not overdue over the
// weekend; it becomes overdue only after Monday's run has been missed by a
// full interval.
func TestCheckJobOverdueWeekdaySchedule(t *testing.T) {
	fri := time.Date(2026, 12, 11, 3, 10, 0, 0, time.Local) // Friday
	j := jobFinishedAt("0 3 * * 1-5", fri)
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{
		{fri.Add(47 * time.Hour), false},                          // Sunday 02:10
		{time.Date(2026, 12, 13, 23, 0, 0, 0, time.Local), false}, // Sunday night
		{time.Date(2026, 12, 14, 12, 0, 0, 0, time.Local), false}, // Monday midday
		{time.Date(2026, 12, 15, 3, 30, 0, 0, time.Local), true},  // Tuesday after Monday's run missed
		{time.Date(2026, 12, 14, 3, 0, 0, 0, time.Local).Add(-time.Minute), false},
	} {
		if got, _ := checkJobOverdue(j, tc.now); got != tc.want {
			t.Errorf("now=%s overdue=%v want %v", tc.now.Format(time.RFC1123), got, tc.want)
		}
	}
}

func TestCheckJobOverdueDailyAndMinimum(t *testing.T) {
	fin := time.Date(2026, 12, 1, 2, 5, 0, 0, time.Local)
	daily := jobFinishedAt("0 2 * * *", fin)
	if got, _ := checkJobOverdue(daily, fin.Add(47*time.Hour)); got {
		t.Fatal("daily job overdue before the second missed run")
	}
	if got, _ := checkJobOverdue(daily, fin.Add(48*time.Hour)); !got {
		t.Fatal("daily job not overdue after two missed runs")
	}
	fin15 := time.Date(2026, 12, 1, 10, 1, 0, 0, time.Local)
	freq := jobFinishedAt("*/15 * * * *", fin15)
	if got, _ := checkJobOverdue(freq, fin15.Add(90*time.Minute)); got {
		t.Fatal("frequent job overdue inside the 2h minimum")
	}
	if got, _ := checkJobOverdue(freq, fin15.Add(2*time.Hour+time.Minute)); !got {
		t.Fatal("frequent job not overdue after 2h")
	}
}

func TestDiskNameFromAlertKey(t *testing.T) {
	for key, want := range map[string]string{
		"disk:sda:failing":     "sda",
		"disk:nvme0n1:temp":    "nvme0n1",
		"pool:zfs:tank:state":  "",
		"disk:":                "",
		"storage:inspection-x": "",
	} {
		if got := diskNameFromAlertKey(key); got != want {
			t.Errorf("diskNameFromAlertKey(%q) = %q, want %q", key, got, want)
		}
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("dial tcp: connection refused")
}

// Client errors must not echo the URL: for Telegram, Discord, Slack and
// Healthchecks the URL path is the credential.
func TestDeliveryErrorsRedactCredentialURLs(t *testing.T) {
	e := &Engine{client: &http.Client{Transport: failingTransport{}}}
	const secretPath = "/bot123456:AAH-SECRET-TOKEN/sendMessage"
	err := e.deliver(t.Context(), domain.AlertRoute{Kind: "telegram", Endpoint: "https://api.telegram.org" + secretPath}, "", "x")
	if err == nil {
		t.Fatal("expected delivery error")
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error leaks credential URL: %v", err)
	}
	if !strings.Contains(err.Error(), "api.telegram.org") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("error lost useful context: %v", err)
	}
}

// The Pushover app token must come from the encrypted secret only; route
// Config is readable by any "read" principal.
func TestPushoverIgnoresPlaintextConfigToken(t *testing.T) {
	e := &Engine{client: &http.Client{Transport: failingTransport{}}}
	err := e.deliver(t.Context(), domain.AlertRoute{
		Kind: "pushover", Endpoint: "uUserKey", Config: map[string]string{"token": "plaintext"},
	}, "", "x")
	if err == nil || !strings.Contains(err.Error(), "requires app token") {
		t.Fatalf("expected missing-token error, got %v", err)
	}
}

func TestIsPublicAddrSpecialRanges(t *testing.T) {
	for _, s := range []string{
		"0.1.2.3", "192.0.0.8", "198.18.0.1", "240.0.0.1", "255.255.255.255",
		"64:ff9b::a9fe:a9fe", // NAT64 of 169.254.169.254
		"64:ff9b::7f00:1",    // NAT64 of 127.0.0.1
		"2002:c0a8:0101::1",  // 6to4 of 192.168.1.1
		"::ffff:10.0.0.1", "fd00::1", "100.64.1.1", "2001:db8::1",
	} {
		if isPublicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s classified as public", s)
		}
	}
	for _, s := range []string{"142.250.1.1", "2a00:1450:4001::1", "64:ff9b::8efa:101", "2002:8efa:0101::1"} {
		if !isPublicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s classified as non-public", s)
		}
	}
}
