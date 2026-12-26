package store_test

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"diskyard/internal/store"
)

// A pool or disk can have any name, so a prefix is text and never a pattern.
func TestQueryMetricSeries(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	names := []string{"a", "a%b", "a%b:1", "aXb", "a_b", "a_b:1", "a*", `a\`, "a'b", "A_b", "é", "é1", "ê", "\U0010ffff", "\U0010ffff1", "z"}
	for i, name := range names {
		for _, ts := range []int64{300, 100, 200} {
			if err := st.InsertMetric(ctx, ts, "raw", name, float64(i), float64(ts)); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.InsertMetric(ctx, 200, "hourly", name, 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"a_old", "other tier"} {
		tier := map[string]string{"a_old": "raw", "other tier": "daily"}[name]
		if err := st.InsertMetric(ctx, 50, tier, name, 1, 1); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		prefix string
		only   []string
		want   []string
	}{
		{"", nil, names},
		{"a%", nil, []string{"a%b", "a%b:1"}},
		{"a_b", nil, []string{"a_b", "a_b:1"}},
		{"a_", nil, []string{"a_b", "a_b:1"}}, // a_old has no point in the span
		{"a*", nil, []string{"a*"}},
		{`a\`, nil, []string{`a\`}},
		{"a'", nil, []string{"a'b"}},
		{"é", nil, []string{"é", "é1"}},
		{"\U0010ffff", nil, []string{"\U0010ffff", "\U0010ffff1"}},
		{"nothing", nil, nil},
		{"zz", nil, nil},
		{"", []string{"z", "a_b", "z", "missing"}, []string{"a_b", "z"}},
		{"a", []string{"z", "a_b"}, []string{"a_b"}},
	} {
		got, err := st.QueryMetricSeries(ctx, "raw", 200, tc.prefix, tc.only)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil {
			t.Fatalf("prefix %q: a nil map is null in JSON", tc.prefix)
		}
		var have []string
		for name, pts := range got {
			have = append(have, name)
			if len(pts) != 2 || pts[0].TS != 200 || pts[1].TS != 300 || pts[1].Max != 300 || pts[0].Mean != float64(slices.Index(names, name)) {
				t.Errorf("prefix %q: points of %q = %+v", tc.prefix, name, pts)
			}
		}
		want := slices.Clone(tc.want)
		slices.Sort(have)
		slices.Sort(want)
		if !reflect.DeepEqual(have, want) {
			t.Errorf("prefix %q only %q = %q, want %q", tc.prefix, tc.only, have, want)
		}
	}
}
