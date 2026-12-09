package model

import (
	"errors"
	"fmt"
)

// Time Machine (beta): a share Macs back up to, through Samba's vfs_fruit.
// See DESIGN.md, "Time Machine (beta)".

const (
	// MaxTimeMachineGB is 1 PiB in GB, far beyond any disk, so the number
	// always fits Samba's size syntax.
	MaxTimeMachineGB = 1048576
	// TimeMachineRecycleBinMsg refuses a share with both on: Time Machine
	// deletes old pieces of its backup all the time, and the recycle bin
	// would keep every one of them.
	TimeMachineRecycleBinMsg = "Time Machine and the recycle bin cannot both be on: Time Machine deletes old backups to make room, the recycle bin would keep every deleted piece, and nothing empties it, so the disk fills up. Turn one of them off."
	// TimeMachineAccessMsg refuses a Time Machine share anyone may open.
	TimeMachineAccessMsg = "Time Machine needs each Mac to sign in: choose \"Only people you choose\" (private access) and give the person each Mac backs up as read and write access."
	// TimeMachineBeta is the one sentence every place that turns Time
	// Machine on carries.
	TimeMachineBeta = "Time Machine support is a beta that has not been tried with a real Mac yet; please report how it goes."
)

// TimeMachineModules are the vfs modules a Time Machine share loads, in
// vfs_fruit's order. catia is left out: vfs_fruit needs it only for
// fruit:encoding = native, which diskyard does not write, and Debian 13
// ships catia.so in samba-vfs-modules while fruit.so and streams_xattr.so
// come with samba itself.
var TimeMachineModules = []string{"fruit", "streams_xattr"}

// validateTimeMachineSize checks the size cap, whether SMB is on or off.
func (s *SMB) validateTimeMachineSize() error {
	if s.TimeMachineMaxGB < 0 || s.TimeMachineMaxGB > MaxTimeMachineGB {
		return fmt.Errorf("the Time Machine size limit must be between 1 and %d GB, or 0 for no limit", MaxTimeMachineGB)
	}
	if s.TimeMachineMaxGB != 0 && !s.TimeMachine {
		return errors.New("a Time Machine size limit is set but Time Machine is off; turn it on or set the limit to 0")
	}
	return nil
}

// validateTimeMachine checks what a Time Machine share must be, once the
// rest of the SMB settings are known to be valid.
func (s *SMB) validateTimeMachine() error {
	if !s.TimeMachine {
		return nil
	}
	if s.Access != AccessPrivate {
		return errors.New(TimeMachineAccessMsg)
	}
	if len(s.UsersOf(PermRW)) == 0 {
		return errors.New("Time Machine needs someone to back up as: give at least one person read and write access")
	}
	if s.RecycleBin {
		return errors.New(TimeMachineRecycleBinMsg)
	}
	// streams_xattr keeps the Mac's metadata in extended attributes.
	if v, ok := s.Extra["ea support"]; ok && v == "no" {
		return errors.New("Time Machine keeps each file's Mac metadata in extended attributes, so the extra option \"ea support = no\" cannot be set with it; remove that option")
	}
	return nil
}

// TimeMachineParams returns the fruit settings a Time Machine share is
// written with, besides vfs objects, in the order they are written. The
// sources are Samba's vfs_fruit(8) and the Samba wiki page "Configure
// Samba to Work Better with Mac OS X":
//
//   - fruit:metadata = stream: the Mac's metadata goes to a stream that
//     streams_xattr keeps, as the wiki recommends, rather than in
//     Netatalk's format.
//   - fruit:veto_appledouble = no, fruit:wipe_intentionally_left_blank_rfork
//     = yes, fruit:delete_empty_adfiles = yes: the wiki's settings for
//     AppleDouble files and empty resource forks.
//   - fruit:time machine = yes: Samba advertises the FULLSYNC capability
//     Time Machine needs, and registers the share as _adisk._tcp over
//     mDNS when it is built with Avahi.
//   - fruit:time machine max size: what Time Machine is told the disk
//     holds. Samba reads the G suffix as 1024^3 bytes.
//
// fruit:posix_rename is left out: its default is already yes, and Samba
// 4.23 removed it. The global-only options (fruit:aapl, fruit:model,
// fruit:nfs_aces, fruit:zero_file_id) are never written: diskyard writes
// only share sections.
func (s *SMB) TimeMachineParams() [][2]string {
	if !s.TimeMachine {
		return nil
	}
	out := [][2]string{
		{"fruit:metadata", "stream"},
		{"fruit:veto_appledouble", "no"},
		{"fruit:wipe_intentionally_left_blank_rfork", "yes"},
		{"fruit:delete_empty_adfiles", "yes"},
		{"fruit:time machine", "yes"},
	}
	if s.TimeMachineMaxGB > 0 {
		out = append(out, [2]string{"fruit:time machine max size", fmt.Sprintf("%dG", s.TimeMachineMaxGB)})
	}
	return out
}

// TimeMachineShares returns the names of the shares Macs can back up to,
// sorted: SMB on and Time Machine on.
func (st *State) TimeMachineShares() []string {
	var out []string
	for _, s := range st.Sorted() {
		if s.SMB.Enabled && s.SMB.TimeMachine {
			out = append(out, s.Name)
		}
	}
	return out
}
