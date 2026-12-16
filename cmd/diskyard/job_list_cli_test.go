package main

import (
	"bytes"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestJobListTable(t *testing.T) {
	var out bytes.Buffer
	err := renderJobsTable(&out, []domain.Job{
		{ID: "a1", Name: "Nightly backup", Schedule: "0 2 * * *", Enabled: true, LastRun: &domain.JobRun{Status: "ok", StartedAt: "2026-12-11T02:00:00Z"}},
		{ID: "b2", Name: "Scrub", Schedule: "@weekly", LastRun: &domain.JobRun{Status: "canceled"}},
		{ID: "c3", Name: "Check", Enabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("want a heading and 3 jobs, got:\n%s", out.String())
	}
	for i, want := range [][]string{
		{"ID", "NAME", "SCHEDULE", "LAST RUN"},
		{"a1", "Nightly backup", "0 2 * * *", "successful, 2026-12-1"},
		{"b2", "Scrub", "@weekly (paused)", "stopped"},
		{"c3", "Check", "by hand", "never"},
	} {
		for _, w := range want {
			if !strings.Contains(lines[i], w) {
				t.Errorf("line %d: no %q in %q", i, w, lines[i])
			}
		}
	}
}
