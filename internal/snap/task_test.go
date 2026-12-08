package snap

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// memHost is a share's dataset in memory.
type memHost struct {
	kind    string
	snaps   map[string]bool
	failDel map[string]bool
	failNew bool
}

func (h *memHost) InspectFolder(_ context.Context, path string) (system.Volume, error) {
	v := system.Volume{Path: path, Kind: h.kind, Filesystem: "zfs"}
	if h.kind == system.KindDataset {
		v.Dataset = "tank/media"
	} else {
		v.Filesystem = "ext4"
	}
	return v, nil
}

func (h *memHost) ListSnapshots(context.Context, system.Volume) ([]system.VolumeSnapshot, error) {
	var out []system.VolumeSnapshot
	for n := range h.snaps {
		out = append(out, system.VolumeSnapshot{Name: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (h *memHost) TakeSnapshot(_ context.Context, _ system.Volume, name string) error {
	if h.failNew {
		return errors.New("out of space")
	}
	h.snaps[name] = true
	return nil
}

func (h *memHost) RemoveSnapshot(_ context.Context, _ system.Volume, name string) error {
	if h.failDel[name] {
		return errors.New("dataset is busy")
	}
	delete(h.snaps, name)
	return nil
}

func newTask(t *testing.T, h *memHost, now time.Time) *Task {
	t.Helper()
	return &Task{
		Share: "Media", Path: "/tank/media", StateDir: t.TempDir(), Host: h,
		Entry: system.SnapshotConfig{Share: "Media", Keep: system.SnapshotKeep{Hourly: 2}},
		Now:   func() time.Time { return now },
	}
}

func TestTaskRun(t *testing.T) {
	now := at("2026-07-16T10:05:00Z")
	other := "autosnap_2026-07-16_09:00:00_hourly"
	manual := model.SnapshotName(model.SnapManual, at("2026-07-15T08:00:00Z"))
	h := &memHost{kind: system.KindDataset, snaps: map[string]bool{other: true, manual: true}}
	for _, n := range names(model.SnapHourly, "2026-07-16T07:00:00Z", "2026-07-16T08:00:00Z", "2026-07-16T09:00:00Z") {
		h.snaps[n] = true
	}
	task := newTask(t, h, now)
	rec, err := task.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	took := model.SnapshotName(model.SnapHourly, now)
	if rec.Outcome != OutcomeOK || rec.Snapshot != took || rec.Period != model.SnapHourly || len(rec.Removed) != 2 {
		t.Fatalf("%+v", rec)
	}
	if !h.snaps[took] || !h.snaps[other] || !h.snaps[manual] || len(h.snaps) != 4 {
		t.Errorf("left %v", h.snaps)
	}
	if !strings.HasPrefix(rec.Result, "Took "+took+". Removed 2 old snapshots; 2 scheduled snapshots are kept.") {
		t.Errorf("result %q", rec.Result)
	}
	hist, err := ReadHistory(task.Dir())
	if err != nil || len(hist) != 1 || hist[0].Snapshot != took {
		t.Errorf("history %v %v", hist, err)
	}
	if r, err := ReadRecord(task.Dir()); err != nil || r.Outcome != OutcomeOK || r.Finished == nil {
		t.Errorf("record %+v %v", r, err)
	}

	// The same hour again: nothing is due, nothing to prune.
	rec, _ = task.Run(context.Background())
	if rec.Outcome != OutcomeOK || rec.Snapshot != "" || rec.Result != "No snapshot was due. 2 scheduled snapshots are kept." {
		t.Errorf("again: %+v", rec)
	}
}

func TestTaskRunWarnings(t *testing.T) {
	now := at("2026-07-16T10:05:00Z")
	old := names(model.SnapHourly, "2026-07-16T07:00:00Z", "2026-07-16T08:00:00Z", "2026-07-16T09:00:00Z")
	h := &memHost{kind: system.KindDataset, snaps: map[string]bool{}, failDel: map[string]bool{old[0]: true}}
	for _, n := range old {
		h.snaps[n] = true
	}
	rec, _ := newTask(t, h, now).Run(context.Background())
	if rec.Outcome != OutcomeWarning || !strings.Contains(rec.Result, "could not remove "+old[0]+" (dataset is busy)") {
		t.Errorf("delete failed: %+v", rec)
	}

	// A snapshot from the future: take, but do not prune.
	future := model.SnapshotName(model.SnapHourly, at("2027-01-01T00:00:00Z"))
	h = &memHost{kind: system.KindDataset, snaps: map[string]bool{future: true, old[0]: true, old[1]: true}}
	rec, _ = newTask(t, h, now).Run(context.Background())
	if rec.Outcome != OutcomeWarning || !strings.Contains(rec.Result, "Pruning was refused") || len(h.snaps) != 3 {
		t.Errorf("future: %+v %v", rec, h.snaps)
	}
}

func TestTaskRunFailures(t *testing.T) {
	now := at("2026-07-16T10:05:00Z")
	h := &memHost{kind: system.KindDirectory, snaps: map[string]bool{}}
	rec, _ := newTask(t, h, now).Run(context.Background())
	if rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "plain folder") {
		t.Errorf("directory: %+v", rec)
	}

	old := names(model.SnapHourly, "2026-07-16T07:00:00Z", "2026-07-16T08:00:00Z", "2026-07-16T09:00:00Z")
	h = &memHost{kind: system.KindDataset, snaps: map[string]bool{old[0]: true, old[1]: true, old[2]: true}, failNew: true}
	rec, _ = newTask(t, h, now).Run(context.Background())
	if rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "out of space. Nothing was pruned.") || len(h.snaps) != 3 {
		t.Errorf("take failed: %+v", rec)
	}

	task := newTask(t, &memHost{kind: system.KindDataset, snaps: map[string]bool{}}, now)
	task.Path = ""
	if rec, _ := task.Run(context.Background()); rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "no longer exists") {
		t.Errorf("gone: %+v", rec)
	}

	// The lock is held: the run does not start.
	task = newTask(t, &memHost{kind: system.KindDataset, snaps: map[string]bool{}}, now)
	unlock, err := sched.Lock(context.Background(), task.Dir())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := task.Run(context.Background()); !errors.Is(err, ErrBusy) {
		t.Errorf("busy: %v", err)
	}
}

func TestTaskWaitsForNewSchedule(t *testing.T) {
	now := at("2026-07-16T10:05:00Z")
	h := &memHost{kind: system.KindDataset, snaps: map[string]bool{}}
	task := newTask(t, h, now)
	if err := WriteScheduler(task.Dir(), SchedulerState{Since: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	rec, _ := task.Run(context.Background())
	if rec.Snapshot != "" || len(h.snaps) != 0 {
		t.Errorf("took %+v", rec)
	}
}

func TestEffective(t *testing.T) {
	r := &Record{Outcome: OutcomeRunning}
	if Effective(r, true) != r || Effective(r, false).Result != Interrupted || Effective(nil, false) != nil {
		t.Error("effective")
	}
}
