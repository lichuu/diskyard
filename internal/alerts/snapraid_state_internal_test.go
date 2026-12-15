package alerts

import (
	"testing"

	"diskyard/internal/domain"
)

func TestSnapRAIDAlertFitsWhatIsWrong(t *testing.T) {
	members := func(parity string) []domain.PoolMember {
		return []domain.PoolMember{{Name: "parity", State: parity}, {Name: "disk1", State: "online"}}
	}
	for name, tc := range map[string]struct {
		state, parity  string
		problems       []string
		level, message string
	}{
		"fine":         {"online", "online", nil, "", ""},
		"needs a sync": {"degraded", "online", []string{"other", domain.SnapRAIDOutOfDate}, "warning", domain.SnapRAIDOutOfDate},
		"unchecked":    {"degraded", "online", []string{domain.SnapRAIDUnchecked + " (exit code 1)"}, "warning", "SnapRAID parity could not be checked (exit code 1)"},
		"disk gone":    {"degraded", "faulted", []string{domain.SnapRAIDOutOfDate}, "critical", "SnapRAID is missing parity"},
		"data errors":  {"faulted", "online", []string{domain.SnapRAIDOutOfDate}, "critical", "SnapRAID found errors in the array"},
		"unknown":      {"degraded", "online", []string{"SnapRAID: DANGER!"}, "critical", "SnapRAID reports a problem with the array"},
	} {
		var g gathered
		snapRAIDState(domain.Pool{Kind: "snapraid", Name: "snapraid", State: tc.state, Members: members(tc.parity)}, tc.problems, &g)
		if tc.level == "" {
			if len(g.problems) != 0 {
				t.Errorf("%s: %+v", name, g.problems)
			}
			continue
		}
		if len(g.problems) != 1 || g.problems[0].Level != tc.level || g.problems[0].Message != tc.message || g.problems[0].Key != "pool:snapraid:snapraid:state" {
			t.Errorf("%s: %+v", name, g.problems)
		}
	}
}
