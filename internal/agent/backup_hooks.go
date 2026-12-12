package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"diskyard/internal/domain"
)

// Commands before and after a backup, and LVM snapshot sources. Both run as
// root, so the root-owned policy must allow them: diskyard-web, even
// compromised, cannot turn them on.

// DefaultPolicyPath is diskyardd's policy file (its --policy default).
const DefaultPolicyPath = "/etc/diskyard/agent.json"

type lvmSnapshotsReq struct {
	JobID   string                     `json:"jobId"`
	Sources []domain.LVMSnapshotSource `json:"sources"`
}

// stepResp carries the log back with an error, so the run's log shows what
// a failing command printed.
type stepResp struct {
	Log   string   `json:"log,omitempty"`
	Error string   `json:"error,omitempty"`
	Dirs  []string `json:"dirs,omitempty"`
}

func (s *Server) registerBackupHookRPCs(mux *http.ServeMux) {
	mux.HandleFunc("POST /rpc/backup/hooks", s.handleRunBackupHooks)
	mux.HandleFunc("POST /rpc/backup/lvm/mount", s.handleMountLVMSnapshots)
	mux.HandleFunc("POST /rpc/backup/lvm/release", s.handleReleaseLVMSnapshots)
}

// backupPolicy is the policy as it is now: read again from PolicyPath when
// set. A policy that cannot be read allows neither.
func (s *Server) backupPolicy() Policy {
	if s.PolicyPath == "" {
		return s.Policy
	}
	p, err := LoadPolicy(s.PolicyPath)
	if err != nil {
		log.Printf("warn: %v; commands before/after backups and LVM snapshots are refused", err)
		return Policy{}
	}
	return p
}

func (s *Server) policyFile() string {
	if s.PolicyPath != "" {
		return s.PolicyPath
	}
	return DefaultPolicyPath
}

func writeStep(w http.ResponseWriter, log string, dirs []string, err error) {
	out := stepResp{Log: log, Dirs: dirs}
	if err != nil {
		out.Error = err.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) handleRunBackupHooks(w http.ResponseWriter, r *http.Request) {
	var req domain.BackupHooksRequest
	if !decodeReq(w, r, &req) {
		return
	}
	if !s.backupPolicy().AllowBackupHooks {
		writeStep(w, "", nil, fmt.Errorf("commands before and after a backup are turned off on this server; root can allow them with \"allowBackupHooks\": true in %s", s.policyFile()))
		return
	}
	var buf bytes.Buffer
	err := s.Host.RunBackupHooks(r.Context(), req, &buf)
	writeStep(w, buf.String(), nil, err)
}

func (s *Server) handleMountLVMSnapshots(w http.ResponseWriter, r *http.Request) {
	var req lvmSnapshotsReq
	if !decodeReq(w, r, &req) {
		return
	}
	if req.JobID == "" {
		writeRPCErr(w, http.StatusBadRequest, errors.New("jobId required"))
		return
	}
	if !s.backupPolicy().AllowLVMSnapshots {
		writeStep(w, "", nil, fmt.Errorf("LVM snapshots for backups are turned off on this server; root can allow them with \"allowLVMSnapshots\": true in %s", s.policyFile()))
		return
	}
	var buf bytes.Buffer
	dirs, err := s.Host.MountLVMSnapshots(r.Context(), req.JobID, req.Sources, &buf)
	for _, d := range dirs {
		s.snapMounts.Store(d, true)
	}
	writeStep(w, buf.String(), dirs, err)
}

// handleReleaseLVMSnapshots needs no policy: it only ever removes what a
// backup of Diskyard's took, and must still clean up once LVM snapshots are
// turned off.
func (s *Server) handleReleaseLVMSnapshots(w http.ResponseWriter, r *http.Request) {
	var req lvmSnapshotsReq
	if !decodeReq(w, r, &req) {
		return
	}
	if req.JobID == "" {
		writeRPCErr(w, http.StatusBadRequest, errors.New("jobId required"))
		return
	}
	var buf bytes.Buffer
	err := s.Host.ReleaseLVMSnapshots(r.Context(), req.JobID, req.Sources, &buf)
	if err == nil {
		for _, src := range req.Sources {
			s.snapMounts.Delete(domain.LVMSnapshotMountDir(req.JobID, src))
		}
	}
	writeStep(w, buf.String(), nil, err)
}

// isSnapshotMount reports a folder this agent mounted a backup's LVM
// snapshot on and has not released.
func (s *Server) isSnapshotMount(p string) bool {
	_, ok := s.snapMounts.Load(filepath.Clean(p))
	return ok
}

func (c *Client) step(ctx context.Context, path string, in any, logOut io.Writer) ([]string, error) {
	var out stepResp
	if err := c.call(ctx, path, in, &out); err != nil {
		return nil, err
	}
	if logOut != nil && out.Log != "" {
		_, _ = io.WriteString(logOut, out.Log)
	}
	if out.Error != "" {
		return out.Dirs, errors.New(out.Error)
	}
	return out.Dirs, nil
}

func (c *Client) RunBackupHooks(ctx context.Context, req domain.BackupHooksRequest, logOut io.Writer) error {
	_, err := c.step(ctx, "/rpc/backup/hooks", req, logOut)
	return err
}

func (c *Client) MountLVMSnapshots(ctx context.Context, jobID string, srcs []domain.LVMSnapshotSource, logOut io.Writer) ([]string, error) {
	return c.step(ctx, "/rpc/backup/lvm/mount", lvmSnapshotsReq{JobID: jobID, Sources: srcs}, logOut)
}

func (c *Client) ReleaseLVMSnapshots(ctx context.Context, jobID string, srcs []domain.LVMSnapshotSource, logOut io.Writer) error {
	_, err := c.step(ctx, "/rpc/backup/lvm/release", lvmSnapshotsReq{JobID: jobID, Sources: srcs}, logOut)
	return err
}

// AllowBackupFeatures turns on commands before and after backups (hooks)
// and LVM snapshots (lvm) in the policy file at path, keeping everything
// else in it. It changes nothing that is already on, and reports whether it
// wrote the file. The V1 migration uses it, since V1 ran both as root.
func AllowBackupFeatures(path string, hooks, lvm bool) (bool, error) {
	doc := map[string]any{}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return false, err
	default:
		if err := json.Unmarshal(raw, &doc); err != nil {
			return false, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	changed := false
	for key, want := range map[string]bool{"allowBackupHooks": hooks, "allowLVMSnapshots": lvm} {
		if want && doc[key] != true {
			doc[key] = true
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o644); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}
