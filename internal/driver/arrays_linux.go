package driver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"diskyard/internal/domain"
	"golang.org/x/sys/unix"
)

func init() {
	allowedTools["snapraid"] = true
	allowedTools["smbstatus"] = true
}

// inspectSnapRAIDAndMergerFS reads real SnapRAID (/etc/snapraid.conf + snapraid status)
// and mergerfs (/proc/mounts fuse.mergerfs + unix.Statfs) arrays on Linux.
func (h *LinuxHost) inspectSnapRAIDAndMergerFS(ctx context.Context, rep *domain.StorageReport) {
	// 1. SnapRAID (/etc/snapraid.conf)
	if f, err := os.Open("/etc/snapraid.conf"); err == nil {
		defer f.Close()
		var members []domain.PoolMember
		parityCount := 0
		dataCount := 0
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			key := strings.ToLower(fields[0])
			switch {
			case key == "parity" || strings.HasSuffix(key, "-parity"):
				parityCount++
				members = append(members, domain.PoolMember{
					Name: key, Path: fields[1], State: "online",
				})
			case key == "data" && len(fields) >= 3:
				dataCount++
				members = append(members, domain.PoolMember{
					Name: fields[1], Path: fields[2], State: "online",
				})
			}
		}
		if len(members) > 0 {
			pool := domain.Pool{
				Kind:      "snapraid",
				Name:      "snapraid",
				State:     "online",
				Layout:    fmt.Sprintf("%d-data / %d-parity", dataCount, parityCount),
				Members:   members,
				CanScrub:  true,
				CanSync:   true,
				CanModify: false,
			}
			if findTool("snapraid") != "" {
				out, _, code, err := runTool(ctx, "snapraid", []string{"status"}, "")
				if err == nil {
					for _, line := range strings.Split(out, "\n") {
						l := strings.TrimSpace(line)
						if strings.Contains(l, "DANGER!") || strings.Contains(l, "error") {
							pool.State = "degraded"
							rep.Problems = append(rep.Problems, "SnapRAID: "+l)
						}
						if strings.Contains(l, "oldest block was scrubbed") {
							pool.LastScrub = l
						}
					}
					if code != 0 && pool.State == "online" {
						pool.State = "degraded"
					}
				}
			}
			rep.Pools = append(rep.Pools, pool)
		}
	}

	// 2. mergerfs (/proc/mounts fuse.mergerfs)
	if f, err := os.Open("/proc/mounts"); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 3 || fields[2] != "fuse.mergerfs" {
				continue
			}
			src := fields[0]
			mp := strings.ReplaceAll(fields[1], `\040`, " ")
			branches := strings.Split(src, ":")
			members := make([]domain.PoolMember, 0, len(branches))
			for _, br := range branches {
				if br == "" {
					continue
				}
				mState := "online"
				if _, err := os.Stat(br); err != nil {
					mState = "faulted"
					rep.Problems = append(rep.Problems, fmt.Sprintf("mergerfs %s branch %s is inaccessible", mp, br))
				}
				members = append(members, domain.PoolMember{
					Name: filepath.Base(br), Path: br, State: mState,
				})
			}
			var sz, used, free int64
			var st unix.Statfs_t
			if err := unix.Statfs(mp, &st); err == nil {
				sz = int64(st.Blocks) * int64(st.Bsize)
				free = int64(st.Bavail) * int64(st.Bsize)
				used = sz - int64(st.Bfree)*int64(st.Bsize)
			}
			state := "online"
			for _, m := range members {
				if m.State != "online" {
					state = "degraded"
				}
			}
			name := filepath.Base(mp)
			if name == "" || name == "/" {
				name = "mergerfs"
			}
			rep.Pools = append(rep.Pools, domain.Pool{
				Kind:       "mergerfs",
				Name:       name,
				State:      state,
				Mountpoint: mp,
				SizeBytes:  sz,
				UsedBytes:  used,
				FreeBytes:  free,
				Layout:     fmt.Sprintf("union (%d branches)", len(members)),
				Members:    members,
			})
		}
	}
}

// --- Connected Clients (SMB via smbstatus -j + NFS via /proc/fs/nfsd/clients) ---

func (h *LinuxHost) ListClients(ctx context.Context) ([]domain.ConnectedClient, error) {
	out := make([]domain.ConnectedClient, 0)
	if findTool("smbstatus") != "" {
		stdout, _, code, err := runTool(ctx, "smbstatus", []string{"-j"}, "")
		if err == nil && code == 0 {
			var parsed struct {
				Sessions map[string]struct {
					Username      string `json:"username"`
					RemoteMachine string `json:"remote_machine"`
				} `json:"sessions"`
				Tcons map[string]struct {
					Service   string `json:"service"`
					Machine   string `json:"machine"`
					SessionID string `json:"session_id"`
				} `json:"tcons"`
			}
			if json.Unmarshal([]byte(stdout), &parsed) == nil {
				for _, tc := range parsed.Tcons {
					if tc.Service == "IPC$" {
						continue
					}
					user := ""
					addr := tc.Machine
					if sess, ok := parsed.Sessions[tc.SessionID]; ok {
						user = sess.Username
						if sess.RemoteMachine != "" {
							addr = sess.RemoteMachine
						}
					}
					out = append(out, domain.ConnectedClient{
						Protocol: "smb",
						Username: user,
						Address:  addr,
						Share:    tc.Service,
					})
				}
			}
		}
	}
	if entries, err := os.ReadDir("/proc/fs/nfsd/clients"); err == nil {
		for _, de := range entries {
			infoRaw, err := os.ReadFile(filepath.Join("/proc/fs/nfsd/clients", de.Name(), "info"))
			if err != nil {
				continue
			}
			addr := de.Name()
			for _, line := range strings.Split(string(infoRaw), "\n") {
				if strings.HasPrefix(line, "address:") {
					addr = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "address:")), `"`)
				}
			}
			out = append(out, domain.ConnectedClient{Protocol: "nfs", Address: addr})
		}
	}
	return out, nil
}

func (h *LinuxHost) DisconnectShareClients(ctx context.Context, shareName string) error {
	if !domain.ShareNameRe.MatchString(shareName) {
		return fmt.Errorf("invalid share name %q", shareName)
	}
	if findTool("smbcontrol") == "" {
		return errors.New("smbcontrol is not installed")
	}
	_, stderr, code, err := runTool(ctx, "smbcontrol", []string{"smbd", "close-share", shareName}, "")
	if err != nil || code != 0 {
		return fmt.Errorf("smbcontrol close-share %s: %s %v", shareName, strings.TrimSpace(stderr), err)
	}
	return nil
}

// --- Existing Share Import (parses hand-written smb.conf and /etc/exports) ---

func (h *LinuxHost) InspectImportableShares(_ context.Context, cfg domain.SystemConfig, existing []domain.Share) ([]domain.ImportableShare, error) {
	managed := make(map[string]bool, len(existing))
	for _, s := range existing {
		managed[strings.ToLower(s.Name)] = true
	}
	found := make(map[string]*domain.ImportableShare)

	// 1. Parse hand-written sections from smb.conf
	if raw, err := os.ReadFile(cfg.SambaMain); err == nil {
		var curName string
		kv := map[string]string{}
		flush := func() {
			if curName == "" || strings.EqualFold(curName, "global") || strings.EqualFold(curName, "homes") || strings.EqualFold(curName, "printers") {
				return
			}
			if managed[strings.ToLower(curName)] || kv["path"] == "" {
				return
			}
			sh := domain.Share{
				Name:    curName,
				Path:    filepath.Clean(kv["path"]),
				Comment: kv["comment"],
				SMB: domain.SMBConfig{
					Enabled:    true,
					Browseable: !strings.EqualFold(kv["browseable"], "no"),
					Access:     domain.AccessPublic,
				},
			}
			if strings.EqualFold(kv["guest ok"], "no") || kv["valid users"] != "" {
				sh.SMB.Access = domain.AccessPrivate
				sh.SMB.Users = map[string]string{}
				for _, u := range strings.Fields(kv["valid users"]) {
					u = strings.TrimPrefix(u, "@")
					if domain.UserNameRe.MatchString(u) {
						sh.SMB.Users[u] = domain.PermRO
					}
				}
				for _, u := range strings.Fields(kv["write list"]) {
					if domain.UserNameRe.MatchString(u) {
						sh.SMB.Users[u] = domain.PermRW
					}
				}
			}
			found[strings.ToLower(curName)] = &domain.ImportableShare{Share: sh, Source: "smb.conf"}
		}
		for _, line := range strings.Split(string(raw), "\n") {
			l := strings.TrimSpace(line)
			if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") {
				continue
			}
			if strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]") {
				flush()
				curName = strings.TrimSpace(l[1 : len(l)-1])
				kv = map[string]string{}
				continue
			}
			if k, v, ok := strings.Cut(l, "="); ok {
				kv[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
			}
		}
		flush()
	}

	// 2. Parse /etc/exports
	if raw, err := os.ReadFile("/etc/exports"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			l := strings.TrimSpace(line)
			if l == "" || strings.HasPrefix(l, "#") {
				continue
			}
			fields := strings.Fields(l)
			if len(fields) < 2 || !filepath.IsAbs(fields[0]) {
				continue
			}
			p := filepath.Clean(fields[0])
			name := filepath.Base(p)
			if managed[strings.ToLower(name)] || !domain.ShareNameRe.MatchString(name) {
				continue
			}
			var clients []domain.NFSClient
			for _, tok := range fields[1:] {
				host, optRaw, hasOpt := strings.Cut(tok, "(")
				optRaw = strings.TrimSuffix(optRaw, ")")
				cl := domain.NFSClient{Host: host, Squash: domain.SquashRoot}
				if hasOpt {
					for _, opt := range strings.Split(optRaw, ",") {
						switch opt {
						case "ro":
							cl.ReadOnly = true
						case "no_root_squash":
							cl.Squash = domain.SquashNone
						case "all_squash":
							cl.Squash = domain.SquashAll
						case "async":
							cl.Async = true
						}
					}
				}
				if domain.ValidateNFSHost(cl.Host) == nil {
					clients = append(clients, cl)
				}
			}
			if len(clients) == 0 {
				continue
			}
			if imp, ok := found[strings.ToLower(name)]; ok {
				imp.Share.NFS = domain.NFSConfig{Enabled: true, Clients: clients}
				imp.Source = "smb.conf + /etc/exports"
			} else {
				found[strings.ToLower(name)] = &domain.ImportableShare{
					Share:  domain.Share{Name: name, Path: p, NFS: domain.NFSConfig{Enabled: true, Clients: clients}},
					Source: "/etc/exports",
				}
			}
		}
	}

	out := make([]domain.ImportableShare, 0, len(found))
	for _, v := range found {
		out = append(out, *v)
	}
	return out, nil
}
