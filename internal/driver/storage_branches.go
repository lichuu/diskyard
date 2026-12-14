package driver

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

func overlapMounts(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// Pool existing filesystems without claiming or formatting any block device.
func (b *planBuilder) existingBranches() error {
	r := b.req
	if err := b.need("mergerfs", "mount"); err != nil {
		return err
	}
	mp := r.Mountpoint
	var pool mergerFSMount
	var err error
	if r.Action == "create_pool" {
		if _, err := b.mergerfsPool(r.Pool); err == nil {
			return fmt.Errorf("mergerfs pool %s already exists", r.Pool)
		}
		if _, err := b.mountpoint(mp); err != nil {
			return err
		}
	} else {
		pool, err = b.mergerfsPool(r.Pool)
		if err != nil {
			return err
		}
		mp = pool.Mountpoint
		if len(pool.Branches) == 0 || fstabLine(b.env.ReadFile(fstabPath), mp) == "" {
			return errors.New("pool needs a persistent branch list in /etc/fstab")
		}
	}
	occupied := []string{mp}
	for _, m := range b.env.MergerFS() {
		occupied = append(occupied, m.Mountpoint)
		occupied = append(occupied, m.Branches...)
	}
	conf, _ := b.snapRAIDConf()
	for _, p := range conf.Parity {
		for _, part := range splitSnapRAIDParityPaths(p.Path) {
			occupied = append(occupied, filepath.Dir(part))
		}
	}
	var smallest int64
	for _, br := range r.Branches {
		for _, used := range occupied {
			if overlapMounts(br, used) {
				return fmt.Errorf("branch %s overlaps %s", br, used)
			}
		}
		st := b.env.Dir(br)
		if st.Mounted && st.ReadOnly {
			return fmt.Errorf("%s is mounted read-only, to look at its files: start using it first, then join it", br)
		}
		if !st.Mounted || !st.IsDir || st.UnsafeBranch || fstabLine(b.env.ReadFile(fstabPath), br) == "" {
			return fmt.Errorf("%s must be a mounted, persistent data filesystem listed in /etc/fstab", br)
		}
		if smallest == 0 || st.Capacity < smallest {
			smallest = st.Capacity
		}
		occupied = append(occupied, br)
	}
	b.warn("Existing files will be visible through %s. Files with duplicate paths can hide one another. No disk will be formatted.", mp)
	if r.Action == "create_pool" {
		b.plan.ConfirmPhrase = "create " + r.Pool
		b.plan.Summary = "Pool " + strings.Join(r.Branches, ", ") + " at " + mp
		b.persistMounts([]string{mergerfsLine(r.Pool, mp, r.Branches, smallest)}, []string{mp})
	} else {
		b.plan.ConfirmPhrase = "add to " + r.Pool
		b.plan.Summary = "Add " + r.Branches[0] + " to " + mp
		b.addBranch(pool, r.Branches[0])
	}
	return nil
}
