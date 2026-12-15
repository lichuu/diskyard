package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// Client implements driver.Host by talking to diskyardd over its Unix socket.
type Client struct {
	httpClient *http.Client
}

var _ driver.Host = (*Client)(nil)

func NewClient(socketPath string) *Client {
	return &Client{
		// No fixed http.Client.Timeout — callers govern lifetime via context so
		// multi-hour restic backups, rclone mirrors, and ZFS replications never
		// hit an artificial 2-minute wall while still honoring cancellation.
		httpClient: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					d := net.Dialer{Timeout: 10 * time.Second}
					return d.DialContext(ctx, "unix", socketPath)
				},
				ResponseHeaderTimeout: 0,
			},
		},
	}
}

func (c *Client) call(ctx context.Context, path string, in, out any) error {
	resp, err := c.post(ctx, path, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// post sends an RPC and returns its answer when the agent accepted it. A
// refusal is returned as an error.
func (c *Client) post(ctx context.Context, path string, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	} else {
		body = bytes.NewReader([]byte("{}"))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://diskyardd"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		var errBody rpcError
		_ = json.NewDecoder(resp.Body).Decode(&errBody)
		if errBody.Error != "" {
			return nil, errBody.asError()
		}
		return nil, errors.New(resp.Status)
	}
	return resp, nil
}

func (c *Client) Status(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.HostStatus, error) {
	var out domain.HostStatus
	return out, c.call(ctx, "/rpc/status", statusReq{Config: cfg, Shares: shares}, &out)
}

func (c *Client) ApplyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	var out domain.ApplyResult
	return out, c.call(ctx, "/rpc/apply-shares", statusReq{Config: cfg, Shares: shares}, &out)
}

func (c *Client) SetupSambaInclude(ctx context.Context, cfg domain.SystemConfig) error {
	return c.call(ctx, "/rpc/setup-samba", cfg, nil)
}

func (c *Client) ListUsers(ctx context.Context) ([]domain.ShareUser, error) {
	var out []domain.ShareUser
	return out, c.call(ctx, "/rpc/users/list", nil, &out)
}

func (c *Client) CreateUser(ctx context.Context, name, password string) error {
	return c.call(ctx, "/rpc/users/create", userReq{Name: name, Password: password}, nil)
}

func (c *Client) SetUserPassword(ctx context.Context, name, password string) error {
	return c.call(ctx, "/rpc/users/password", userReq{Name: name, Password: password}, nil)
}

func (c *Client) DeleteUser(ctx context.Context, name string) error {
	return c.call(ctx, "/rpc/users/delete", userReq{Name: name}, nil)
}

func (c *Client) ImportUserHash(ctx context.Context, file, name string, uid int) (bool, error) {
	var out userHashResp
	err := c.call(ctx, "/rpc/users/import-hash", userHashReq{File: file, Name: name, UID: uid}, &out)
	return out.Found, err
}

func (c *Client) CreateUnraidOwner(ctx context.Context) (domain.UnraidOwnership, error) {
	var out domain.UnraidOwnership
	err := c.call(ctx, "/rpc/users/unraid-owner", nil, &out)
	return out, err
}

func (c *Client) InspectUnraidShares(ctx context.Context, dir, root string) (domain.UnraidImport, error) {
	var out domain.UnraidImport
	err := c.call(ctx, "/rpc/shares/unraid/inspect", unraidInspectReq{Dir: dir, Root: root}, &out)
	return out, err
}

func (c *Client) ListFolders(ctx context.Context, roots []string, path string) ([]domain.FolderEntry, error) {
	var out []domain.FolderEntry
	return out, c.call(ctx, "/rpc/folders/list", folderListReq{Roots: roots, Path: path}, &out)
}

func (c *Client) CreateFolder(ctx context.Context, roots []string, path, owner, group, mode string) error {
	return c.call(ctx, "/rpc/folders/create", folderCreateReq{Roots: roots, Path: path, Owner: owner, Group: group, Mode: mode}, nil)
}

func (c *Client) GetFolderPerms(ctx context.Context, roots []string, path string) (domain.FolderPerms, error) {
	var out domain.FolderPerms
	return out, c.call(ctx, "/rpc/folders/perms/get", folderListReq{Roots: roots, Path: path}, &out)
}

func (c *Client) SetFolderPerms(ctx context.Context, roots []string, req domain.SetFolderPermsRequest) (domain.FolderPermsReport, error) {
	var out domain.FolderPermsReport
	return out, c.call(ctx, "/rpc/folders/perms/set", folderPermsSetReq{Roots: roots, Req: req}, &out)
}

func (c *Client) InspectShareFolder(ctx context.Context, roots []string, path string) (domain.ShareFolder, error) {
	var out domain.ShareFolder
	return out, c.call(ctx, "/rpc/folders/share-folder", folderListReq{Roots: roots, Path: path}, &out)
}

func (c *Client) WatchPlacementRules(ctx context.Context, rules []driver.PlacementWatchRule) ([]driver.PlacementRuleWatch, error) {
	var out []driver.PlacementRuleWatch
	return out, c.call(ctx, "/rpc/placement/watch", placementWatchReq{Rules: rules}, &out)
}

func (c *Client) InspectStorage(ctx context.Context) (domain.StorageReport, error) {
	var out domain.StorageReport
	return out, c.call(ctx, "/rpc/storage/inspect", nil, &out)
}

func (c *Client) PlanStorageOp(ctx context.Context, req domain.StorageOpRequest) (domain.StoragePlan, error) {
	var out domain.StoragePlan
	return out, c.call(ctx, "/rpc/storage/plan", req, &out)
}

func (c *Client) ExecuteStoragePlan(ctx context.Context, req domain.ExecutePlanRequest, logOut io.Writer) error {
	return c.callStream(ctx, "/rpc/storage/execute", req, nil, logOut)
}

func (c *Client) PruneRecycleBin(ctx context.Context, roots []string, sharePath string, olderThanDays int) (int, error) {
	var out pruneResp
	return out.Removed, c.call(ctx, "/rpc/recycle/prune", pruneRecycleReq{Roots: roots, SharePath: sharePath, OlderThanDays: olderThanDays}, &out)
}
