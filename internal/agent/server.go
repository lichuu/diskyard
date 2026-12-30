package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/lockfile"

	"golang.org/x/sys/unix"
)

// Policy is the root-owned host policy enforced by diskyardd independently of
// diskyard-web. Even if the unprivileged web process is compromised, it cannot
// widen ShareRoots or redirect Samba/NFS generated file paths.
type Policy struct {
	ShareRoots   []string `json:"shareRoots"`
	SambaMain    string   `json:"sambaMain"`
	SambaInclude string   `json:"sambaInclude"`
	NFSExports   string   `json:"nfsExports"`
	// Source is the file the policy was read from, or would be: errors
	// name it as the file to change.
	Source string `json:"-"`
	// AllowBackupHooks lets backup jobs run commands before and after a
	// backup, as root. Off unless root turns it on here: whoever could
	// change a job could otherwise run anything as root.
	AllowBackupHooks bool `json:"allowBackupHooks,omitempty"`
	// AllowLVMSnapshots lets backup jobs snapshot any LVM volume and back
	// it up, which reaches files outside shareRoots. Off unless root turns
	// it on here.
	AllowLVMSnapshots bool `json:"allowLVMSnapshots,omitempty"`
	// BackupRoots are folders outside shareRoots that backup jobs may read,
	// such as /etc. Nothing is ever written or restored there.
	BackupRoots []string `json:"backupRoots,omitempty"`
	// DeclarativeUsers says the machine's configuration makes the accounts
	// (NixOS with users.mutableUsers = false), so none is created or
	// deleted for share users.
	DeclarativeUsers bool `json:"declarativeUsers,omitempty"`
}

// policyKeys are the keys agent.json may hold, in the order of Policy.
func policyKeys() []string {
	t := reflect.TypeFor[Policy]()
	var keys []string
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			keys = append(keys, name)
		}
	}
	return keys
}

// DefaultPolicyPath is where the packaged diskyardd.service reads its policy.
const DefaultPolicyPath = "/etc/diskyard/agent.json"

func DefaultPolicy() Policy {
	d := domain.DefaultConfig()
	return Policy{
		ShareRoots:   d.ShareRoots,
		SambaMain:    d.SambaMain,
		SambaInclude: d.SambaInclude,
		NFSExports:   d.NFSExports,
	}
}

// LoadPolicy loads root-owned agent policy from path; returns DefaultPolicy if
// the file does not exist yet. It refuses a file that someone other than its
// reader's own user (root, for diskyardd) owns or that group or others may
// write, since whoever can write it decides where root may create shares.
// Unknown keys are refused too, so a misspelt key such as V1's
// "share_roots" is not silently ignored. Rejects non-absolute paths.
func LoadPolicy(path string) (Policy, error) {
	p := DefaultPolicy()
	p.Source = path
	if path == "" {
		return p, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, fmt.Errorf("read agent policy %s: %w", path, err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil {
		if err := checkPolicyOwner(fi, path, os.Geteuid()); err != nil {
			return p, err
		}
		if fi.Mode().Perm()&0o022 != 0 {
			return p, fmt.Errorf("agent policy %s must not be writable by group or others (mode %04o): chmod 644 %s", path, fi.Mode().Perm(), path)
		}
	}
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("parse agent policy %s (keys: %s): %w", path, strings.Join(policyKeys(), ", "), err)
	}
	if len(p.ShareRoots) == 0 {
		p.ShareRoots = DefaultPolicy().ShareRoots
	}
	for _, r := range p.ShareRoots {
		if err := domain.ValidateAbsPath(r); err != nil || r == "/" {
			return p, fmt.Errorf("invalid agent policy shareRoot %q", r)
		}
	}
	for label, f := range map[string]string{"sambaMain": p.SambaMain, "sambaInclude": p.SambaInclude, "nfsExports": p.NFSExports} {
		if err := domain.ValidateAbsPath(f); err != nil {
			return p, fmt.Errorf("invalid agent policy %s %q: %w", label, f, err)
		}
	}
	return p, nil
}

// checkPolicyOwner wants the policy to belong to root or to its reader, uid.
func checkPolicyOwner(fi os.FileInfo, path string, uid int) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("agent policy %s: its owner cannot be read", path)
	}
	if st.Uid != 0 && int(st.Uid) != uid {
		return fmt.Errorf("agent policy %s must be owned by root (it is owned by uid %d): chown root:root %s", path, st.Uid, path)
	}
	return nil
}

// Server exposes driver.Host strictly over a Unix domain socket, authenticating
// every connecting peer via Linux SO_PEERCRED before handling any request.
type Server struct {
	Host        driver.Host
	AllowedUIDs map[uint32]bool // e.g. {0: true, _diskyardUID: true}
	Policy      Policy          // Root-owned policy; overrides caller-supplied paths/roots.
	// PolicyPath, when set, is read again for each backup that runs
	// commands or snapshots LVM volumes, so turning those on or off in it
	// needs no restart.
	PolicyPath string
	// snapMounts are the LVM snapshot mount folders this agent mounted and
	// has not released: a backup may read them although they are outside
	// shareRoots.
	snapMounts sync.Map

	dests destLocks
}

func (s *Server) activePolicy() Policy {
	p := s.Policy
	def := DefaultPolicy()
	if len(p.ShareRoots) == 0 {
		p.ShareRoots = def.ShareRoots
	}
	if p.SambaMain == "" {
		p.SambaMain = def.SambaMain
	}
	if p.SambaInclude == "" {
		p.SambaInclude = def.SambaInclude
	}
	if p.NFSExports == "" {
		p.NFSExports = def.NFSExports
	}
	return p
}

// enforceConfig replaces caller-supplied file paths and share roots with the
// root agent's own Policy so a compromised web process cannot redirect writes.
func (s *Server) enforceConfig(in domain.SystemConfig) domain.SystemConfig {
	p := s.activePolicy()
	in.ShareRoots = append([]string(nil), p.ShareRoots...)
	in.SambaMain = p.SambaMain
	in.SambaInclude = p.SambaInclude
	in.NFSExports = p.NFSExports
	return in
}

// enforceRoots restricts any caller-supplied roots list strictly to the agent's
// own root-owned ShareRoots policy.
func (s *Server) enforceRoots(_ []string) []string {
	p := s.activePolicy()
	return append([]string(nil), p.ShareRoots...)
}

// checkPathInsidePolicy wants path, with every link in it followed, to be a
// share root or inside one: people can make links in the shares they write to.
func (s *Server) checkPathInsidePolicy(path string) error {
	_, err := s.resolvePolicyPath(path)
	return err
}

// resolvePolicyPath returns the folder checked against the policy so jobs
// can lock one destination even when a parent is reached through a link.
func (s *Server) resolvePolicyPath(path string) (string, error) {
	if err := domain.ValidateAbsPath(path); err != nil {
		return "", err
	}
	real, err := driver.RealPath(path)
	if err != nil {
		return "", err
	}
	if insideRoots(s.activePolicy().ShareRoots, real) {
		return real, nil
	}
	return "", s.outsideRoots("path", path)
}

// insideRoots reports whether path, its links already followed, is one of
// roots or inside one.
func insideRoots(roots []string, path string) bool {
	for _, r := range roots {
		rc := filepath.Clean(r)
		if resolved, err := filepath.EvalSymlinks(rc); err == nil {
			rc = resolved
		}
		if path == rc || strings.HasPrefix(path, strings.TrimSuffix(rc, "/")+"/") {
			return true
		}
	}
	return false
}

// checkBackupSource wants a folder a backup reads to be inside the share
// roots or backupRoots.
func (s *Server) checkBackupSource(path string) error {
	err := s.checkPathInsidePolicy(path)
	if err == nil || domain.ValidateAbsPath(path) != nil {
		return err
	}
	if real, rerr := driver.RealPath(path); rerr == nil && insideRoots(s.backupPolicy().BackupRoots, real) {
		return nil
	}
	return fmt.Errorf("%w; root can let backups read it with \"backupRoots\" there", err)
}

// checkMountInsidePolicy also refuses a link inside the roots: mount and
// umount would act on the folder it leads to, which has a name of its own.
func (s *Server) checkMountInsidePolicy(mountpoint string) error {
	if err := domain.ValidateAbsPath(mountpoint); err != nil {
		return err
	}
	// What something is mounted on is no link, and looking at a share whose
	// server went away has no end.
	if folder := driver.MountedFolder(mountpoint); folder != "" {
		return s.checkRealBelowRoots("mountpoint", mountpoint, folder)
	}
	if err := s.checkBelowRoots("mountpoint", mountpoint); err != nil {
		return err
	}
	if fi, err := os.Lstat(filepath.Clean(mountpoint)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("mountpoint %s is a link, not a folder", mountpoint)
	}
	return nil
}

// localReplicaTarget checks and names the destination for the run lock.
// A Btrfs target is a folder. A ZFS target is a dataset, which is mounted
// where its parent's mountpoint says unless it has its own.
func (s *Server) localReplicaTarget(ctx context.Context, target string) (string, error) {
	if strings.HasPrefix(target, "/") {
		return s.resolvePolicyPath(target)
	}
	return target, s.checkReplicaDataset(ctx, target)
}

func (s *Server) checkReplicaDataset(ctx context.Context, target string) error {
	if err := driver.ValidateZFSDataset(target); err != nil {
		return err
	}
	host, ok := s.Host.(interface {
		DatasetMountpoint(ctx context.Context, ds string) (string, error)
	})
	if !ok {
		return nil
	}
	for ds := target; ; {
		mp, err := host.DatasetMountpoint(ctx, ds)
		if err != nil {
			return err
		}
		switch {
		case strings.HasPrefix(mp, "/"):
			return s.checkStorageDir("the copy's dataset "+ds+" at", mp)
		case mp != "":
			return nil // none or legacy: nothing is mounted
		}
		i := strings.LastIndex(ds, "/")
		if i < 0 {
			return fmt.Errorf("there is no ZFS pool %s", ds)
		}
		ds = ds[:i]
	}
}

// checkStorageDir wants the folder a disk or pool is mounted at, or a pool is
// built from, to be a share root or inside one. A share root may itself be a
// mount point: on a machine that does other work too, the roots are then
// exactly the NAS mount folders (/mnt/disk1, /mnt/user) and nothing beside
// them.
func (s *Server) checkStorageDir(what, p string) error {
	if s.checkPathInsidePolicy(p) != nil {
		if err := domain.ValidateAbsPath(p); err != nil {
			return err
		}
		return s.outsideRoots(what, p)
	}
	return nil
}

// checkBelowRoots wants path strictly inside one of the share roots.
func (s *Server) checkBelowRoots(what, p string) error {
	if err := domain.ValidateAbsPath(p); err != nil {
		return err
	}
	clean, err := driver.RealPath(p)
	if err != nil {
		return err
	}
	return s.checkRealBelowRoots(what, p, clean)
}

// checkRealBelowRoots is checkBelowRoots for p, which is clean without links.
func (s *Server) checkRealBelowRoots(what, p, clean string) error {
	for _, r := range s.activePolicy().ShareRoots {
		rc := filepath.Clean(r)
		if resolved, err := filepath.EvalSymlinks(rc); err == nil {
			rc = resolved
		}
		if clean != rc && strings.HasPrefix(clean, rc+"/") {
			return nil
		}
	}
	return s.outsideRoots(what, p)
}

// outsideRoots is the error for a path outside the share roots. Those come
// from the agent's own policy file, not from the web console's settings,
// so it names that file as the one to change.
func (s *Server) outsideRoots(what, path string) error {
	p := s.activePolicy()
	file := p.Source
	if file == "" {
		file = DefaultPolicyPath
	}
	return fmt.Errorf("%s %s is outside the folders shares and pools may use (%s). To allow it, add its parent folder to \"shareRoots\" in %s and restart diskyardd",
		what, path, strings.Join(p.ShareRoots, ", "), file)
}

type peerUIDKey struct{}

// Serve listens on socketPath (mode 0660) until ctx is canceled.
func (s *Server) Serve(ctx context.Context, socketPath string, groupID int) error {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return err
	}
	// The agent keeps root's own group: with any other group, FUSE mounts made
	// without allow_other (mergerfs) refuse it. So it opens its directory to the
	// web service's group itself instead of systemd doing it through Group=.
	if groupID >= 0 {
		if err := os.Chown(filepath.Dir(socketPath), 0, groupID); err != nil {
			return err
		}
	}
	// Before the socket is replaced: a second agent would take it from the
	// first one, whose operations it knows nothing about.
	unlock, err := lockfile.Acquire(socketPath+".lock", "diskyardd")
	if err != nil {
		return err
	}
	defer unlock()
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
	// The socket takes connections from here on. The unit is Type=notify, so
	// units ordered after it (diskyard-web) start only once this is sent.
	notifySystemdReady()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /rpc/status", s.handleStatus)
	mux.HandleFunc("POST /rpc/apply-shares", s.handleApplyShares)
	mux.HandleFunc("POST /rpc/setup-samba", s.handleSetupSamba)
	mux.HandleFunc("POST /rpc/users/list", s.handleListUsers)
	mux.HandleFunc("POST /rpc/users/create", s.handleCreateUser)
	mux.HandleFunc("POST /rpc/users/password", s.handleSetUserPassword)
	mux.HandleFunc("POST /rpc/users/delete", s.handleDeleteUser)
	mux.HandleFunc("POST /rpc/users/import-hash", s.handleImportUserHash)
	mux.HandleFunc("POST /rpc/users/unraid-owner", s.handleCreateUnraidOwner)
	mux.HandleFunc("POST /rpc/shares/unraid/inspect", s.handleInspectUnraid)
	mux.HandleFunc("POST /rpc/folders/list", s.handleListFolders)
	mux.HandleFunc("POST /rpc/folders/create", s.handleCreateFolder)
	mux.HandleFunc("POST /rpc/folders/perms/get", s.handleGetFolderPerms)
	mux.HandleFunc("POST /rpc/folders/perms/set", s.handleSetFolderPerms)
	mux.HandleFunc("POST /rpc/folders/share-folder", s.handleInspectShareFolder)
	mux.HandleFunc("POST /rpc/placement/watch", s.handleWatchPlacement)
	mux.HandleFunc("POST /rpc/storage/inspect", s.handleInspectStorage)
	mux.HandleFunc("POST /rpc/storage/plan", s.handlePlanStorage)
	mux.HandleFunc("POST /rpc/storage/execute", s.handleExecuteStorage)
	s.registerStorageOpRPCs(mux)
	s.registerPlacementRPCs(mux)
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

// notifySystemdReady sends READY=1 to the socket systemd names in
// NOTIFY_SOCKET. Without systemd there is no such socket and nothing happens.
func notifySystemdReady() {
	name := os.Getenv("NOTIFY_SOCKET")
	if name == "" {
		return
	}
	conn, err := net.Dial("unixgram", name)
	if err != nil {
		log.Printf("warn: could not tell systemd the agent is ready: %v", err)
		return
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("READY=1")); err != nil {
		log.Printf("warn: could not tell systemd the agent is ready: %v", err)
	}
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
type userHashReq struct {
	File string `json:"file"`
	Name string `json:"name"`
	UID  int    `json:"uid"`
}
type userHashResp struct {
	Found bool `json:"found"`
}
type unraidInspectReq struct {
	Dir  string `json:"dir"`
	Root string `json:"root,omitempty"`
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
type pruneResp struct {
	Removed int `json:"removed"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	var req statusReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.Status(r.Context(), s.enforceConfig(req.Config), req.Shares)
	writeRPCResp(w, res, err)
}

func (s *Server) handleApplyShares(w http.ResponseWriter, r *http.Request) {
	var req statusReq
	if !decodeReq(w, r, &req) {
		return
	}
	for _, sh := range req.Shares {
		if err := s.checkBelowRoots("the folder", sh.Path); err != nil {
			writeRPCResp(w, nil, fmt.Errorf("share %q: %w", sh.Name, err))
			return
		}
	}
	res, err := s.Host.ApplyShares(r.Context(), s.enforceConfig(req.Config), req.Shares)
	writeRPCResp(w, res, err)
}

func (s *Server) handleSetupSamba(w http.ResponseWriter, r *http.Request) {
	var cfg domain.SystemConfig
	if !decodeReq(w, r, &cfg) {
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.SetupSambaInclude(r.Context(), s.enforceConfig(cfg)))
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

func (s *Server) handleImportUserHash(w http.ResponseWriter, r *http.Request) {
	var req userHashReq
	if !decodeReq(w, r, &req) {
		return
	}
	found, err := s.Host.ImportUserHash(r.Context(), req.File, req.Name, req.UID)
	writeRPCResp(w, userHashResp{Found: found}, err)
}

// handleCreateUnraidOwner takes no request body: the account's ID, name and
// group are fixed by the host, never chosen by the web server.
func (s *Server) handleCreateUnraidOwner(w http.ResponseWriter, r *http.Request) {
	own, err := s.Host.CreateUnraidOwner(r.Context())
	writeRPCResp(w, own, err)
}

func (s *Server) handleInspectUnraid(w http.ResponseWriter, r *http.Request) {
	var req unraidInspectReq
	if !decodeReq(w, r, &req) {
		return
	}
	imp, err := s.Host.InspectUnraidShares(r.Context(), req.Dir, req.Root)
	writeRPCResp(w, imp, err)
}

func (s *Server) handleListFolders(w http.ResponseWriter, r *http.Request) {
	var req folderListReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.ListFolders(r.Context(), s.enforceRoots(req.Roots), req.Path)
	writeRPCResp(w, res, err)
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	var req folderCreateReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkBelowRoots("folder", req.Path); err != nil {
		writeRPCResp(w, nil, err)
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.CreateFolder(r.Context(), s.enforceRoots(req.Roots), req.Path, req.Owner, req.Group, req.Mode))
}

func (s *Server) handleGetFolderPerms(w http.ResponseWriter, r *http.Request) {
	var req folderListReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.GetFolderPerms(r.Context(), s.enforceRoots(req.Roots), req.Path)
	writeRPCResp(w, res, err)
}

func (s *Server) handleSetFolderPerms(w http.ResponseWriter, r *http.Request) {
	var req folderPermsSetReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.SetFolderPerms(r.Context(), s.enforceRoots(req.Roots), req.Req)
	writeRPCResp(w, res, err)
}

func (s *Server) handleInspectShareFolder(w http.ResponseWriter, r *http.Request) {
	var req folderListReq
	if !decodeReq(w, r, &req) {
		return
	}
	res, err := s.Host.InspectShareFolder(r.Context(), s.enforceRoots(req.Roots), req.Path)
	writeRPCResp(w, res, err)
}

// placementWatchReq is the watch's input: the active rules with the approved
// assignments recorded for their branches.
type placementWatchReq struct {
	Rules []driver.PlacementWatchRule `json:"rules"`
}

// handleWatchPlacement answers what the storage under the given rules' branches
// is now. It changes nothing; the agent still refuses any path outside its own
// share-root policy, as it does for every planning call.
func (s *Server) handleWatchPlacement(w http.ResponseWriter, r *http.Request) {
	var req placementWatchReq
	if !decodeReq(w, r, &req) {
		return
	}
	for _, ru := range req.Rules {
		for _, path := range ru.Rule.Paths() {
			if err := s.checkBelowRoots("placement", path); err != nil {
				writeRPCResp(w, []driver.PlacementRuleWatch(nil), err)
				return
			}
		}
	}
	res, err := s.Host.WatchPlacementRules(r.Context(), req.Rules)
	writeRPCResp(w, res, err)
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
	if req.Kind == "placement" || req.Placement != nil {
		if err := req.Validate(); err != nil {
			writeRPCResp(w, domain.StoragePlan{}, err)
			return
		}
		var paths []string
		if rule := req.Placement.Proposed; rule != nil {
			paths = append(paths, rule.Paths()...)
		}
		if saved := req.Placement.Saved; saved != nil {
			paths = append(paths, saved.Rule.Paths()...)
		}
		if win := req.Placement.Window; win != nil {
			win.Config = s.enforceConfig(win.Config)
			for _, sh := range win.Shares {
				paths = append(paths, sh.Path)
			}
		}
		for _, path := range paths {
			if err := s.checkBelowRoots("placement", path); err != nil {
				writeRPCResp(w, domain.StoragePlan{}, err)
				return
			}
		}
	}
	for _, br := range req.Branches {
		if err := s.checkStorageDir("mergerfs branch", br); err != nil {
			writeRPCResp(w, domain.StoragePlan{}, err)
			return
		}
	}
	res, err := s.Host.PlanStorageOp(r.Context(), req)
	if err == nil {
		// A new pool, or a disk that is taken over, is mounted only where
		// shares may be, by the agent's own policy, whatever the web process
		// asked for.
		var mounts []string
		switch {
		case req.Action == "create_pool" && len(res.Mountpoints) > 0:
			mounts = res.Mountpoints[len(res.Mountpoints)-1:]
		case req.Action == "adopt_disk":
			mounts = res.Mountpoints
		}
		for _, mp := range mounts {
			if perr := s.checkStorageDir("mountpoint", mp); perr != nil {
				res, err = domain.StoragePlan{}, perr
				break
			}
		}
	}
	writeRPCResp(w, res, err)
}

func (s *Server) handleExecuteStorage(w http.ResponseWriter, r *http.Request) {
	var req domain.ExecutePlanRequest
	if !decodeReq(w, r, &req) {
		return
	}
	s.streamRun(w, r, "", func(logOut io.Writer) (any, error) {
		return nil, s.Host.ExecuteStoragePlan(r.Context(), req, logOut)
	})
}

func (s *Server) handlePruneRecycle(w http.ResponseWriter, r *http.Request) {
	var req pruneRecycleReq
	if !decodeReq(w, r, &req) {
		return
	}
	n, err := s.Host.PruneRecycleBin(r.Context(), s.enforceRoots(req.Roots), req.SharePath, req.OlderThanDays)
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
	_ = json.NewEncoder(w).Encode(rpcError{Error: err.Error(), Busy: errors.Is(err, domain.ErrStorageBusy)})
}

// rpcError is a refusal as it crosses the socket. Busy keeps the
// domain.ErrStorageBusy mark, which the text alone would lose; a side that
// does not know the field reads the message as before.
type rpcError struct {
	Error string `json:"error"`
	Busy  bool   `json:"busy,omitempty"`
}

// asError turns a refusal read from the socket back into an error.
func (e rpcError) asError() error {
	if e.Busy {
		return domain.StorageBusy(e.Error)
	}
	return errors.New(e.Error)
}
