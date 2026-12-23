package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// Register Phase 2 & 3 protection/mount RPCs on the privileged Unix-socket server.
func (s *Server) registerProtectionRPCs(mux *http.ServeMux) {
	mux.HandleFunc("POST /rpc/snapshots/list", s.handleListSnapshots)
	mux.HandleFunc("POST /rpc/snapshots/create", s.handleCreateSnapshot)
	mux.HandleFunc("POST /rpc/snapshots/delete", s.handleDeleteSnapshot)
	mux.HandleFunc("POST /rpc/cloud/remotes/list", s.handleListCloudRemotes)
	mux.HandleFunc("POST /rpc/cloud/remotes/save", s.handleSaveCloudRemote)
	mux.HandleFunc("POST /rpc/cloud/remotes/delete", s.handleDeleteCloudRemote)
	mux.HandleFunc("POST /rpc/cloud/remotes/test", s.handleTestCloudRemote)
	mux.HandleFunc("POST /rpc/cloud/remotes/importable", s.handleListImportableRemotes)
	mux.HandleFunc("POST /rpc/cloud/remotes/import", s.handleImportCloudRemotes)
	mux.HandleFunc("POST /rpc/cloud/mirror", s.handleRunCloudMirror)
	mux.HandleFunc("POST /rpc/source/inspect", s.handleInspectSource)
	mux.HandleFunc("POST /rpc/backup/run", s.handleRunBackup)
	mux.HandleFunc("POST /rpc/backup/engines", s.handleBackupEngines)
	mux.HandleFunc("POST /rpc/backup/snapshots", s.handleListBackupSnapshots)
	mux.HandleFunc("POST /rpc/backup/measure", s.handleMeasureRepository)
	mux.HandleFunc("POST /rpc/backup/restore", s.handleRestoreBackup)
	mux.HandleFunc("POST /rpc/backup/verify", s.handleVerifyBackup)
	mux.HandleFunc("POST /rpc/backup/watch", s.handleWatchExternalBackup)
	mux.HandleFunc("POST /rpc/replication/run", s.handleRunReplication)
	mux.HandleFunc("POST /rpc/remotes/mount", s.handleMountRemote)
	mux.HandleFunc("POST /rpc/remotes/unmount", s.handleUnmountRemote)
	mux.HandleFunc("POST /rpc/remotes/ismounted", s.handleIsMounted)
	mux.HandleFunc("POST /rpc/clients/list", s.handleListClients)
	mux.HandleFunc("POST /rpc/clients/disconnect", s.handleDisconnectClients)
	mux.HandleFunc("POST /rpc/shares/import/inspect", s.handleInspectImport)
	mux.HandleFunc("POST /rpc/backup/files", s.handleListBackupFiles)
	s.registerStorageRecoveryRPCs(mux)
	s.registerBackupHookRPCs(mux)
}

type snapReq struct {
	ShareName string `json:"shareName"`
	SharePath string `json:"sharePath"`
	SnapName  string `json:"snapName,omitempty"`
}
type saveRemoteReq struct {
	Remote  domain.CloudRemote `json:"remote"`
	Secrets map[string]string  `json:"secrets,omitempty"`
}
type namesReq struct {
	Names []string `json:"names"`
}
type nameOnlyReq struct {
	Name string `json:"name"`
}
type backupRepoReq struct {
	Repo   string                 `json:"repo"`
	Creds  domain.RepoCredentials `json:"creds"`
	Engine string                 `json:"engine,omitempty"`
}
type backupRestoreReq struct {
	Req   domain.BackupRestoreRequest `json:"req"`
	Creds domain.RepoCredentials      `json:"creds"`
}
type replRunReq struct {
	JobID      string `json:"jobId"`
	SharePath  string `json:"sharePath"`
	Target     string `json:"target"`
	SSHHost    string `json:"sshHost,omitempty"`
	KeepOnCopy int    `json:"keepOnCopy,omitempty"`
}
type mountReq struct {
	Mount    domain.RemoteMount `json:"mount"`
	Password string             `json:"password,omitempty"`
}
type pathOnlyReq struct {
	Path string `json:"path"`
}
type runSummaryResp struct {
	Summary string `json:"summary"`
}

func (s *Server) handleListSnapshots(w http.ResponseWriter, r *http.Request) {
	var req snapReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkPathInsidePolicy(req.SharePath); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	res, err := s.Host.ListSnapshots(r.Context(), req.ShareName, req.SharePath)
	writeRPCResp(w, res, err)
}

func (s *Server) handleCreateSnapshot(w http.ResponseWriter, r *http.Request) {
	var req snapReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkPathInsidePolicy(req.SharePath); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	res, err := s.Host.CreateSnapshot(r.Context(), req.ShareName, req.SharePath, req.SnapName)
	writeRPCResp(w, res, err)
}

func (s *Server) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	var req snapReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkPathInsidePolicy(req.SharePath); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.DeleteSnapshot(r.Context(), req.ShareName, req.SharePath, req.SnapName))
}

func (s *Server) handleListCloudRemotes(w http.ResponseWriter, r *http.Request) {
	res, err := s.Host.ListCloudRemotes(r.Context())
	writeRPCResp(w, res, err)
}

func (s *Server) handleSaveCloudRemote(w http.ResponseWriter, r *http.Request) {
	var req saveRemoteReq
	if !decodeReq(w, r, &req) {
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.SaveCloudRemote(r.Context(), req.Remote, req.Secrets))
}

func (s *Server) handleTestCloudRemote(w http.ResponseWriter, r *http.Request) {
	var req nameOnlyReq
	if !decodeReq(w, r, &req) {
		return
	}
	sum, err := s.Host.TestCloudRemote(r.Context(), req.Name)
	writeRPCResp(w, runSummaryResp{Summary: sum}, err)
}

func (s *Server) handleListImportableRemotes(w http.ResponseWriter, r *http.Request) {
	res, err := s.Host.ListImportableRemotes(r.Context())
	writeRPCResp(w, res, err)
}

func (s *Server) handleImportCloudRemotes(w http.ResponseWriter, r *http.Request) {
	var req namesReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.ImportCloudRemotes(r.Context(), req.Names)
	writeRPCResp(w, namesReq{Names: res}, err)
}

func (s *Server) handleDeleteCloudRemote(w http.ResponseWriter, r *http.Request) {
	var req nameOnlyReq
	if !decodeReq(w, r, &req) {
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.DeleteCloudRemote(r.Context(), req.Name))
}

func (s *Server) handleRunCloudMirror(w http.ResponseWriter, r *http.Request) {
	var req domain.CloudMirrorRequest
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkPathInsidePolicy(req.SrcPath); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	// Match the driver's removal of one leading slash. A second slash can
	// still distinguish an absolute path on the remote from a relative one.
	dest := path.Clean(strings.TrimPrefix(req.DestPath, "/"))
	s.streamRun(w, r, "rclone "+req.RemoteName+":"+dest, func(logOut io.Writer) (any, error) {
		sum, err := s.Host.RunCloudMirror(r.Context(), req, logOut)
		return runSummaryResp{Summary: sum}, err
	})
}

func (s *Server) handleInspectSource(w http.ResponseWriter, r *http.Request) {
	var req pathOnlyReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkBackupSource(req.Path); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	res, err := s.Host.InspectSource(r.Context(), req.Path)
	writeRPCResp(w, res, err)
}

func (s *Server) handleRunBackup(w http.ResponseWriter, r *http.Request) {
	var req domain.BackupRequest
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkBackupRepoPolicy("restic", req.Repo); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	for _, p := range req.Paths {
		if s.isSnapshotMount(p) {
			continue
		}
		if err := s.checkBackupSource(p); err != nil {
			writeRPCErr(w, http.StatusForbidden, err)
			return
		}
	}
	s.streamRun(w, r, repositoryDest(req.Repo), func(logOut io.Writer) (any, error) {
		return s.Host.RunBackup(r.Context(), req, logOut)
	})
}

// repositoryDest names a restic repository for streamRun: backups, with
// either program, and checks of one repository wait for each other, however
// each job writes its address.
func repositoryDest(repo string) string {
	return "restic repository " + driver.RepositoryKey(repo)
}

func (s *Server) handleBackupEngines(w http.ResponseWriter, r *http.Request) {
	res, err := s.Host.BackupEngines(r.Context())
	writeRPCResp(w, res, err)
}

func (s *Server) handleListBackupSnapshots(w http.ResponseWriter, r *http.Request) {
	var req backupRepoReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkBackupRepoPolicy("restic", req.Repo); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	res, err := s.Host.ListBackupSnapshots(r.Context(), req.Repo, req.Creds, req.Engine)
	writeRPCResp(w, res, err)
}

// handleMeasureRepository only reads, with the credentials it is sent, so it
// does not wait for a backup of the same repository.
func (s *Server) handleMeasureRepository(w http.ResponseWriter, r *http.Request) {
	var req backupRepoReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkBackupRepoPolicy("restic", req.Repo); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	res, err := s.Host.MeasureRepository(r.Context(), req.Repo, req.Creds, req.Engine)
	writeRPCResp(w, res, err)
}

func (s *Server) handleRestoreBackup(w http.ResponseWriter, r *http.Request) {
	var req backupRestoreReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkBackupRepoPolicy("restic", req.Req.Repo); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	dest, err := s.resolvePolicyPath(req.Req.TargetDir)
	if err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	s.streamRun(w, r, "restore folder "+dest, func(logOut io.Writer) (any, error) {
		sum, err := s.Host.RestoreBackup(r.Context(), req.Req, req.Creds, logOut)
		return runSummaryResp{Summary: sum}, err
	})
}

func (s *Server) handleRunReplication(w http.ResponseWriter, r *http.Request) {
	var req replRunReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkPathInsidePolicy(req.SharePath); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	dest := req.Target
	if req.SSHHost == "" {
		var err error
		dest, err = s.localReplicaTarget(r.Context(), req.Target)
		if err != nil {
			writeRPCErr(w, http.StatusForbidden, err)
			return
		}
	}
	s.streamRun(w, r, "replica "+req.SSHHost+":"+dest, func(logOut io.Writer) (any, error) {
		sum, err := s.Host.RunReplication(r.Context(), req.JobID, req.SharePath, req.Target, req.SSHHost, req.KeepOnCopy, logOut)
		return runSummaryResp{Summary: sum}, err
	})
}

func (s *Server) handleMountRemote(w http.ResponseWriter, r *http.Request) {
	var req mountReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkMountInsidePolicy(req.Mount.Mountpoint); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.MountRemote(r.Context(), req.Mount, req.Password))
}

func (s *Server) handleUnmountRemote(w http.ResponseWriter, r *http.Request) {
	var req pathOnlyReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkMountInsidePolicy(req.Path); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.UnmountRemote(r.Context(), req.Path))
}

func (s *Server) handleIsMounted(w http.ResponseWriter, r *http.Request) {
	var req pathOnlyReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkMountInsidePolicy(req.Path); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	writeRPCResp(w, map[string]bool{"mounted": s.Host.IsMounted(r.Context(), req.Path)}, nil)
}

func (s *Server) handleListClients(w http.ResponseWriter, r *http.Request) {
	res, err := s.Host.ListClients(r.Context())
	writeRPCResp(w, res, err)
}

func (s *Server) handleDisconnectClients(w http.ResponseWriter, r *http.Request) {
	var req nameOnlyReq
	if !decodeReq(w, r, &req) {
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.DisconnectShareClients(r.Context(), req.Name))
}

func (s *Server) handleInspectImport(w http.ResponseWriter, r *http.Request) {
	var req statusReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.InspectImportableShares(r.Context(), s.enforceConfig(req.Config), req.Shares)
	writeRPCResp(w, res, err)
}

// --- Client methods implementing driver.Host ---

func (c *Client) ListSnapshots(ctx context.Context, shareName, sharePath string) ([]domain.Snapshot, error) {
	var out []domain.Snapshot
	return out, c.call(ctx, "/rpc/snapshots/list", snapReq{ShareName: shareName, SharePath: sharePath}, &out)
}

func (c *Client) CreateSnapshot(ctx context.Context, shareName, sharePath, snapName string) (domain.Snapshot, error) {
	var out domain.Snapshot
	return out, c.call(ctx, "/rpc/snapshots/create", snapReq{ShareName: shareName, SharePath: sharePath, SnapName: snapName}, &out)
}

func (c *Client) DeleteSnapshot(ctx context.Context, shareName, sharePath, snapName string) error {
	return c.call(ctx, "/rpc/snapshots/delete", snapReq{ShareName: shareName, SharePath: sharePath, SnapName: snapName}, nil)
}

func (c *Client) ListCloudRemotes(ctx context.Context) ([]domain.CloudRemote, error) {
	var out []domain.CloudRemote
	return out, c.call(ctx, "/rpc/cloud/remotes/list", nil, &out)
}

func (c *Client) SaveCloudRemote(ctx context.Context, remote domain.CloudRemote, secrets map[string]string) error {
	return c.call(ctx, "/rpc/cloud/remotes/save", saveRemoteReq{Remote: remote, Secrets: secrets}, nil)
}

func (c *Client) TestCloudRemote(ctx context.Context, name string) (string, error) {
	var out runSummaryResp
	if err := c.call(ctx, "/rpc/cloud/remotes/test", nameOnlyReq{Name: name}, &out); err != nil {
		return "", err
	}
	return out.Summary, nil
}

func (c *Client) ListImportableRemotes(ctx context.Context) ([]domain.CloudRemote, error) {
	var out []domain.CloudRemote
	return out, c.call(ctx, "/rpc/cloud/remotes/importable", nil, &out)
}

func (c *Client) ImportCloudRemotes(ctx context.Context, names []string) ([]string, error) {
	var out namesReq
	if err := c.call(ctx, "/rpc/cloud/remotes/import", namesReq{Names: names}, &out); err != nil {
		return nil, err
	}
	return out.Names, nil
}

func (c *Client) DeleteCloudRemote(ctx context.Context, name string) error {
	return c.call(ctx, "/rpc/cloud/remotes/delete", nameOnlyReq{Name: name}, nil)
}

func (c *Client) InspectSource(ctx context.Context, path string) (domain.SourceState, error) {
	var out domain.SourceState
	return out, c.call(ctx, "/rpc/source/inspect", pathOnlyReq{Path: path}, &out)
}

func (c *Client) RunCloudMirror(ctx context.Context, req domain.CloudMirrorRequest, logOut io.Writer) (string, error) {
	var out runSummaryResp
	if err := c.callStream(ctx, "/rpc/cloud/mirror", req, &out, logOut); err != nil {
		return "", err
	}
	return out.Summary, nil
}

func (c *Client) RunBackup(ctx context.Context, req domain.BackupRequest, logOut io.Writer) (domain.BackupResult, error) {
	var out domain.BackupResult
	if err := c.callStream(ctx, "/rpc/backup/run", req, &out, logOut); err != nil {
		return domain.BackupResult{}, err
	}
	if want := domain.BackupEngineName(req.Engine); want != domain.BackupEngineRestic && out.Engine != want {
		// An agent from before the choice takes every backup for restic's.
		return domain.BackupResult{}, fmt.Errorf("diskyardd is older than this version and made the backup with restic, not %s; restart it", want)
	}
	if out.Engine == "" {
		// An agent from before the choice ran restic and does not say
		// whether it pruned: it did whenever it forgot and was let.
		out.Engine = domain.BackupEngineRestic
		out.Pruned = !req.SkipPrune && (req.KeepDaily > 0 || req.KeepWeekly > 0 || req.KeepMonthly > 0)
	}
	return out, nil
}

func (c *Client) BackupEngines(ctx context.Context) ([]string, error) {
	var out []string
	return out, c.call(ctx, "/rpc/backup/engines", struct{}{}, &out)
}

func (c *Client) ListBackupSnapshots(ctx context.Context, repo string, creds domain.RepoCredentials, engine string) ([]domain.BackupSnapshot, error) {
	var out []domain.BackupSnapshot
	return out, c.call(ctx, "/rpc/backup/snapshots", backupRepoReq{Repo: repo, Creds: creds, Engine: engine}, &out)
}

func (c *Client) MeasureRepository(ctx context.Context, repo string, creds domain.RepoCredentials, engine string) (domain.RepoSize, error) {
	var out domain.RepoSize
	return out, c.call(ctx, "/rpc/backup/measure", backupRepoReq{Repo: repo, Creds: creds, Engine: engine}, &out)
}

// OwnFilesystemUsed asks the kernel here: it takes no privilege.
func (c *Client) OwnFilesystemUsed(path string) int64 { return driver.OwnFilesystemUsed(path) }

func (c *Client) RestoreBackup(ctx context.Context, req domain.BackupRestoreRequest, creds domain.RepoCredentials, logOut io.Writer) (string, error) {
	var out runSummaryResp
	if err := c.callStream(ctx, "/rpc/backup/restore", backupRestoreReq{Req: req, Creds: creds}, &out, logOut); err != nil {
		return "", err
	}
	return out.Summary, nil
}

func (c *Client) RunReplication(ctx context.Context, jobID, sharePath, target, sshHost string, keepOnCopy int, logOut io.Writer) (string, error) {
	var out runSummaryResp
	if err := c.callStream(ctx, "/rpc/replication/run", replRunReq{JobID: jobID, SharePath: sharePath, Target: target, SSHHost: sshHost, KeepOnCopy: keepOnCopy}, &out, logOut); err != nil {
		return "", err
	}
	return out.Summary, nil
}

func (c *Client) MountRemote(ctx context.Context, m domain.RemoteMount, password string) error {
	return c.call(ctx, "/rpc/remotes/mount", mountReq{Mount: m, Password: password}, nil)
}

func (c *Client) UnmountRemote(ctx context.Context, mountpoint string) error {
	return c.call(ctx, "/rpc/remotes/unmount", pathOnlyReq{Path: mountpoint}, nil)
}

func (c *Client) IsMounted(ctx context.Context, mountpoint string) bool {
	var out struct {
		Mounted bool `json:"mounted"`
	}
	if err := c.call(ctx, "/rpc/remotes/ismounted", pathOnlyReq{Path: mountpoint}, &out); err != nil {
		return false
	}
	return out.Mounted
}

func (c *Client) ListClients(ctx context.Context) ([]domain.ConnectedClient, error) {
	var out []domain.ConnectedClient
	return out, c.call(ctx, "/rpc/clients/list", nil, &out)
}

func (c *Client) DisconnectShareClients(ctx context.Context, shareName string) error {
	return c.call(ctx, "/rpc/clients/disconnect", nameOnlyReq{Name: shareName}, nil)
}

func (c *Client) InspectImportableShares(ctx context.Context, cfg domain.SystemConfig, existing []domain.Share) ([]domain.ImportableShare, error) {
	var out []domain.ImportableShare
	return out, c.call(ctx, "/rpc/shares/import/inspect", statusReq{Config: cfg, Shares: existing}, &out)
}
