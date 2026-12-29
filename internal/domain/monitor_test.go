package domain

import (
	"strings"
	"testing"
)

func TestMonitorError(t *testing.T) {
	for in, want := range map[string]string{
		"disk gone": "disk gone",
		"copy to rest:https://alice:hunter2@backup.example/nas failed":  "copy to rest:https://***@backup.example/nas failed",
		strings.Repeat("ü", 400):                                        strings.Repeat("ü", 300),
		"copy to rest:https://alice:hunter@2@backup.example/nas failed": "copy to rest:https://***@backup.example/nas failed",
		// The cut would fall inside the password.
		strings.Repeat("x", 280) + " https://alice:hunter2hunter2@backup.example": strings.Repeat("x", 280) + " https://***@backup.",
	} {
		if got := MonitorError(in); got != want {
			t.Errorf("MonitorError(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMonitorErrorIsOneLineWithoutBackslashes(t *testing.T) {
	got := MonitorError("Job \"Offsite\" failed:\n\texit status 1\r\n\x00see C:\\new\\data  at 56 °C\n")
	if want := `Job "Offsite" failed: exit status 1 see C:/new/data at 56 °C`; got != want {
		t.Errorf("MonitorError = %q, want %q", got, want)
	}
}
