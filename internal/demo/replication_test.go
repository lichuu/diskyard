package demo

import (
	"errors"
	"strings"
	"testing"

	"diskyard/internal/app"
)

// The demo opens with one healthy replication; a run finds the copy up to
// date, and a reset puts it back as it was. A visitor cannot change it.
func TestDemoReplication(t *testing.T) {
	a, _ := open(t)
	check := func(when string) {
		t.Helper()
		v, err := a.Replications(ctx)
		if err != nil || len(v.Replications) != 1 {
			t.Fatalf("%s: %+v %v", when, v, err)
		}
		r := v.Replications[0]
		if r.Share != "media" || r.Kind != "zfs" || !r.Trusted || r.Reason != "" || len(r.Problems) != 0 || r.LastRun == nil ||
			r.LastRun.Outcome != "ok" || !r.Schedule.AfterSnapshots || r.Behind || r.BehindSeconds == nil || *r.BehindSeconds != 0 {
			t.Fatalf("%s: %+v", when, r)
		}
	}
	check("open")
	// A manual snapshot is not one the copy must have: a run sends
	// nothing new and says so.
	if _, err := a.CreateSnapshot(ctx, "media"); err != nil {
		t.Fatal(err)
	}
	tk, err := a.ReplicationTask(ctx, "media")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := tk.Run(ctx)
	if err != nil || rec.Outcome != "ok" || !strings.Contains(rec.Result, "up to date") {
		t.Fatalf("run %+v %v", rec, err)
	}
	if _, err := Reset(ctx, a); err != nil {
		t.Fatal(err)
	}
	check("reset")
	_, err = a.SaveReplication(ctx, "media", app.ReplicationInput{Share: "media", Target: replicationsConfig[0].Target})
	var ae *app.Error
	if !errors.As(err, &ae) || ae.Code != app.CodeInvalid {
		t.Fatalf("change in the demo: %v", err)
	}
}
