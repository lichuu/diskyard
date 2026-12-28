package cronspec

import (
	"testing"
	"time"
)

func TestParseTimeZone(t *testing.T) {
	for _, spec := range []string{"TZ=UTC", "TZ=", "CRON_TZ=Europe/Berlin", "TZ=UTC\t0 3 * * *", "TZ=UTC ", "TZ=Nope/Nowhere 0 3 * * *"} {
		if _, err := Parse(spec); err == nil {
			t.Errorf("Parse(%q) took it", spec)
		}
	}
	s, err := Parse("TZ=Asia/Kolkata 0 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	if got, want := s.Next(from).UTC(), time.Date(2026, 12, 27, 21, 30, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("next run at %s, want %s", got, want)
	}
}

func TestParseWithoutTimeZone(t *testing.T) {
	for spec, ok := range map[string]bool{"0 3 * * *": true, "@daily": true, "@every 90s": true, "": false, "* * * *": false} {
		if _, err := Parse(spec); (err == nil) != ok {
			t.Errorf("Parse(%q): %v", spec, err)
		}
	}
}
