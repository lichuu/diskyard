package domain_test

import (
	"testing"

	"diskyard/internal/domain"
)

func TestJudgeUncorrectableErrors(t *testing.T) {
	t.Parallel()
	n := func(v int64) *int64 { return &v }
	cases := []struct {
		name               string
		disk               domain.Disk
		acked              *int64
		wantHealth, wantLH string
		wantNote           string
	}{
		{name: "none reported stays ok", disk: domain.Disk{Health: "ok", UncorrectableErrors: n(0)}, wantHealth: "ok"},
		{name: "not reported stays ok", disk: domain.Disk{Health: "ok"}, wantHealth: "ok"},
		{name: "a count no one acknowledged is a warning", disk: domain.Disk{Health: "ok", UncorrectableErrors: n(214)},
			wantHealth: "warning", wantNote: "214 reported uncorrectable errors"},
		{name: "one error", disk: domain.Disk{Health: "ok", UncorrectableErrors: n(1)},
			wantHealth: "warning", wantNote: "1 reported uncorrectable error"},
		{name: "the acknowledged count is ok", disk: domain.Disk{Health: "ok", UncorrectableErrors: n(214)}, acked: n(214), wantHealth: "ok"},
		{name: "more than acknowledged is a warning again", disk: domain.Disk{Health: "ok", UncorrectableErrors: n(215)}, acked: n(214),
			wantHealth: "warning", wantNote: "215 reported uncorrectable errors"},
		{name: "joins other warnings", disk: domain.Disk{Health: "warning", HealthNote: "8 reallocated sectors", UncorrectableErrors: n(3)},
			wantHealth: "warning", wantNote: "8 reallocated sectors; 3 reported uncorrectable errors"},
		{name: "joins a failing drive's note", disk: domain.Disk{Health: "failing", HealthNote: "The drive reports it is failing its SMART health check", UncorrectableErrors: n(3)},
			wantHealth: "failing", wantNote: "The drive reports it is failing its SMART health check; 3 reported uncorrectable errors"},
		{name: "a sleeping drive's last reading", disk: domain.Disk{Health: "asleep", LastHealth: "ok", UncorrectableErrors: n(3)},
			wantHealth: "asleep", wantLH: "warning", wantNote: "3 reported uncorrectable errors"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := tc.disk
			domain.JudgeUncorrectableErrors(&d, tc.acked)
			if d.Health != tc.wantHealth || d.LastHealth != tc.wantLH || d.HealthNote != tc.wantNote {
				t.Fatalf("got %q/%q %q, want %q/%q %q", d.Health, d.LastHealth, d.HealthNote, tc.wantHealth, tc.wantLH, tc.wantNote)
			}
			if tc.acked != nil && (d.UncorrectableErrorsAcknowledged == nil || *d.UncorrectableErrorsAcknowledged != *tc.acked) {
				t.Fatalf("acknowledged = %v", d.UncorrectableErrorsAcknowledged)
			}
		})
	}
}
