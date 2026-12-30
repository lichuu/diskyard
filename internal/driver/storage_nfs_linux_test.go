package driver

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// A systemctl whose NFS server requires the mount data.mount, as nfs-utils
// makes it do for an exported folder: stopping the mount stops the server.
const fakeNFSSystemctl = `echo "$*" >>"@DIR@/runs"
case "$1 $2" in
"is-active --quiet") [ -e "@DIR@/nfs" ] || exit 3;;
"stop data.mount") rm -f "@DIR@/nfs"; [ ! -e "@DIR@/busy" ] || { echo "target is busy" >&2; exit 1; };;
"start nfs-server.service") [ ! -e "@DIR@/broken" ] || { echo "Dependency failed" >&2; exit 1; }; : >"@DIR@/nfs";;
esac
`

func TestNFSServerIsBackAfterAPlanStoppedItsMount(t *testing.T) {
	ctl := func(args ...string) domain.StorageStep {
		return domain.StorageStep{Description: strings.Join(args, " "), Program: "systemctl", Args: args}
	}
	stop, start, other, reload := ctl("stop", "data.mount"), ctl("start", "data.mount"), ctl("stop", "other.mount"), ctl("daemon-reload")
	fail := domain.StorageStep{Description: "fail", Op: "checkempty", File: "/"}
	for _, tc := range []struct {
		name        string
		files       []string // what is there before
		steps, undo []domain.StorageStep
		status      string
		runs        string // the commands apart from questions
		result      string // part of the result
	}{
		{name: "mounted again", files: []string{"nfs"}, steps: []domain.StorageStep{stop, start, reload}, status: "ok",
			runs: "stop data.mount, start data.mount, start nfs-server.service, daemon-reload", result: "Done"},
		{name: "two mounts", files: []string{"nfs"}, steps: []domain.StorageStep{stop, other, start, reload, ctl("start", "other.mount")}, status: "ok",
			runs: "stop data.mount, stop other.mount, start data.mount, daemon-reload, start other.mount, start nfs-server.service"},
		{name: "gone for good", files: []string{"nfs"}, steps: []domain.StorageStep{stop, reload}, status: "ok",
			runs: "stop data.mount, daemon-reload, start nfs-server.service"},
		{name: "another mount", files: []string{"nfs"}, steps: []domain.StorageStep{other, ctl("start", "other.mount")}, status: "ok",
			runs: "stop other.mount, start other.mount"},
		{name: "server was off", steps: []domain.StorageStep{stop, start}, status: "ok",
			runs: "stop data.mount, start data.mount"},
		{name: "busy", files: []string{"nfs", "busy"}, steps: []domain.StorageStep{stop, reload}, status: "failed",
			runs: "stop data.mount, start nfs-server.service", result: "target is busy"},
		{name: "taken back", files: []string{"nfs"}, steps: []domain.StorageStep{stop, fail}, undo: []domain.StorageStep{stop, start, reload}, status: "failed",
			runs: "stop data.mount, stop data.mount, start data.mount, start nfs-server.service, daemon-reload"},
		{name: "does not start", files: []string{"nfs", "broken"}, steps: []domain.StorageStep{stop, start}, status: "ok",
			runs:   "stop data.mount, start data.mount, start nfs-server.service, start nfs-server.service",
			result: "Done; the NFS server stopped with the mount and could not be started again: systemctl failed (exit 1): Dependency failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fakeTools(t, map[string]string{"systemctl": fakeNFSSystemctl})
			for _, f := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h := NewLinux()
			op, err := h.operations().start(
				func() (domain.StorageOpRequest, error) { return domain.StorageOpRequest{}, nil },
				func() (domain.StoragePlan, domain.StorageOpRequest, error) {
					return domain.StoragePlan{Steps: tc.steps, Undo: tc.undo}, domain.StorageOpRequest{}, nil
				})
			if err != nil {
				t.Fatal(err)
			}
			if op, err = h.operations().wait(context.Background(), op.ID); err != nil {
				t.Fatal(err)
			}
			var runs []string
			for _, l := range readLines(t, filepath.Join(dir, "runs")) {
				if l != "is-active --quiet nfs-server.service" {
					runs = append(runs, l)
				}
			}
			if got := strings.Join(runs, ", "); got != tc.runs {
				t.Errorf("commands:\n got %s\nwant %s", got, tc.runs)
			}
			if op.Status != tc.status || !strings.Contains(op.Result, tc.result) {
				t.Errorf("ended %s: %s", op.Status, op.Result)
			}
			if n := len(h.nfsStopped.ops); n != 0 {
				t.Errorf("%d operations still remembered", n)
			}
		})
	}
}

func TestNFSAfterInterruptedMountStop(t *testing.T) {
	for _, tc := range []struct {
		name            string
		running, broken bool
	}{
		{"running", true, false},
		{"off", false, false},
		{"start failed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Keep exactly the operation record on disk when the mount stops.
			script := strings.Replace(fakeNFSSystemctl, "rm -f", "cp @DIR@/ops @DIR@/cut; rm -f", 1)
			dir := fakeTools(t, map[string]string{"systemctl": script})
			nfs := filepath.Join(dir, "nfs")
			if tc.running {
				mustOK(t, os.WriteFile(nfs, nil, 0o600))
			}
			h := NewLinux()
			h.opsFile = filepath.Join(dir, "ops")
			plan := domain.StoragePlan{Steps: []domain.StorageStep{
				{Program: "systemctl", Args: []string{"stop", "data.mount"}},
				{Program: "systemctl", Args: []string{"start", "data.mount"}},
			}}
			op, err := startOp(t, h.operations(), domain.StorageOpRequest{}, plan)
			mustOK(t, err)
			_, err = h.operations().wait(context.Background(), op.ID)
			mustOK(t, err)
			if tc.running {
				mustOK(t, os.Remove(nfs))
			}
			if tc.broken {
				mustOK(t, os.WriteFile(filepath.Join(dir, "broken"), nil, 0o600))
			}
			next := NewLinux()
			next.opsFile = filepath.Join(dir, "cut")
			got, err := next.operations().get(op.ID)
			mustOK(t, err)
			if got.Status != "interrupted" || strings.Contains(got.Result, "Dependency failed") != tc.broken {
				t.Errorf("after restart: %+v", got)
			}
			if _, err := os.Stat(nfs); (err == nil) != (tc.running && !tc.broken) {
				t.Errorf("NFS after restart: %v", err)
			}
		})
	}
}

func TestMountStopNeedsARecordWhenNFSRuns(t *testing.T) {
	dir := fakeTools(t, map[string]string{"systemctl": fakeNFSSystemctl})
	mustOK(t, os.WriteFile(filepath.Join(dir, "nfs"), nil, 0o600))
	h := NewLinux()
	h.opsFile = dir // cannot replace a directory with the record
	op, err := startOp(t, h.operations(), domain.StorageOpRequest{}, domain.StoragePlan{Steps: []domain.StorageStep{
		{Program: "systemctl", Args: []string{"stop", "data.mount"}},
	}})
	mustOK(t, err)
	got, err := h.operations().wait(context.Background(), op.ID)
	mustOK(t, err)
	if got.Status != "failed" || !strings.Contains(got.Result, "cannot record") || strings.Contains(strings.Join(readLines(t, filepath.Join(dir, "runs")), ","), "stop data.mount") {
		t.Fatalf("mount stop without a record: %+v", got)
	}
}

// A plan whose step went on by itself while diskyardd was away is taken up
// again: its mount is still stopped, and the NFS server waits for it.
func TestNFSWaitsForAPlanThatGoesOn(t *testing.T) {
	dir := fakeTools(t, map[string]string{"systemctl": fakeNFSSystemctl})
	steps := []domain.StorageStep{
		{Program: "systemctl", Args: []string{"stop", "data.mount"}},
		{Op: "await"},
		{Program: "systemctl", Args: []string{"daemon-reload"}},
	}
	raw, err := json.Marshal([]savedOp{{RestartNFS: true, StorageOperation: domain.StorageOperation{
		ID: "a", Status: "running", StepIndex: 2, StepCount: 3, Steps: steps}}})
	mustOK(t, err)
	file := filepath.Join(dir, "ops")
	mustOK(t, os.WriteFile(file, raw, 0o600))
	ops := newStorageOperations(opHooks{
		run: func(ctx context.Context, _ opRef, step domain.StorageStep, log io.Writer) error {
			if step.Op != "await" {
				return runStorageStep(ctx, step, log)
			}
			if _, err := os.Stat(filepath.Join(dir, "nfs")); err == nil {
				t.Error("the NFS server runs while the plan needs the mount stopped")
			}
			var saved []savedOp
			raw, err := os.ReadFile(file)
			if err != nil || json.Unmarshal(raw, &saved) != nil || len(saved) != 1 || !saved[0].RestartNFS {
				t.Errorf("another restart would forget the NFS server: %v %s", err, raw)
			}
			return nil
		},
		resumable: func(step domain.StorageStep) bool { return step.Op == "await" },
		nfs:       &stoppedNFS{},
	}, file, 0)
	op, err := ops.wait(context.Background(), "a")
	mustOK(t, err)
	if _, err := os.Stat(filepath.Join(dir, "nfs")); err != nil || op.Status != "ok" {
		t.Errorf("after the plan: %v %+v", err, op)
	}
}
