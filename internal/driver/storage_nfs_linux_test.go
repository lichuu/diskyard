package driver

import (
	"context"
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
