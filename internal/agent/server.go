package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"golang.org/x/sys/unix"
)

// Server exposes driver.Host strictly over a Unix domain socket, authenticating
// every connecting peer via Linux SO_PEERCRED before handling any request.
type Server struct {
	Host        driver.Host
	AllowedUIDs map[uint32]bool // e.g. {0: true, _diskyardUID: true}
}

type peerUIDKey struct{}

// Serve listens on socketPath (mode 0660) until ctx is canceled.
func (s *Server) Serve(ctx context.Context, socketPath string, groupID int) error {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(socketPath)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", socketPath, err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(socketPath)
	}()
	if groupID >= 0 {
		_ = os.Chown(socketPath, 0, groupID)
	}
	if err := os.Chmod(socketPath, 0o660); err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /rpc/status", s.handleStatus)
	mux.HandleFunc("POST /rpc/apply-shares", s.handleApplyShares)
	mux.HandleFunc("POST /rpc/setup-samba", s.handleSetupSamba)
	mux.HandleFunc("POST /rpc/users/list", s.handleListUsers)
	mux.HandleFunc("POST /rpc/users/create", s.handleCreateUser)
	mux.HandleFunc("POST /rpc/users/password", s.handleSetUserPassword)
	mux.HandleFunc("POST /rpc/users/delete", s.handleDeleteUser)
	mux.HandleFunc("POST /rpc/folders/list", s.handleListFolders)
	mux.HandleFunc("POST /rpc/folders/create", s.handleCreateFolder)
	mux.HandleFunc("POST /rpc/folders/perms/get", s.handleGetFolderPerms)
	mux.HandleFunc("POST /rpc/folders/perms/set", s.handleSetFolderPerms)
	mux.HandleFunc("POST /rpc/storage/inspect", s.handleInspectStorage)
	mux.HandleFunc("POST /rpc/storage/plan", s.handlePlanStorage)
	mux.HandleFunc("POST /rpc/storage/execute", s.handleExecuteStorage)
	mux.HandleFunc("POST /rpc/recycle/prune", s.handlePruneRecycle)
	s.registerProtectionRPCs(mux)

	srv := &http.Server{
		Handler:           s.requirePeerCred(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if uid, err := peerUID(c); err == nil {
				return context.WithValue(ctx, peerUIDKey{}, uid)
			}
			return ctx
		},
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func peerUID(c net.Conn) (uint32, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid uint32
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err != nil {
			serr = err
			return
		}
		uid = cred.Uid
	}); err != nil {
		return 0, err
	}
	return uid, serr
}

func (s *Server) requirePeerCred(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid, ok := r.Context().Value(peerUIDKey{}).(uint32)
		if !ok {
			writeRPCErr(w, http.StatusForbidden, errors.New("missing SO_PEERCRED"))
			return
		}
		if len(s.AllowedUIDs) > 0 && !s.AllowedUIDs[uid] {
			writeRPCErr(w, http.StatusForbidden, fmt.Errorf("uid %d not authorized for diskyardd", uid))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- RPC Handlers ---

type statusReq struct {
	Config domain.SystemConfig `json:"config"`
	Shares []domain.Share      `json:"shares"`
}
type userReq struct {
	Name     string `json:"name"`
	Password string `json:"password,omitempty"`
}
type folderListReq struct {
	Roots []string `json:"roots"`
	Path  string   `json:"path"`
}
type folderCreateReq struct {
	Roots []string `json:"roots"`
	Path  string   `json:"path"`
	Owner string   `json:"owner"`
	Group string   `json:"group"`
	Mode  string   `json:"mode"`
}
type folderPermsSetReq struct {
	Roots []string                     `json:"roots"`
	Req   domain.SetFolderPermsRequest `json:"req"`
}
type pruneRecycleReq struct {
	Roots         []string `json:"roots"`
	SharePath     string   `json:"sharePath"`
	OlderThanDays int      `json:"olderThanDays"`
}
type executeResp struct {
	Log string `json:"log"`
}
type pruneResp struct {
	Removed int `json:"removed"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	var req statusReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.Status(r.Context(), req.Config, req.Shares)
	writeRPCResp(w, res, err)
}

func (s *Server) handleApplyShares(w http.ResponseWriter, r *http.Request) {
	var req statusReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.ApplyShares(r.Context(), req.Config, req.Shares)
	writeRPCResp(w, res, err)
}

func (s *Server) handleSetupSamba(w http.ResponseWriter, r *http.Request) {
	var cfg domain.SystemConfig
	if !decodeReq(w, r, &cfg) {
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.SetupSambaInclude(r.Context(), cfg))
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	res, err := s.Host.ListUsers(r.Context())
	writeRPCResp(w, res, err)
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req userReq
	if !decodeReq(w, r, &req) {
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.CreateUser(r.Context(), req.Name, req.Password))
}

func (s *Server) handleSetUserPassword(w http.ResponseWriter, r *http.Request) {
	var req userReq
	if !decodeReq(w, r, &req) {
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.SetUserPassword(r.Context(), req.Name, req.Password))
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	var req userReq
	if !decodeReq(w, r, &req) {
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.DeleteUser(r.Context(), req.Name))
}

func (s *Server) handleListFolders(w http.ResponseWriter, r *http.Request) {
	var req folderListReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.ListFolders(r.Context(), req.Roots, req.Path)
	writeRPCResp(w, res, err)
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	var req folderCreateReq
	if !decodeReq(w, r, &req) {
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.CreateFolder(r.Context(), req.Roots, req.Path, req.Owner, req.Group, req.Mode))
}

func (s *Server) handleGetFolderPerms(w http.ResponseWriter, r *http.Request) {
	var req folderListReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.GetFolderPerms(r.Context(), req.Roots, req.Path)
	writeRPCResp(w, res, err)
}

func (s *Server) handleSetFolderPerms(w http.ResponseWriter, r *http.Request) {
	var req folderPermsSetReq
	if !decodeReq(w, r, &req) {
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.SetFolderPerms(r.Context(), req.Roots, req.Req))
}

func (s *Server) handleInspectStorage(w http.ResponseWriter, r *http.Request) {
	res, err := s.Host.InspectStorage(r.Context())
	writeRPCResp(w, res, err)
}

func (s *Server) handlePlanStorage(w http.ResponseWriter, r *http.Request) {
	var req domain.StorageOpRequest
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.PlanStorageOp(r.Context(), req)
	writeRPCResp(w, res, err)
}

func (s *Server) handleExecuteStorage(w http.ResponseWriter, r *http.Request) {
	var req domain.ExecutePlanRequest
	if !decodeReq(w, r, &req) {
		return
	}
	var buf bytes.Buffer
	err := s.Host.ExecuteStoragePlan(r.Context(), req, &buf)
	writeRPCResp(w, executeResp{Log: buf.String()}, err)
}

func (s *Server) handlePruneRecycle(w http.ResponseWriter, r *http.Request) {
	var req pruneRecycleReq
	if !decodeReq(w, r, &req) {
		return
	}
	n, err := s.Host.PruneRecycleBin(r.Context(), req.Roots, req.SharePath, req.OlderThanDays)
	writeRPCResp(w, pruneResp{Removed: n}, err)
}

func decodeReq(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(dst); err != nil {
		writeRPCErr(w, http.StatusBadRequest, err)
		return false
	}
	return true
}

func writeRPCResp(w http.ResponseWriter, v any, err error) {
	if err != nil {
		writeRPCErr(w, http.StatusBadRequest, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeRPCErr(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}
