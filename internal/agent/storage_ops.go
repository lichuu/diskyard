package agent

import (
	"context"
	"net/http"

	"diskyard/internal/domain"
)

// Storage operations run in diskyardd: the web service starts one and
// returns, and reads how it gets on later. Nothing here waits for an
// operation, so a dropped connection never stops one.

type storageOpIDReq struct {
	ID string `json:"id"`
}

type storageOpsResp struct {
	Operations []domain.StorageOperation `json:"operations"`
}

type mountsResp struct {
	Mounts string `json:"mounts"`
}

func (s *Server) registerStorageOpRPCs(mux *http.ServeMux) {
	mux.HandleFunc("POST /rpc/storage/start", func(w http.ResponseWriter, r *http.Request) {
		var req domain.ExecutePlanRequest
		if !decodeReq(w, r, &req) {
			return
		}
		// The operation must not end with this request.
		res, err := s.Host.StartStoragePlan(context.WithoutCancel(r.Context()), req)
		writeRPCResp(w, res, err)
	})
	mux.HandleFunc("POST /rpc/storage/ops", func(w http.ResponseWriter, r *http.Request) {
		res, err := s.Host.ListStorageOperations(r.Context())
		writeRPCResp(w, storageOpsResp{Operations: res}, err)
	})
	mux.HandleFunc("POST /rpc/storage/op", func(w http.ResponseWriter, r *http.Request) {
		var req storageOpIDReq
		if !decodeReq(w, r, &req) {
			return
		}
		res, err := s.Host.GetStorageOperation(r.Context(), req.ID)
		writeRPCResp(w, res, err)
	})
	mux.HandleFunc("POST /rpc/storage/stop", func(w http.ResponseWriter, r *http.Request) {
		var req storageOpIDReq
		if !decodeReq(w, r, &req) {
			return
		}
		res, err := s.Host.StopStorageOperation(context.WithoutCancel(r.Context()), req.ID)
		writeRPCResp(w, res, err)
	})
	mux.HandleFunc("POST /rpc/storage/mounts", func(w http.ResponseWriter, r *http.Request) {
		res, err := s.Host.PlacementMountTable(r.Context())
		writeRPCResp(w, mountsResp{Mounts: res}, err)
	})
}

func (c *Client) StartStoragePlan(ctx context.Context, req domain.ExecutePlanRequest) (domain.StorageOperation, error) {
	var out domain.StorageOperation
	return out, c.call(ctx, "/rpc/storage/start", req, &out)
}

func (c *Client) ListStorageOperations(ctx context.Context) ([]domain.StorageOperation, error) {
	var out storageOpsResp
	err := c.call(ctx, "/rpc/storage/ops", nil, &out)
	return out.Operations, err
}

func (c *Client) GetStorageOperation(ctx context.Context, id string) (domain.StorageOperation, error) {
	var out domain.StorageOperation
	return out, c.call(ctx, "/rpc/storage/op", storageOpIDReq{ID: id}, &out)
}

func (c *Client) StopStorageOperation(ctx context.Context, id string) (domain.StorageOperation, error) {
	var out domain.StorageOperation
	return out, c.call(ctx, "/rpc/storage/stop", storageOpIDReq{ID: id}, &out)
}

func (c *Client) PlacementMountTable(ctx context.Context) (string, error) {
	var out mountsResp
	if err := c.call(ctx, "/rpc/storage/mounts", nil, &out); err != nil {
		return "", err
	}
	return out.Mounts, nil
}
