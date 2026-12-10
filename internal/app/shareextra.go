package app

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"diskyard/internal/clients"
	"diskyard/internal/model"
	"diskyard/internal/system"
)

// SMBOptionsView is GET /api/smb/options: the extra Samba options a share
// may carry, and the parameters diskyard writes itself.
type SMBOptionsView struct {
	Options []model.SMBOption `json:"options"`
	// AuditOperations are what the audit log switch records.
	AuditOperations []string `json:"auditOperations"`
}

// SMBOptions lists the allowed extra options, sorted by name.
func (a *App) SMBOptions() SMBOptionsView {
	return SMBOptionsView{Options: model.SMBOptions(), AuditOperations: append([]string{}, model.AuditOperations...)}
}

// checkExtraAccounts checks that the accounts and groups an extra option
// names (invalid users) exist on the host, so a typo is refused rather
// than silently matching nobody.
func (a *App) checkExtraAccounts(ctx context.Context, sh *model.Share) error {
	for _, name := range sh.SMB.ExtraNames() {
		o, ok := model.LookupSMBOption(name)
		if !ok || o.Kind != model.OptUsers {
			continue
		}
		users, groups := model.OptionUsers(sh.SMB.Extra[name])
		for _, u := range users {
			ok, err := a.Sys.UserExists(ctx, u)
			if err != nil {
				return hostError(err)
			}
			if !ok {
				return invalid("Share %q: %s names %q, which is not an account on this host.", sh.Name, name, u)
			}
		}
		for _, g := range groups {
			ok, err := a.Sys.GroupExists(ctx, g)
			if err != nil {
				return hostError(err)
			}
			if !ok {
				return invalid("Share %q: %s names @%s, which is not a group on this host.", sh.Name, name, g)
			}
		}
	}
	return nil
}

// shareWarnings are what would not stop a save but is worth saying: for
// Windows permissions, a filesystem without extended attributes or POSIX
// ACLs.
func (a *App) shareWarnings(sh *model.Share) []string {
	out := a.remoteShareWarnings(sh)
	if !sh.SMB.Enabled || !sh.SMB.WindowsACLs {
		return out
	}
	return append(out, a.Sys.XattrWarnings(sh.Path)...)
}

// DisconnectResult is what happened to the people connected to a share
// that was changed or deleted with "disconnect".
type DisconnectResult struct {
	Share string `json:"share"`
	// Sessions is how many SMB sessions had the share open just before;
	// null when that could not be read.
	Sessions *int `json:"sessions"`
	// Users are their user names, each once, sorted.
	Users []string `json:"users"`
	// Closed is whether smbd was told to close the share.
	Closed bool `json:"closed"`
	// Error says why it could not be, "" when it was or nothing was tried.
	Error string `json:"error"`
	// NFS says what happens to NFS clients; "" when the share was not
	// exported.
	NFS string `json:"nfs"`
	// Message is the whole of it in one or two sentences.
	Message string `json:"message"`
}

// nfsNoDisconnect is what disconnecting means for NFS: nothing can be
// closed.
const nfsNoDisconnect = "NFS has no way to close a client's mount: the server stopped serving the folder to clients no longer allowed when the exports were reloaded, and a client that still has it mounted gets errors (\"stale file handle\" or \"permission denied\") until it unmounts."

// SessionsOn returns the SMB sessions that have share open.
func SessionsOn(r clients.Report, share string) []clients.SMBSession {
	var out []clients.SMBSession
	for _, s := range r.SMB {
		for _, sh := range s.Shares {
			if strings.EqualFold(sh.Name, share) {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

func sessionUsers(list []clients.SMBSession) []string {
	seen := map[string]bool{}
	users := []string{}
	for _, s := range list {
		u := s.User
		if u == "" {
			u = "(signing in)"
		}
		if !seen[u] {
			seen[u] = true
			users = append(users, u)
		}
	}
	sort.Strings(users)
	return users
}

// disconnect closes the SMB connections to before's share once a change
// has been saved, and says what happened. after is the share as it is
// now, nil when it was deleted. It is audited as share.disconnect.
func (a *App) disconnect(ctx context.Context, before model.Share, after *model.Share) *DisconnectResult {
	d := &DisconnectResult{Share: before.Name, Users: []string{}}
	if before.NFS.Enabled {
		d.NFS = nfsNoDisconnect
	}
	var parts []string
	if !before.SMB.Enabled {
		parts = append(parts, "The share was not shared over SMB, so there was no SMB connection to close.")
	} else {
		rep := a.probeClients(context.WithoutCancel(ctx))
		for _, src := range rep.Sources {
			if src.Name == "smb" && src.Available {
				on := SessionsOn(rep, before.Name)
				n := len(on)
				d.Sessions = &n
				d.Users = sessionUsers(on)
			}
		}
		err := a.Sys.CloseShare(context.WithoutCancel(ctx), before.Name)
		outcome := "ok"
		switch {
		case err != nil:
			d.Error = a.Sys.Scrub(err.Error())
			outcome = CodeInternal
			parts = append(parts, "Could not close the SMB connections: "+strings.TrimSuffix(d.Error, ".")+". They last until the clients disconnect.")
		case d.Sessions == nil:
			d.Closed = true
			parts = append(parts, "Told Samba to close every SMB connection to the share; who was connected could not be read.")
		case *d.Sessions == 0:
			d.Closed = true
			parts = append(parts, "No one had the share open over SMB.")
		default:
			d.Closed = true
			again := "they cannot open it again"
			if after != nil && after.SMB.Enabled {
				again = "they may open it again only as the share now allows"
			}
			parts = append(parts, fmt.Sprintf("Closed the share for %d SMB %s (%s); %s.", *d.Sessions,
				plural(*d.Sessions, "session", "sessions"), strings.Join(d.Users, ", "), again))
		}
		if lerr := a.record(ctx, "share.disconnect", before.Name, outcome, nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
	}
	if d.NFS != "" {
		parts = append(parts, d.NFS)
	}
	d.Message = strings.Join(parts, " ")
	return d
}

// ShareClientsView is GET /api/shares/{name}/clients: who has the share
// open now.
type ShareClientsView struct {
	Share string `json:"share"`
	// SMB are the sessions with the share open (the shape of GET
	// /api/clients); empty when SMBAvailable is false.
	SMB      []clients.SMBSession `json:"smb"`
	Sessions int                  `json:"sessions"`
	Users    []string             `json:"users"`
	// SMBAvailable is false when the SMB sessions could not be read;
	// SMBError says why.
	SMBAvailable bool   `json:"smbAvailable"`
	SMBError     string `json:"smbError"`
	// NFS says what is known of NFS clients of this one share (nothing:
	// the kernel does not say which export a client uses).
	NFS       string    `json:"nfs"`
	CheckedAt time.Time `json:"checkedAt"`
}

// ShareClients returns who has one share open, from the connected clients
// read at most every 10 seconds.
func (a *App) ShareClients(ctx context.Context, name string) (ShareClientsView, error) {
	sh, err := a.Share(name)
	if err != nil {
		return ShareClientsView{}, err
	}
	v, err := a.Clients(ctx)
	if err != nil {
		return ShareClientsView{}, err
	}
	out := ShareClientsView{Share: sh.Name, SMB: []clients.SMBSession{}, Users: []string{}, CheckedAt: v.CheckedAt}
	for _, src := range v.Sources {
		if src.Name == "smb" {
			out.SMBAvailable, out.SMBError = src.Available, src.Error
		}
	}
	if sh.SMB.Enabled && out.SMBAvailable {
		on := SessionsOn(v.Report, sh.Name)
		out.SMB = append(out.SMB, on...)
		out.Sessions = len(on)
		out.Users = sessionUsers(on)
	}
	if sh.NFS.Enabled {
		out.NFS = "The NFS server does not say which export a client uses; the connected clients list every NFS version 4 client."
	}
	return out, nil
}

// ShareAuditView is GET /api/shares/{name}/audit.
type ShareAuditView struct {
	Share string `json:"share"`
	// Enabled is whether the share's audit log switch is on now; lines
	// from when it was on are shown either way.
	Enabled bool               `json:"enabled"`
	Lines   []system.AuditLine `json:"lines"`
	// Command is how to read the same lines on the host.
	Command string `json:"command"`
}

// ShareAudit returns the newest n (1-500) audit lines of a share, oldest
// first.
func (a *App) ShareAudit(ctx context.Context, name string, n int) (ShareAuditView, error) {
	if n < 1 || n > 500 {
		return ShareAuditView{}, invalid("lines must be from 1 to 500.")
	}
	sh, err := a.Share(name)
	if err != nil {
		return ShareAuditView{}, err
	}
	lines, err := a.Sys.ShareAudit(ctx, sh.Name, sh.Path, n)
	if err != nil {
		return ShareAuditView{}, hostError(err)
	}
	return ShareAuditView{Share: sh.Name, Enabled: sh.SMB.Enabled && sh.SMB.Audit, Lines: lines,
		Command: auditCommand(sh.Name)}, nil
}

// auditCommand is the journalctl line that shows a share's audit lines by
// hand. --grep takes a regular expression, where a bare "|" means "or" and
// matches every line, so the separators and the dots a share name may hold
// are escaped, and the name is matched as the third field only. A share name
// holds only letters, digits, dot, dash and underscore, so nothing else
// needs quoting. journalctl matches a lowercase pattern ignoring case, and
// one with capitals exactly, which is how Samba writes the name.
func auditCommand(name string) string {
	return `journalctl -t smbd_audit --grep '^[^|]*\|[^|]*\|` + strings.ReplaceAll(name, ".", `\.`) + `\|'`
}
