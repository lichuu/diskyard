package domain

import "slices"

// smbLevel is what one kind of SMB client may do on a share.
type smbLevel int

const (
	smbNone smbLevel = iota
	smbRead
	smbWrite
)

// smbLevelFor is what a client gets from a share's access: user "" stands
// for a guest, otherwise a named account.
func smbLevelFor(c SMBConfig, user string) smbLevel {
	if !c.Enabled {
		return smbNone
	}
	if user != "" && slices.Contains(c.InvalidUsers, user) {
		return smbNone
	}
	switch c.Access {
	case AccessPublic:
		return smbWrite
	case AccessReadOnly:
		return smbRead
	case AccessSecure:
		if user != "" && c.Users[user] == PermRW {
			return smbWrite
		}
		return smbRead
	case AccessPrivate:
		switch c.Users[user] {
		case PermRW:
			return smbWrite
		case PermRO:
			return smbRead
		}
	}
	return smbNone
}

// SMBAccessNarrowed reports whether anyone connected to before could lose
// something under after: the share is renamed, moved or switched off, a
// guest, a listed user or any other account gets less, someone is refused,
// or which hosts or which account files are written as changes. Samba
// applies share settings when a client connects, so such a change needs the
// share's clients disconnected.
func SMBAccessNarrowed(before, after Share) bool {
	b, a := before.SMB, after.SMB
	if !b.Enabled {
		return false
	}
	if !a.Enabled || before.Name != after.Name || before.Path != after.Path {
		return true
	}
	accounts := []string{"", "\x00other"} // a guest, and an account the share does not list
	for u := range b.Users {
		accounts = append(accounts, u)
	}
	for _, u := range a.InvalidUsers {
		if !slices.Contains(b.InvalidUsers, u) {
			return true
		}
	}
	for _, u := range accounts {
		if smbLevelFor(a, u) < smbLevelFor(b, u) {
			return true
		}
	}
	return !slices.Equal(b.HostsAllow, a.HostsAllow) || !slices.Equal(b.HostsDeny, a.HostsDeny) ||
		b.ForceUser != a.ForceUser || b.ForceGroup != a.ForceGroup
}
