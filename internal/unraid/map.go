package unraid

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"diskyard/internal/domain"
)

// DefaultRoot is where Unraid's share folders live: /mnt/user/<name>, the
// mergerfs view of every disk. --root changes only this default.
const DefaultRoot = "/mnt/user"

// Map turns a read config folder into the shares and users ready to import.
// root is the parent of the share folders; "" means DefaultRoot. A share
// that lived only on the fast pool maps under /mnt/<pool> instead, because
// that is where its files are, whatever root says.
func Map(cfg Config, root string) domain.UnraidImport {
	if root == "" {
		root = DefaultRoot
	}
	root = filepath.Clean(root)
	known := map[string]bool{}
	for _, u := range cfg.Users {
		known[u.Name] = true
	}
	out := domain.UnraidImport{Notes: cfg.Notes}
	for _, u := range cfg.Users {
		out.Users = append(out.Users, domain.UnraidUser{Name: u.Name, UID: u.UID, HasPassword: u.HasSMBPassword})
	}
	for _, s := range cfg.Shares {
		out.Shares = append(out.Shares, mapShare(s, root, known))
	}
	slices.SortFunc(out.Shares, func(a, b domain.ImportableShare) int {
		if c := strings.Compare(strings.ToLower(a.Share.Name), strings.ToLower(b.Share.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.Share.Path, b.Share.Path)
	})
	return out
}

// CheckFolders stats each importable share's folder and marks the missing
// ones unsupported: a share whose folder does not exist yet cannot be
// imported until it is created.
func CheckFolders(shares []domain.ImportableShare, stat func(string) error) {
	for i := range shares {
		imp := &shares[i]
		if imp.Unsupported != "" || imp.Share.Path == "" {
			continue
		}
		if err := stat(imp.Share.Path); err != nil {
			imp.Unsupported = fmt.Sprintf("its folder %s does not exist yet; create it, then import again", imp.Share.Path)
		}
	}
}

// mapShare maps one typed share to a domain share, collecting what cannot be
// carried over. Fail closed: anything Unraid allows that diskyard does not
// understand makes the share unsupported or carries a warning, never a
// silently wider access.
func mapShare(s Share, root string, knownUsers map[string]bool) domain.ImportableShare {
	imp := domain.ImportableShare{Source: s.File}
	warn := func(format string, a ...any) {
		imp.Warnings = append(imp.Warnings, fmt.Sprintf(format, a...))
	}
	sh := domain.Share{Name: s.Name, Comment: s.Comment}

	// fail marks the share unsupported but still carries its name and
	// folder, so every share is visible in the preview.
	fail := func(unsupported string) domain.ImportableShare {
		imp.Share, imp.Unsupported = sh, unsupported
		return imp
	}

	if !domain.ShareNameRe.MatchString(s.Name) {
		return fail(fmt.Sprintf("the share name %q has characters diskyard cannot use; rename the config file first", s.Name))
	}

	// The folder: /mnt/user/<name>, or /mnt/<pool>/<name> for a share that
	// lived only on the fast pool.
	switch {
	case s.UseCache == CacheOnly:
		if s.CachePool == "" {
			return fail("it lives only on the fast pool, and the config does not name the pool")
		}
		if s.CachePool == "." || s.CachePool == ".." || strings.ContainsAny(s.CachePool, `/\`) {
			return fail("shareCachePool must name a single pool under /mnt")
		}
		sh.Path = filepath.Join("/mnt", s.CachePool, s.Name)
	default:
		sh.Path = filepath.Join(root, s.Name)
	}

	// SMB export.
	switch s.SMBExport {
	case Exported:
		sh.SMB.Enabled, sh.SMB.Browseable = true, true
	case ExportedHidden:
		sh.SMB.Enabled, sh.SMB.Browseable = true, false
	case NotExported, "":
	default:
		warn("shareExport %q is not one diskyard understands; the share is imported without SMB", string(s.SMBExport))
	}

	// The comment, checked the way the rest of diskyard checks one.
	if sh.Comment != "" {
		trial := domain.Share{
			Name: s.Name, Path: sh.Path, Comment: sh.Comment, NFS: domain.NFSConfig{Enabled: true, Clients: []domain.NFSClient{{Host: "*", Squash: domain.SquashRoot}}},
		}
		if trial.Validate() != nil {
			warn("comment %q has characters diskyard does not accept; it was left out", sh.Comment)
			sh.Comment = ""
		}
	}

	// An NFS-only export needs no SMB users or permissions.
	if sh.SMB.Enabled {
		switch s.SMBSecurity {
		case SecurityPublic:
			sh.SMB.Access = domain.AccessPublic
		case SecuritySecure:
			writers := map[string]string{}
			for _, u := range s.SMBWriteList {
				writers[u] = domain.PermRW
			}
			if len(writers) == 0 {
				// Unraid's secure share with an empty write list: read only.
				sh.SMB.Access = domain.AccessReadOnly
			} else {
				sh.SMB.Access = domain.AccessSecure
				sh.SMB.Users = writers
			}
		case SecurityPrivate:
			users := map[string]string{}
			for _, u := range s.SMBReadList {
				users[u] = domain.PermRO
			}
			for _, u := range s.SMBWriteList {
				users[u] = domain.PermRW // the write list wins, as in Samba
			}
			if len(users) == 0 {
				return fail("it is private, and neither its read nor its write list names anyone")
			}
			sh.SMB.Access = domain.AccessPrivate
			sh.SMB.Users = users
		default:
			if s.SMBSecurity == "" {
				return fail("it has no shareSecurity setting; diskyard cannot guess who may use it")
			}
			return fail(fmt.Sprintf("its shareSecurity %q is not one diskyard understands (public, secure or private)", string(s.SMBSecurity)))
		}
		for _, u := range slices.Concat(s.SMBReadList, s.SMBWriteList) {
			if !knownUsers[u] {
				warn("%s is not one of the config folder's share users; diskyard will not create them, so add them before importing", u)
			}
		}
	}

	// NFS export.
	switch s.NFSExport {
	case Exported:
		sh.NFS.Enabled = true
		sh.NFS.FSID = s.NFSFsid
		switch s.NFSSecurity {
		case NFSPublic, NFSSecure:
			// Unraid exports these as *(sec=sys,rw|ro,insecure,
			// anongid=100,anonuid=99,all_squash): every client works as
			// user 99 and group 100.
			uid, gid := domain.UnraidOwnerUID, domain.UnraidOwnerGID
			sh.NFS.Clients = []domain.NFSClient{{Host: "*", ReadOnly: s.NFSSecurity == NFSSecure, Squash: domain.SquashAll, AnonUID: &uid, AnonGID: &gid}}
			warn("insecure is dropped: NFS clients must now connect from a privileged port")
		case NFSPrivate:
			clients := []domain.NFSClient{}
			for _, hc := range s.NFSHosts {
				cl, warns, restrs := mapNFSClient(hc)
				imp.Warnings = append(imp.Warnings, warns...)
				imp.Restrictions = append(imp.Restrictions, restrs...)
				if cl.Host != "" {
					clients = append(clients, cl)
				}
			}
			if len(clients) == 0 {
				return fail("it is exported over NFS, but its host list names no clients diskyard can use")
			}
			sh.NFS.Clients = clients
		default:
			if s.NFSSecurity == "" {
				return fail("it is exported over NFS, but has no shareSecurityNFS setting")
			}
			return fail(fmt.Sprintf("its shareSecurityNFS %q is not one diskyard understands (public, secure or private)", string(s.NFSSecurity)))
		}
	case NotExported, "":
	default:
		warn("shareExportNFS %q is not one diskyard understands; the share is imported without NFS", string(s.NFSExport))
	}

	// Cache: a folder rule, not the share's definition, decides where new
	// files go.
	switch s.UseCache {
	case CacheYes, CachePrefer:
		warn("Unraid kept new files on fast storage first; set up a folder rule under Storage > Folders for this share")
	case CacheNo, CacheOnly:
		// Cache-only shares already live on their pool; the import is faithful.
	default:
		if s.UseCache == "" {
			// Unraid always writes it; nothing to say about an absent one.
		} else {
			warn("shareUseCache %q is not one diskyard understands; the share is imported as if new files went to the hard disks first", string(s.UseCache))
		}
	}

	// Time Machine, on the one share shape that can carry it.
	if s.TimeMachine {
		switch {
		case !sh.SMB.Enabled:
			warn("Time Machine is not carried over: the share is not exported over SMB")
		case sh.SMB.Access != domain.AccessPrivate:
			warn("Time Machine is left off: diskyard allows it only on shares limited to listed users")
		default:
			sh.SMB.TimeMachine = true
		}
	}

	if !sh.SMB.Enabled && !sh.NFS.Enabled {
		return fail("it is exported neither over SMB nor NFS")
	}

	imp.Share = sh
	if err := sh.Validate(); err != nil {
		imp.Unsupported = "diskyard does not accept it: " + err.Error()
	}
	return imp
}

// mapNFSClient maps one host(opts) entry, mirroring how diskyard's own
// imports read /etc/exports options.
func mapNFSClient(h NFSClient) (domain.NFSClient, []string, []string) {
	cl := domain.NFSClient{Host: h.Host, ReadOnly: true, Squash: domain.SquashRoot}
	var warns, restrs []string
	if err := domain.ValidateNFSHost(h.Host); err != nil {
		return domain.NFSClient{}, []string{fmt.Sprintf("client %s is not carried over (diskyard accepts *, an address, a network or a host name): it loses access", h.Host)}, nil
	}
	rootSquash, allSquash := true, false
	for _, o := range h.Opts {
		key, val, _ := strings.Cut(o, "=")
		switch key {
		case "":
		case "ro":
			cl.ReadOnly = true
		case "rw":
			cl.ReadOnly = false
		case "root_squash":
			rootSquash = true
		case "no_root_squash":
			rootSquash = false
		case "all_squash":
			allSquash = true
		case "no_all_squash":
			allSquash = false
		case "sync":
			cl.Async = false
		case "async":
			cl.Async = true
		case "anonuid", "anongid":
			n, err := strconv.Atoi(val)
			trial := domain.NFSClient{Host: h.Host, Squash: domain.SquashAll}
			if key == "anonuid" {
				trial.AnonUID = &n
			} else {
				trial.AnonGID = &n
			}
			trialCfg := domain.NFSConfig{Clients: []domain.NFSClient{trial}}
			if err != nil || trialCfg.Validate() != nil {
				restrs = append(restrs, fmt.Sprintf("%s=%s for %s is not accepted by diskyard: squashed users would map to nobody instead, whose access to the files may differ", key, val, h.Host))
				continue
			}
			if key == "anonuid" {
				cl.AnonUID = &n
			} else {
				cl.AnonGID = &n
			}
		case "sec":
			if val != "sys" {
				restrs = append(restrs, fmt.Sprintf("sec=%s requires Kerberos for %s; diskyard exports with the default sec=sys, which trusts the client's user ids", val, h.Host))
			}
		case "secure", "no_subtree_check", "wdelay", "no_wdelay", "hide":
			// diskyard's exports keep these defaults.
		case "subtree_check":
			restrs = append(restrs, fmt.Sprintf("subtree_check stops clients of %s from reaching files outside the exported folder on the same filesystem; diskyard exports with no_subtree_check", h.Host))
		case "insecure":
			warns = append(warns, fmt.Sprintf("insecure is dropped: %s must now connect from a privileged port", h.Host))
		case "nohide", "crossmnt":
			warns = append(warns, fmt.Sprintf("%s is dropped: filesystems mounted inside the folder will not be visible to %s", key, h.Host))
		case "mountpoint", "mp":
			restrs = append(restrs, fmt.Sprintf("%s exports the folder only while a filesystem is mounted there; diskyard would export the empty folder underneath when it is not", key))
		default:
			warns = append(warns, fmt.Sprintf("option %s for %s is not carried over", o, h.Host))
		}
	}
	switch {
	case allSquash:
		cl.Squash = domain.SquashAll
	case rootSquash:
		cl.Squash = domain.SquashRoot
	default:
		cl.Squash = domain.SquashNone
	}
	return cl, warns, restrs
}
