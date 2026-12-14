package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

// `diskyard storage adopt` looks at a disk's files read-only, then puts it
// to use, and `storage release` takes it back, each through the API's plan
// and execute routes on the demo machine.
func TestStorageAdoptThroughCLI(t *testing.T) {
	dir := t.TempDir()
	host := driver.NewMock()
	op := cliOpener{
		openStore: func() (*store.Store, error) {
			return store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
		},
		openAll: func() (*store.Store, driver.Host, error) {
			st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
			if err != nil {
				return nil, nil, err
			}
			return st, host, nil
		},
	}
	t.Cleanup(closeLocalTransports)
	// A new command tree for every run: flags keep their values otherwise.
	cli := func(args ...string) (string, error) {
		root := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
		registerOperationalCommands(root, op)
		return runRootCmd(t, root, args...)
	}

	if out, err := cli("storage", "adopt", "/dev/sdh", "--folder", "/opt/disk3", "--confirm", "look at disk3"); err == nil || !strings.Contains(err.Error(), "outside the share roots") {
		t.Fatalf("a folder outside the share roots: %v (%s)", err, out)
	}
	if out, err := cli("storage", "adopt", "/dev/sdh"); err == nil || !strings.Contains(err.Error(), "give --folder") {
		t.Fatalf("no folder: %v (%s)", err, out)
	}
	if out, err := cli("storage", "adopt", "/dev/sdh", "--folder", "/mnt/disk3", "--confirm", "wrong"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("a wrong phrase: %v (%s)", err, out)
	}
	out, err := cli("storage", "adopt", "/dev/sdh", "--folder", "/mnt/disk3", "--confirm", "look at disk3")
	if err != nil {
		t.Fatalf("look: %v (%s)", err, out)
	}
	var res struct {
		Plan      domain.StoragePlan      `json:"plan"`
		Operation domain.StorageOperation `json:"operation"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Operation.Status != "ok" || !strings.Contains(strings.Join(res.Plan.Warnings, " "), "Nothing is written") {
		t.Fatalf("look: %v %+v", err, res)
	}
	out, err = cli("storage", "adopt", "/dev/sdh", "--use", "--compression", "zstd:3", "--confirm", "use disk3")
	if err != nil {
		t.Fatalf("use: %v (%s)", err, out)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Operation.Status != "ok" || !strings.Contains(strings.Join(res.Plan.Warnings, " "), "full parity check") {
		t.Fatalf("use: %v %+v", err, res)
	}
	if out, err := cli("storage", "release", "/dev/sdh", "--confirm", "unmount disk3"); err != nil {
		t.Fatalf("release: %v (%s)", err, out)
	}
}
