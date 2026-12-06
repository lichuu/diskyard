package demo

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"diskyard/internal/system"
)

// The demo's connected clients are files the fake host answers from, read
// by the real clients package, as the disks are:
//   - alice on her laptop (SMB 3.1.1, encrypted) with documents and media
//     open, and three files open;
//   - bob (SMB 3.1.1, signed) on documents;
//   - the scanner, an old SMB1 device that signs, on scans;
//   - one NFS 4.2 client mounting media.
//
// Times are relative to when the demo starts or is reset (Seed), not to the
// hourly refresh, so the sessions age as real ones do until the next reset.

type demoSession struct {
	id, pid, uid, user, machine, addr, dialect string
	since                                      time.Duration
	encrypt, sign                              string // "full" or "none"
	shares                                     []string
	files                                      []string
}

var demoSessions = []demoSession{
	{id: "2843091712", pid: "4120", uid: "1000", user: "alice", machine: "192.0.2.21", addr: "ipv4:192.0.2.21:50412",
		dialect: "SMB3_11", since: 2*time.Hour + 14*time.Minute, encrypt: "full", sign: "none",
		shares: []string{"documents", "media"}, files: []string{"documents/2026/tax-return.pdf", "documents/2026/budget.ods", "media/films/holiday.mkv"}},
	{id: "1077952576", pid: "4388", uid: "1001", user: "bob", machine: "192.0.2.34", addr: "ipv4:192.0.2.34:49822",
		dialect: "SMB3_11", since: 47 * time.Minute, encrypt: "none", sign: "full",
		shares: []string{"documents"}},
	{id: "3355443264", pid: "4512", uid: "1002", user: "scanner", machine: "SCANNER", addr: "ipv4:192.0.2.40:1029",
		dialect: "NT1", since: 6 * time.Minute, encrypt: "none", sign: "full",
		shares: []string{"scans"}},
}

// writeClients writes the fake smbstatus output and the NFS server's client
// list in dir (the System's Root), with times relative to now.
func writeClients(dir string, now time.Time) error {
	stamp := func(ago time.Duration) string { return now.Add(-ago).Format("2006-01-02T15:04:05.000000-07:00") }
	crypto := func(degree string) map[string]string {
		if degree == "full" {
			return map[string]string{"cipher": "AES-128-GCM", "degree": "full"}
		}
		return map[string]string{"cipher": "", "degree": "none"}
	}
	sessions := map[string]any{}
	tcons := map[string]any{}
	files := map[string]any{}
	n := 0
	for _, s := range demoSessions {
		server := map[string]string{"pid": s.pid, "task_id": "0", "vnn": "4294967295", "unique_id": "1" + s.id}
		sessions[s.id] = map[string]any{
			"session_id": s.id, "server_id": server, "uid": s.uid, "gid": "100", "username": s.user, "groupname": "users",
			"creation_time": stamp(s.since), "auth_time": stamp(s.since), "remote_machine": s.machine, "hostname": s.addr,
			"session_dialect": s.dialect, "encryption": crypto(s.encrypt), "signing": crypto(s.sign),
		}
		for i, sh := range append([]string{"IPC$"}, s.shares...) {
			n++
			id := fmt.Sprint(600000000 + n)
			tcons[id] = map[string]any{
				"service": sh, "server_id": server, "tcon_id": id, "session_id": s.id, "machine": s.machine,
				"connected_at": stamp(s.since - time.Duration(i)*3*time.Minute), "encryption": crypto(s.encrypt), "signing": crypto(s.sign),
			}
		}
		for i, f := range s.files {
			files["/mnt/"+f] = map[string]any{
				"service_path": "/mnt/" + filepath.Dir(f), "filename": filepath.Base(f),
				"opens": map[string]any{
					fmt.Sprintf("%s/%d", s.pid, i+1): map[string]any{"server_id": server, "uid": s.uid, "share_file_id": i + 1, "opened_at": stamp(s.since - 10*time.Minute)},
				},
			}
		}
	}
	doc := map[string]any{
		"timestamp": now.Format("2006-01-02T15:04:05.000000-0700"), "version": "4.19.5-Debian", "smb_conf": "/etc/samba/smb.conf",
		"sessions": sessions, "tcons": tcons, "open_files": files,
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFile(dir, "fake/smbstatus.json", append(b, '\n')); err != nil {
		return err
	}

	// The kernel's NFSv4 client list. Only the client's own files are
	// replaced; the directory stays.
	info := "clientid: 0x5f1d2c3b4a596877\n" +
		"address: \"192.0.2.52:803\"\n" +
		"status: confirmed\n" +
		"seconds from last renew: 21\n" +
		"name: \"Linux NFSv4.2 media-player\"\n" +
		"minor version: 2\n" +
		"Implementation domain: \"kernel.org\"\n" +
		"Implementation name: \"Linux 6.12.0-1-amd64 #1 SMP PREEMPT_DYNAMIC Debian x86_64\"\n" +
		"Implementation time: [0, 0]\n" +
		"callback state: UP\n" +
		"callback address: \"192.0.2.52:0\"\n"
	return writeFile(dir, "proc/fs/nfsd/clients/1/info", []byte(info))
}

func writeFile(dir, name string, data []byte) error {
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return system.WriteAtomic(path, data, 0o644)
}
