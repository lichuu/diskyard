package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"
)

func init() {
	// Extend allowlist for Phase 2 & 3 tools (still strictly fixed directories, no shell).
	for _, t := range []string{"restic", "rclone", "ssh", "mdadm", "pvcreate", "vgcreate", "vgextend", "lvcreate", "mount", "umount", "mountpoint"} {
		allowedTools[t] = true
	}
}

// --- Phase 3: Enhanced Storage Inspection (SMART + ZFS + Btrfs + mdadm + LVM) ---

func (h *LinuxHost) inspectExtraStorage(ctx context.Context, rep *domain.StorageReport) {
	// 1. SMART health with --nocheck=standby so sleeping disks are never woken.
	if findTool("smartctl") != "" {
		for i := range rep.Disks {
			d := &rep.Disks[i]
			if !domain.DevPathRe.MatchString(d.Path) {
				continue
			}
			out, _, code, err := runTool(ctx, "smartctl", []string{"--nocheck=standby", "-j", "-H", "-A", d.Path}, "")
			if err != nil {
				continue
			}
			// smartctl exit bit 1 (code 2) indicates standby mode
			if code == 2 {
				d.Health = "asleep"
				continue
			}
			var sc struct {
				SmartStatus struct {
					Passed bool `json:"passed"`
				} `json:"smart_status"`
				Temperature struct {
					Current int `json:"current"`
				} `json:"temperature"`
				PowerOnTime struct {
					Hours int `json:"hours"`
				} `json:"power_on_time"`
			}
			if json.Unmarshal([]byte(out), &sc) == nil {
				if sc.SmartStatus.Passed {
					d.Health = "ok"
				} else if code != 0 {
					d.Health = "failing"
					rep.Problems = append(rep.Problems, fmt.Sprintf("Disk %s failed SMART health check", d.Name))
				}
				if sc.Temperature.Current > 0 {
					t := sc.Temperature.Current
					d.TempC = &t
					if t >= 55 {
						rep.Problems = append(rep.Problems, fmt.Sprintf("Disk %s temperature is high (%d°C)", d.Name, t))
					}
				}
				if sc.PowerOnTime.Hours > 0 {
					hr := sc.PowerOnTime.Hours
					d.PowerHours = &hr
				}
			}
		}
	}

	// 2. mdadm arrays from /proc/mdstat
	if raw, err := os.ReadFile("/proc/mdstat"); err == nil {
		lines := strings.Split(string(raw), "\n")
		for i := 0; i < len(lines); i++ {
			line := strings.TrimSpace(lines[i])
			if !strings.HasPrefix(line, "md") || !strings.Contains(line, ":") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			name := strings.TrimSuffix(fields[0], ":")
			state := "online"
			if fields[2] != "active" {
				state = "degraded"
			}
			layout := fields[3]
			var members []domain.PoolMember
			for _, f := range fields[4:] {
				dev := strings.SplitN(f, "[", 2)[0]
				mState := "online"
				if strings.Contains(f, "(F)") {
					mState = "faulted"
					state = "degraded"
				}
				members = append(members, domain.PoolMember{Name: dev, Path: "/dev/" + dev, State: mState})
			}
			if i+1 < len(lines) && strings.Contains(lines[i+1], "_") {
				state = "degraded"
			}
			if state != "online" {
				rep.Problems = append(rep.Problems, fmt.Sprintf("mdadm array %s is %s", name, state))
			}
			rep.Pools = append(rep.Pools, domain.Pool{
				Kind: "mdadm", Name: name, State: state, Layout: layout,
				Members: members, CanScrub: true, CanModify: true,
			})
		}
	}

	// 3. LVM volume groups via vgs --reportformat json
	if findTool("vgs") != "" {
		if out, _, code, err := runTool(ctx, "vgs", []string{"--reportformat", "json", "--units", "b", "--nosuffix", "-o", "vg_name,vg_size,vg_free"}, ""); err == nil && code == 0 {
			var parsed struct {
				Report []struct {
					VG []struct {
						Name string `json:"vg_name"`
						Size string `json:"vg_size"`
						Free string `json:"vg_free"`
					} `json:"vg"`
				} `json:"report"`
			}
			if json.Unmarshal([]byte(out), &parsed) == nil {
				for _, r := range parsed.Report {
					for _, vg := range r.VG {
						sz, _ := strconv.ParseInt(vg.Size, 10, 64)
						free, _ := strconv.ParseInt(vg.Free, 10, 64)
						rep.Pools = append(rep.Pools, domain.Pool{
							Kind: "lvm", Name: vg.Name, State: "online", Layout: "lvm",
							SizeBytes: sz, FreeBytes: free, UsedBytes: sz - free,
							Members: []domain.PoolMember{}, CanModify: true,
						})
					}
				}
			}
		}
	}

	// 4. Enrich ZFS pools with per-member status and error counts via `zpool status -P`
	if findTool("zpool") != "" {
		for i := range rep.Pools {
			if rep.Pools[i].Kind != "zfs" {
				continue
			}
			out, _, code, err := runTool(ctx, "zpool", []string{"status", "-P", rep.Pools[i].Name}, "")
			if err != nil || code != 0 {
				continue
			}
			inConfig := false
			for _, line := range strings.Split(out, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "scan:") && strings.Contains(trimmed, "scrub") {
					rep.Pools[i].LastScrub = strings.TrimSpace(strings.TrimPrefix(trimmed, "scan:"))
				}
				if strings.HasPrefix(trimmed, "NAME") && strings.Contains(trimmed, "READ") {
					inConfig = true
					continue
				}
				if !inConfig || trimmed == "" || strings.HasPrefix(trimmed, "errors:") {
					if strings.HasPrefix(trimmed, "errors:") {
						inConfig = false
					}
					continue
				}
				f := strings.Fields(trimmed)
				if len(f) < 5 || f[0] == rep.Pools[i].Name {
					continue
				}
				if strings.HasPrefix(f[0], "mirror-") || strings.HasPrefix(f[0], "raidz") || f[0] == "logs" || f[0] == "cache" || f[0] == "spares" {
					if rep.Pools[i].Layout == "" {
						rep.Pools[i].Layout = strings.SplitN(f[0], "-", 2)[0]
					}
					continue
				}
				rErr, _ := strconv.ParseInt(f[2], 10, 64)
				wErr, _ := strconv.ParseInt(f[3], 10, 64)
				cErr, _ := strconv.ParseInt(f[4], 10, 64)
				mState := strings.ToLower(f[1])
				rep.Pools[i].Members = append(rep.Pools[i].Members, domain.PoolMember{
					Name: filepath.Base(f[0]), Path: f[0], State: mState,
					ReadErr: rErr, WriteErr: wErr, CksumErr: cErr,
				})
				if mState != "online" || rErr+wErr+cErr > 0 {
					rep.Problems = append(rep.Problems, fmt.Sprintf("ZFS member %s in pool %s is %s (R:%d W:%d C:%d)", filepath.Base(f[0]), rep.Pools[i].Name, mState, rErr, wErr, cErr))
				}
			}
		}
	}

	// 5. Btrfs filesystems via `btrfs filesystem show`
	if findTool("btrfs") != "" {
		if out, _, code, err := runTool(ctx, "btrfs", []string{"filesystem", "show"}, ""); err == nil && code == 0 {
			var cur *domain.Pool
			for _, line := range strings.Split(out, "\n") {
				t := strings.TrimSpace(line)
				if strings.HasPrefix(t, "Label:") {
					if cur != nil {
						rep.Pools = append(rep.Pools, *cur)
					}
					label := "btrfs"
					if idx := strings.Index(t, "'"); idx >= 0 {
						rest := t[idx+1:]
						if end := strings.Index(rest, "'"); end > 0 {
							label = rest[:end]
						}
					}
					cur = &domain.Pool{Kind: "btrfs", Name: label, State: "online", CanScrub: true, CanModify: true, Members: []domain.PoolMember{}}
				} else if cur != nil && strings.HasPrefix(t, "devid") {
					f := strings.Fields(t)
					if len(f) >= 8 {
						devPath := f[len(f)-1]
						cur.Members = append(cur.Members, domain.PoolMember{Name: filepath.Base(devPath), Path: devPath, State: "online"})
					}
				}
			}
			if cur != nil {
				rep.Pools = append(rep.Pools, *cur)
			}
		}
	}

	// 6. SnapRAID & mergerfs mixed-disk arrays
	h.inspectSnapRAIDAndMergerFS(ctx, rep)
}

// --- Phase 2: Snapshots (ZFS & Btrfs) ---

func (h *LinuxHost) ListSnapshots(ctx context.Context, shareName, sharePath string) ([]domain.Snapshot, error) {
	if findTool("zfs") != "" {
		if ds, err := zfsDatasetForPath(ctx, sharePath); err == nil && ds != "" {
			out, _, code, err := runTool(ctx, "zfs", []string{"list", "-Hp", "-t", "snapshot", "-d", "1", "-o", "name,creation,used", "-s", "creation", ds}, "")
			if err == nil && code == 0 {
				var snaps []domain.Snapshot
				for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
					f := strings.Split(line, "\t")
					if len(f) < 3 {
						continue
					}
					_, snapName, ok := strings.Cut(f[0], "@")
					if !ok {
						continue
					}
					sec, _ := strconv.ParseInt(f[1], 10, 64)
					used, _ := strconv.ParseInt(f[2], 10, 64)
					snaps = append(snaps, domain.Snapshot{
						Name: snapName, Share: shareName, Backend: "zfs", Dataset: ds,
						CreatedAt: time.Unix(sec, 0).UTC().Format(time.RFC3339), UsedBytes: used,
					})
				}
				return snaps, nil
			}
		}
	}
	// Btrfs .snapshots directory fallback
	snapDir := filepath.Join(sharePath, ".snapshots")
	entries, err := os.ReadDir(snapDir)
	if err != nil {
		return []domain.Snapshot{}, nil
	}
	out := make([]domain.Snapshot, 0, len(entries))
	for _, de := range entries {
		if !de.IsDir() {
			continue
		}
		info, _ := de.Info()
		ts := ""
		if info != nil {
			ts = info.ModTime().UTC().Format(time.RFC3339)
		}
		out = append(out, domain.Snapshot{Name: de.Name(), Share: shareName, Backend: "btrfs", CreatedAt: ts})
	}
	return out, nil
}

func (h *LinuxHost) CreateSnapshot(ctx context.Context, shareName, sharePath, snapName string) (domain.Snapshot, error) {
	if !domain.SnapNameRe.MatchString(snapName) {
		return domain.Snapshot{}, fmt.Errorf("invalid snapshot name %q", snapName)
	}
	if findTool("zfs") != "" {
		if ds, err := zfsDatasetForPath(ctx, sharePath); err == nil && ds != "" {
			_, stderr, code, err := runTool(ctx, "zfs", []string{"snapshot", ds + "@" + snapName}, "")
			if err != nil || code != 0 {
				return domain.Snapshot{}, fmt.Errorf("zfs snapshot: %s %v", strings.TrimSpace(stderr), err)
			}
			return domain.Snapshot{Name: snapName, Share: shareName, Backend: "zfs", Dataset: ds, CreatedAt: time.Now().UTC().Format(time.RFC3339)}, nil
		}
	}
	if findTool("btrfs") != "" {
		snapDir := filepath.Join(sharePath, ".snapshots")
		_ = os.MkdirAll(snapDir, 0o755)
		dest := filepath.Join(snapDir, snapName)
		_, stderr, code, err := runTool(ctx, "btrfs", []string{"subvolume", "snapshot", "-r", sharePath, dest}, "")
		if err != nil || code != 0 {
			return domain.Snapshot{}, fmt.Errorf("btrfs snapshot: %s %v", strings.TrimSpace(stderr), err)
		}
		return domain.Snapshot{Name: snapName, Share: shareName, Backend: "btrfs", CreatedAt: time.Now().UTC().Format(time.RFC3339)}, nil
	}
	return domain.Snapshot{}, errors.New("neither ZFS dataset nor Btrfs subvolume available for " + sharePath)
}

func (h *LinuxHost) DeleteSnapshot(ctx context.Context, _, sharePath, snapName string) error {
	if !domain.SnapNameRe.MatchString(snapName) {
		return fmt.Errorf("invalid snapshot name %q", snapName)
	}
	if findTool("zfs") != "" {
		if ds, err := zfsDatasetForPath(ctx, sharePath); err == nil && ds != "" {
			_, stderr, code, err := runTool(ctx, "zfs", []string{"destroy", ds + "@" + snapName}, "")
			if err != nil || code != 0 {
				return fmt.Errorf("zfs destroy: %s %v", strings.TrimSpace(stderr), err)
			}
			return nil
		}
	}
	if findTool("btrfs") != "" {
		dest := filepath.Join(sharePath, ".snapshots", snapName)
		_, stderr, code, err := runTool(ctx, "btrfs", []string{"subvolume", "delete", dest}, "")
		if err != nil || code != 0 {
			return fmt.Errorf("btrfs subvolume delete: %s %v", strings.TrimSpace(stderr), err)
		}
		return nil
	}
	return errors.New("snapshot backend not available")
}

func zfsDatasetForPath(ctx context.Context, path string) (string, error) {
	out, _, code, err := runTool(ctx, "zfs", []string{"list", "-Ho", "name,mountpoint"}, "")
	if err != nil || code != 0 {
		return "", err
	}
	clean := filepath.Clean(path)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 2 && filepath.Clean(f[1]) == clean {
			return f[0], nil
		}
	}
	return "", nil
}

// --- Phase 2: Cloud Remotes & Mirrors (rclone managed cleanly via diskyard) ---

const rcloneConfigPath = "/etc/diskyard/rclone.conf"

func (h *LinuxHost) ListCloudRemotes(ctx context.Context) ([]domain.CloudRemote, error) {
	if findTool("rclone") == "" || !fileExists(rcloneConfigPath) {
		return []domain.CloudRemote{}, nil
	}
	out, _, code, err := runTool(ctx, "rclone", []string{"config", "dump", "--config", rcloneConfigPath}, "")
	if err != nil || code != 0 {
		return []domain.CloudRemote{}, nil
	}
	var dump map[string]map[string]string
	if err := json.Unmarshal([]byte(out), &dump); err != nil {
		return nil, err
	}
	res := make([]domain.CloudRemote, 0, len(dump))
	for name, kv := range dump {
		res = append(res, domain.CloudRemote{
			Name:      name,
			Provider:  kv["type"],
			Endpoint:  kv["endpoint"],
			Region:    kv["region"],
			HasSecret: kv["secret_access_key"] != "" || kv["key"] != "" || kv["pass"] != "",
		})
	}
	return res, nil
}

func (h *LinuxHost) SaveCloudRemote(ctx context.Context, remote domain.CloudRemote, secret string) error {
	if !domain.RemoteNameRe.MatchString(remote.Name) {
		return fmt.Errorf("invalid remote name %q", remote.Name)
	}
	if findTool("rclone") == "" {
		return errors.New("rclone is not installed")
	}
	_ = os.MkdirAll(filepath.Dir(rcloneConfigPath), 0o700)
	args := []string{"config", "create", "--config", rcloneConfigPath, remote.Name, remote.Provider}
	if remote.Endpoint != "" {
		args = append(args, "endpoint="+remote.Endpoint)
	}
	if remote.Region != "" {
		args = append(args, "region="+remote.Region)
	}
	for k, v := range remote.Options {
		args = append(args, k+"="+v)
	}
	if secret != "" {
		switch remote.Provider {
		case "s3":
			args = append(args, "secret_access_key="+secret)
		case "b2":
			args = append(args, "key="+secret)
		default:
			args = append(args, "pass="+secret)
		}
	}
	_, stderr, code, err := runTool(ctx, "rclone", args, "")
	if err != nil || code != 0 {
		return fmt.Errorf("rclone config create: %s %v", strings.TrimSpace(stderr), err)
	}
	_ = os.Chmod(rcloneConfigPath, 0o600)
	return nil
}

func (h *LinuxHost) DeleteCloudRemote(ctx context.Context, name string) error {
	if !domain.RemoteNameRe.MatchString(name) {
		return fmt.Errorf("invalid remote name %q", name)
	}
	if findTool("rclone") == "" {
		return errors.New("rclone is not installed")
	}
	_, stderr, code, err := runTool(ctx, "rclone", []string{"config", "delete", "--config", rcloneConfigPath, name}, "")
	if err != nil || code != 0 {
		return fmt.Errorf("rclone config delete: %s %v", strings.TrimSpace(stderr), err)
	}
	return nil
}

func (h *LinuxHost) RunCloudMirror(ctx context.Context, srcPath, remoteName, destPath string, maxDelete int, dryRun bool, logOut io.Writer) (string, error) {
	if !domain.RemoteNameRe.MatchString(remoteName) {
		return "", fmt.Errorf("invalid remote %q", remoteName)
	}
	if err := domain.ValidateAbsPath(srcPath); err != nil {
		return "", err
	}
	p := findTool("rclone")
	if p == "" {
		return "", errors.New("rclone is not installed")
	}
	args := []string{"sync", "--config", rcloneConfigPath, "--stats-one-line", "--stats=10s"}
	if maxDelete > 0 {
		args = append(args, "--max-delete", strconv.Itoa(maxDelete))
	}
	if dryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, srcPath, remoteName+":"+strings.TrimPrefix(destPath, "/"))
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Stdout, cmd.Stderr = logOut, logOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("rclone sync failed: %w", err)
	}
	return fmt.Sprintf("Mirrored %s -> %s:%s", srcPath, remoteName, destPath), nil
}

// --- Phase 2: Restic Backups & Side-by-Side Restore ---

func resticJobTag(jobID string) string {
	if jobID == "" {
		return "diskyard-job:default"
	}
	return "diskyard-job:" + jobID
}

func (h *LinuxHost) RunResticBackup(ctx context.Context, jobID, repo, password string, paths []string, keepDaily, keepWeekly int, logOut io.Writer) (string, error) {
	p := findTool("restic")
	if p == "" {
		return "", errors.New("restic is not installed")
	}
	tag := resticJobTag(jobID)
	env := []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "RESTIC_REPOSITORY=" + repo, "RESTIC_PASSWORD=" + password}
	args := append([]string{"backup", "--tag", tag}, paths...)
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = logOut, logOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("restic backup failed: %w", err)
	}
	if keepDaily > 0 || keepWeekly > 0 {
		// Strictly scope retention to THIS job's tag so snapshots from other jobs or tools are never deleted.
		fargs := []string{"forget", "--prune", "--tag", tag, "--group-by", "host,tags"}
		if keepDaily > 0 {
			fargs = append(fargs, "--keep-daily", strconv.Itoa(keepDaily))
		}
		if keepWeekly > 0 {
			fargs = append(fargs, "--keep-weekly", strconv.Itoa(keepWeekly))
		}
		fcmd := exec.CommandContext(ctx, p, fargs...)
		fcmd.Env = env
		fcmd.Stdout, fcmd.Stderr = logOut, logOut
		if err := fcmd.Run(); err != nil {
			return "", fmt.Errorf("restic forget failed: %w", err)
		}
	}
	return fmt.Sprintf("Backed up %d path(s) to %s (tag %s)", len(paths), repo, tag), nil
}

func (h *LinuxHost) ListBackupSnapshots(ctx context.Context, repo, password string) ([]domain.BackupSnapshot, error) {
	p := findTool("restic")
	if p == "" {
		return []domain.BackupSnapshot{}, nil
	}
	cmd := exec.CommandContext(ctx, p, "snapshots", "--json")
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "RESTIC_REPOSITORY=" + repo, "RESTIC_PASSWORD=" + password}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("restic snapshots: %w", err)
	}
	var raw []struct {
		ShortID  string   `json:"short_id"`
		ID       string   `json:"id"`
		Time     string   `json:"time"`
		Hostname string   `json:"hostname"`
		Paths    []string `json:"paths"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}
	res := make([]domain.BackupSnapshot, 0, len(raw))
	for _, r := range raw {
		id := r.ShortID
		if id == "" {
			id = r.ID
		}
		res = append(res, domain.BackupSnapshot{ID: id, Time: r.Time, Hostname: r.Hostname, Paths: r.Paths})
	}
	return res, nil
}

func (h *LinuxHost) RestoreBackup(ctx context.Context, req domain.BackupRestoreRequest, password string, logOut io.Writer) (string, error) {
	if err := domain.ValidateAbsPath(req.TargetDir); err != nil {
		return "", err
	}
	p := findTool("restic")
	if p == "" {
		return "", errors.New("restic is not installed")
	}
	// Always restore into a new timestamped side-by-side directory, never overwriting live files.
	safeTarget := filepath.Join(req.TargetDir, "diskyard-restore-"+time.Now().UTC().Format("20060102-150405"))
	if err := os.MkdirAll(safeTarget, 0o755); err != nil {
		return "", err
	}
	args := []string{"restore", req.SnapshotID, "--target", safeTarget}
	if req.Include != "" {
		args = append(args, "--include", req.Include)
	}
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "RESTIC_REPOSITORY=" + req.Repo, "RESTIC_PASSWORD=" + password}
	cmd.Stdout, cmd.Stderr = logOut, logOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("restic restore failed: %w", err)
	}
	return "Restored snapshot " + req.SnapshotID + " into " + safeTarget, nil
}

// --- Phase 2: Snapshot Replication ---

func (h *LinuxHost) RunReplication(ctx context.Context, sharePath, target, sshHost string, logOut io.Writer) (string, error) {
	ds, err := zfsDatasetForPath(ctx, sharePath)
	if err != nil || ds == "" {
		return "", fmt.Errorf("no ZFS dataset mounted at %s", sharePath)
	}
	snapName := "repl-" + time.Now().UTC().Format("20060102-150405")
	if _, err := h.CreateSnapshot(ctx, filepath.Base(sharePath), sharePath, snapName); err != nil {
		return "", err
	}
	_, _ = fmt.Fprintf(logOut, "Created snapshot %s@%s for replication to %s\n", ds, snapName, target)
	zfsBin := findTool("zfs")
	sendCmd := exec.CommandContext(ctx, zfsBin, "send", ds+"@"+snapName)
	var recvCmd *exec.Cmd
	if sshHost != "" {
		sshBin := findTool("ssh")
		if sshBin == "" {
			return "", errors.New("ssh is not installed")
		}
		recvCmd = exec.CommandContext(ctx, sshBin, "-o", "BatchMode=yes", sshHost, "zfs", "receive", "-F", target)
	} else {
		recvCmd = exec.CommandContext(ctx, zfsBin, "receive", "-F", target)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return "", err
	}
	sendCmd.Stdout = pw
	sendCmd.Stderr = logOut
	recvCmd.Stdin = pr
	recvCmd.Stdout = logOut
	recvCmd.Stderr = logOut

	if err := recvCmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return "", err
	}
	if err := sendCmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return "", err
	}
	_ = pw.Close()
	_ = pr.Close()
	sendErr := sendCmd.Wait()
	recvErr := recvCmd.Wait()
	if sendErr != nil {
		return "", fmt.Errorf("zfs send: %w", sendErr)
	}
	if recvErr != nil {
		return "", fmt.Errorf("zfs receive: %w", recvErr)
	}
	return fmt.Sprintf("Replicated %s@%s -> %s", ds, snapName, target), nil
}

// --- Phase 3: Remote Mounts (SMB / NFS) ---

func (h *LinuxHost) MountRemote(ctx context.Context, m domain.RemoteMount, password string) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(m.Mountpoint, 0o755); err != nil {
		return err
	}
	args := []string{}
	if m.Protocol == "smb" {
		opts := []string{"vers=3.0"}
		if m.Username != "" {
			credPath := filepath.Join("/run/diskyard", "cred-"+m.ID)
			_ = os.MkdirAll("/run/diskyard", 0o750)
			_ = writeAtomic(credPath, []byte(fmt.Sprintf("username=%s\npassword=%s\n", m.Username, password)), 0o600)
			opts = append(opts, "credentials="+credPath)
		} else {
			opts = append(opts, "guest")
		}
		if m.Options != "" {
			opts = append(opts, m.Options)
		}
		args = []string{"-t", "cifs", "-o", strings.Join(opts, ","), m.Source, m.Mountpoint}
	} else {
		opts := "defaults,_netdev"
		if m.Options != "" {
			opts = m.Options
		}
		args = []string{"-t", "nfs", "-o", opts, m.Source, m.Mountpoint}
	}
	_, stderr, code, err := runTool(ctx, "mount", args, "")
	if err != nil || code != 0 {
		return fmt.Errorf("mount failed: %s %v", strings.TrimSpace(stderr), err)
	}
	return nil
}

func (h *LinuxHost) UnmountRemote(ctx context.Context, mountpoint string) error {
	if err := domain.ValidateAbsPath(mountpoint); err != nil {
		return err
	}
	_, stderr, code, err := runTool(ctx, "umount", []string{mountpoint}, "")
	if err != nil || code != 0 {
		return fmt.Errorf("umount failed: %s %v", strings.TrimSpace(stderr), err)
	}
	return nil
}

func (h *LinuxHost) IsMounted(ctx context.Context, mountpoint string) bool {
	if findTool("mountpoint") == "" {
		return false
	}
	_, _, code, err := runTool(ctx, "mountpoint", []string{"-q", mountpoint}, "")
	return err == nil && code == 0
}
