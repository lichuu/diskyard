package domain_test

import (
	"reflect"
	"testing"

	"diskyard/internal/domain"
)

func TestResolvePlacementBudgets(t *testing.T) {
	folder := func(client, pPool string, pReserve, recovery int64, sPool string, sReserve int64) domain.PlacementRule {
		return domain.PlacementRule{
			ClientPath:          client,
			Primary:             domain.PlacementTier{Directories: []string{pPool + "/imports"}, ReserveBytes: pReserve},
			Secondary:           &domain.PlacementTier{Directories: []string{sPool + "/imports"}, ReserveBytes: sReserve},
			Direction:           "to_primary",
			RecoveryTargetBytes: recovery,
		}
	}
	// A tier's directories name their pool by their first path component.
	poolOf := func(dirs []string) string {
		if len(dirs) == 0 || len(dirs[0]) < 2 {
			return ""
		}
		switch dirs[0][1:2] {
		case "f":
			return "pool-fast"
		case "a":
			return "pool-archive"
		}
		return ""
	}
	cases := []struct {
		name    string
		rules   []domain.PlacementRule
		want    []domain.PlacementBudget
		wantErr string
	}{
		{
			name:  "one rule gives each pool its budget",
			rules: []domain.PlacementRule{folder("/srv/a", "/f", 1000, 2000, "/a", 500)},
			want: []domain.PlacementBudget{
				{PoolID: "pool-archive", ReserveBytes: 500},
				{PoolID: "pool-fast", ReserveBytes: 1000, RecoveryTargetBytes: 2000},
			},
		},
		{
			name: "rules agreeing on a pool merge into one budget",
			rules: []domain.PlacementRule{
				folder("/srv/a", "/f", 1000, 2000, "/a", 500),
				folder("/srv/b", "/f", 1000, 2000, "/a", 500),
			},
			want: []domain.PlacementBudget{
				{PoolID: "pool-archive", ReserveBytes: 500},
				{PoolID: "pool-fast", ReserveBytes: 1000, RecoveryTargetBytes: 2000},
			},
		},
		{
			name: "two reserves for one pool conflict",
			rules: []domain.PlacementRule{
				folder("/srv/a", "/f", 1000, 2000, "/a", 500),
				folder("/srv/b", "/f", 3000, 2000, "/a", 500),
			},
			wantErr: "folder /srv/a (primary) and folder /srv/b (primary) ask pool pool-fast for different reserves (1000 and 3000 bytes); a pool has one reserve for every folder on it",
		},
		{
			name: "two recovery targets for one pool conflict",
			rules: []domain.PlacementRule{
				folder("/srv/a", "/f", 1000, 2000, "/a", 500),
				folder("/srv/b", "/f", 1000, 9000, "/a", 500),
			},
			wantErr: "folder /srv/a (primary) and folder /srv/b (primary) ask pool pool-fast for different recovery targets (2000 and 9000 bytes); a pool has one recovery target for every folder on it",
		},
		{
			name:    "both tiers on one pool with different reserves conflict",
			rules:   []domain.PlacementRule{folder("/srv/a", "/f", 1000, 0, "/f", 2000)},
			wantErr: "folder /srv/a (primary) and folder /srv/a (secondary) ask pool pool-fast for different reserves (1000 and 2000 bytes); a pool has one reserve for every folder on it",
		},
		{
			name:  "a zero value proposes nothing",
			rules: []domain.PlacementRule{{ClientPath: "/srv/c", Primary: domain.PlacementTier{Directories: []string{"/f/imports"}}}},
			want:  []domain.PlacementBudget{},
		},
		{
			name: "an unknown pool is left out",
			rules: []domain.PlacementRule{{ClientPath: "/srv/c", Primary: domain.PlacementTier{
				Directories: []string{"/u/imports"}, ReserveBytes: 1000,
			}}},
			want: []domain.PlacementBudget{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := domain.ResolvePlacementBudgets(tc.rules, poolOf)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("got %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
