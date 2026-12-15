package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// `diskyard storage balance` plans a balance of a Btrfs pool through the API
// and follows it to its end; it takes nothing but the pool.
func TestStorageBalanceThroughCLI(t *testing.T) {
	dir := t.TempDir()
	host := driver.NewMock()
	host.SetStorageOpTime(time.Millisecond)
	ctx := context.Background()
	create, err := host.PlanStorageOp(ctx, domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "media", Layout: "raid1", Devices: []string{"/dev/sdc", "/dev/sdd"}, Mountpoint: "/srv/films"})
	if err != nil {
		t.Fatal(err)
	}
	if err := host.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: create.PlanID, ConfirmPhrase: create.ConfirmPhrase}, nil); err != nil {
		t.Fatal(err)
	}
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
	cli := func(args ...string) (string, error) {
		root := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
		registerOperationalCommands(root, op)
		return runRootCmd(t, root, args...)
	}

	if out, err := cli("storage", "balance", "media", "--confirm", "wrong"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("a wrong phrase: %v (%s)", err, out)
	}
	if out, err := cli("storage", "balance", "nosuch", "--confirm", "balance nosuch"); err == nil || !strings.Contains(err.Error(), "no Btrfs filesystem") {
		t.Fatalf("no such pool: %v (%s)", err, out)
	}
	out, err := cli("storage", "balance", "media", "--confirm", "balance media")
	if err != nil {
		t.Fatalf("balance: %v (%s)", err, out)
	}
	var res struct {
		Plan      domain.StoragePlan      `json:"plan"`
		Operation domain.StorageOperation `json:"operation"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Operation.Status != "ok" || res.Plan.Action != "balance_pool" || len(res.Plan.Steps) != 3 {
		t.Fatalf("balance: %v %+v", err, res)
	}
}
