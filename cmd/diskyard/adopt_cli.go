package main

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"diskyard/internal/domain"

	"github.com/spf13/cobra"
)

// Taking over a disk that already holds files, and balancing a Btrfs pool,
// go through the API's plan and execute routes, like every other changing
// command: the server builds the plan from the disks as they are, the plan
// is printed, its phrase is confirmed (prompted for unless given), and the
// run is followed to its end.

func runStoragePlan(opts *cliClientOpts, cmd *cobra.Command, req domain.StorageOpRequest, confirm string) error {
	var plan domain.StoragePlan
	if err := opts.call(cmd, http.MethodPost, "/api/v1/storage/plan", req, &plan); err != nil {
		return err
	}
	w := cmd.ErrOrStderr()
	fmt.Fprintf(w, "%s\n", plan.Summary)
	for _, warn := range plan.Warnings {
		fmt.Fprintf(w, "  ! %s\n", warn)
	}
	for i, st := range plan.Steps {
		fmt.Fprintf(w, "  %d. %s\n", i+1, st.Description)
	}
	phrase := confirm
	if phrase == "" {
		fmt.Fprintf(w, "Type %q to confirm: ", plan.ConfirmPhrase)
		line, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
		phrase = strings.TrimSpace(line)
	}
	if phrase != plan.ConfirmPhrase {
		return errors.New("the confirmation phrase does not match; nothing was started")
	}
	var started struct {
		Operation domain.StorageOperation `json:"operation"`
	}
	if err := opts.call(cmd, http.MethodPost, "/api/v1/storage/execute",
		domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: phrase}, &started); err != nil {
		return err
	}
	o := started.Operation
	for o.Status == "running" {
		select {
		case <-cmd.Context().Done():
			return cmd.Context().Err()
		case <-time.After(500 * time.Millisecond):
		}
		if err := opts.call(cmd, http.MethodGet, "/api/v1/storage/operations/"+esc(o.ID), nil, &o); err != nil {
			return err
		}
	}
	if err := opts.emit(cmd, map[string]any{"plan": plan, "operation": o}); err != nil {
		return err
	}
	if o.Status != "ok" {
		return fmt.Errorf("the operation ended %s: %s", o.Status, o.Result)
	}
	return nil
}

func newStorageAdoptCmds(op cliOpener) []*cobra.Command {
	opts := localOpts(op)
	run := func(cmd *cobra.Command, req domain.StorageOpRequest, confirm string) error {
		return runStoragePlan(opts, cmd, req, confirm)
	}

	var folder, compression, confirm string
	var use bool
	adopt := &cobra.Command{
		Use:   "adopt DEVICE",
		Short: "Take over a disk that already holds files, without formatting it",
		Long: "Take over a Btrfs, XFS or ext4 filesystem that already holds files.\n\n" +
			"First, with --folder, it is mounted read-only at that folder without replaying\n" +
			"its journal: nothing is written to the disk or to /etc/fstab. Look at the files.\n" +
			"Then, with --use, it is mounted read-write from a new /etc/fstab line. That\n" +
			"writes to the disk: a system that kept block-level parity over it (Unraid)\n" +
			"needs a full parity check if you go back to it.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{args[0]}, Mountpoint: folder, Compression: compression}
			if use {
				req.Layout = "readwrite"
			} else if folder == "" {
				return errors.New("give --folder to look at the files, or --use to start using a disk you looked at")
			}
			return run(cmd, req, confirm)
		},
	}
	adopt.Flags().StringVar(&folder, "folder", "", "Folder to show the files in (under a share root, empty or new)")
	adopt.Flags().BoolVar(&use, "use", false, "Start using a disk mounted read-only: mount it read-write at every boot")
	adopt.Flags().StringVar(&compression, "compression", "", "With --use on Btrfs: the compress= option to keep, such as zstd:3")
	adopt.Flags().StringVar(&confirm, "confirm", "", "The plan's confirmation phrase (prompted for when absent)")
	bindMissingClientFlags(adopt, opts)

	var relConfirm string
	release := &cobra.Command{
		Use:   "release DEVICE",
		Short: "Stop using a disk taken over with adopt: unmount it; its files stay",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(cmd, domain.StorageOpRequest{Action: "release_disk", Kind: "disk", Devices: []string{args[0]}}, relConfirm)
		},
	}
	release.Flags().StringVar(&relConfirm, "confirm", "", "The plan's confirmation phrase (prompted for when absent)")
	bindMissingClientFlags(release, opts)
	return []*cobra.Command{adopt, release}
}

// newStorageBalanceCmd frees unallocated space on a Btrfs pool: the plan
// moves the data out of mostly empty data chunks, and takes no options of
// its own.
func newStorageBalanceCmd(op cliOpener) *cobra.Command {
	opts := localOpts(op)
	var confirm string
	cmd := &cobra.Command{
		Use:   "balance POOL",
		Short: "Free unallocated space on a Btrfs pool by emptying mostly empty data chunks",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStoragePlan(opts, cmd, domain.StorageOpRequest{Action: "balance_pool", Kind: "btrfs", Pool: args[0]}, confirm)
		},
	}
	cmd.Flags().StringVar(&confirm, "confirm", "", "The plan's confirmation phrase (prompted for when absent)")
	bindMissingClientFlags(cmd, opts)
	return cmd
}
