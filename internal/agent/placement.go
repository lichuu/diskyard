package agent

// Placement pool identity: the one read the web needs to fold the free-space
// thresholds several folder rules propose into one shared budget per pool.

import (
	"context"
	"net/http"
)

func (s *Server) registerPlacementRPCs(mux *http.ServeMux) {
	mux.HandleFunc("POST /rpc/placement/pool-id", s.handlePlacementPoolID)
}

// handlePlacementPoolID names the stable pool a directory sits on. Like every
// path the agent answers about, a directory outside the policy roots is
// refused before the host is asked.
func (s *Server) handlePlacementPoolID(w http.ResponseWriter, r *http.Request) {
	var req pathOnlyReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkPathInsidePolicy(req.Path); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	res, err := s.Host.PlacementPoolID(r.Context(), req.Path)
	writeRPCResp(w, res, err)
}

// PlacementPoolID names the stable pool a placement directory sits on: the
// pool's own id for a pooled filesystem, the filesystem's UUID for a single
// disk, and "" when the machine cannot place the directory. Read-only.
func (c *Client) PlacementPoolID(ctx context.Context, dirPath string) (string, error) {
	var out string
	return out, c.call(ctx, "/rpc/placement/pool-id", pathOnlyReq{Path: dirPath}, &out)
}
