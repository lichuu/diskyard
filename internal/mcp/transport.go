package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"diskyard/internal/auth"
)

// Protocol and transport: version negotiation, ping and notifications per
// the MCP specification (lifecycle and Streamable HTTP, 2025-11-25), over
// HTTP (POST /api/v1/mcp and V1's /mcp) and stdio (`diskyard mcp`).
//
// This server speaks the initialize-handshake revisions below. A client of a
// later revision that probes with a request this server does not know (such
// as server/discover) gets "method not found" over stdio, or a plain 400 over
// HTTP for a protocol version header it does not support; the specification
// has such clients fall back to initialize, as with any older server.

// SupportedProtocolVersions lists the MCP revisions this server speaks,
// newest first.
var SupportedProtocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// negotiateVersion answers initialize: the client's version when supported,
// else the newest this server supports (the client then decides whether to
// continue).
func negotiateVersion(requested string) string {
	if slices.Contains(SupportedProtocolVersions, requested) {
		return requested
	}
	return SupportedProtocolVersions[0]
}

func (s *Server) initializeResult(params json.RawMessage) map[string]any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &p)
	return map[string]any{
		"protocolVersion": negotiateVersion(p.ProtocolVersion),
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": "diskyard", "version": s.Version},
	}
}

// Decode the envelope separately so IDs never pass through float64 and
// only an absent ID denotes a notification.
func parseMessage(data []byte) (rpcReq, *rpcError) {
	invalid := &rpcError{Code: -32600, Message: "invalid request"}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return rpcReq{}, &rpcError{Code: -32700, Message: "parse error"}
		}
		return rpcReq{}, invalid
	}
	m := rpcReq{ID: fields["id"], Params: fields["params"]}
	if json.Unmarshal(fields["jsonrpc"], &m.JSONRPC) != nil || m.JSONRPC != "2.0" {
		return rpcReq{}, invalid
	}
	if m.ID != nil {
		// A response to an unparseable request can carry a null ID.
		if string(m.ID) == "null" && fields["error"] != nil && fields["method"] == nil {
			return rpcReq{}, nil
		}
		if c := m.ID[0]; c != '"' && c != '-' && (c < '0' || c > '9') {
			return rpcReq{}, invalid
		}
	}
	hasResult, hasError := fields["result"] != nil, fields["error"] != nil
	if fields["method"] == nil && m.ID != nil && hasResult != hasError {
		return rpcReq{}, nil // response
	}
	if hasResult || hasError || json.Unmarshal(fields["method"], &m.Method) != nil || m.Method == "" {
		return rpcReq{}, invalid
	}
	if string(m.Params) == "null" {
		m.Params = nil
	}
	if m.Params != nil && m.Params[0] != '{' && m.Params[0] != '[' {
		return rpcReq{}, invalid
	}
	return m, nil
}

func writeRPC(w http.ResponseWriter, status int, resp rpcResp) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

// ServeHTTP handles a POST to the MCP endpoint for an authenticated
// principal (Streamable HTTP, single JSON responses).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !slices.Contains(SupportedProtocolVersions, v) {
		writeRPC(w, http.StatusBadRequest, rpcResp{JSONRPC: "2.0", Error: &rpcError{Code: -32600,
			Message: "unsupported MCP-Protocol-Version " + v + "; this server supports " + strings.Join(SupportedProtocolVersions, ", ")}})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil {
		writeRPC(w, http.StatusRequestEntityTooLarge, rpcResp{JSONRPC: "2.0", Error: &rpcError{Code: -32600, Message: "request too large"}})
		return
	}
	m, problem := parseMessage(body)
	if problem != nil {
		writeRPC(w, http.StatusBadRequest, rpcResp{JSONRPC: "2.0", Error: problem})
		return
	}
	if m.ID == nil {
		// A notification or a response: accepted, no body.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeRPC(w, http.StatusOK, s.Handle(r.Context(), p, m))
}

// ServeStdio runs MCP over stdin/stdout (`diskyard mcp [--allow-changes]`):
// one JSON-RPC message per line, a response for each request and none for
// notifications or responses.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer, allowChanges bool) error {
	scopes := []string{"read"}
	role := "viewer"
	if allowChanges {
		scopes = []string{"admin"}
		role = "admin"
	}
	p := auth.Principal{Actor: "mcp-stdio", Role: role, AuthMethod: "stdio", Scopes: scopes}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		m, problem := parseMessage(line)
		if problem != nil {
			if err := enc.Encode(rpcResp{JSONRPC: "2.0", Error: problem}); err != nil {
				return err
			}
			continue
		}
		if m.ID == nil {
			continue
		}
		if err := enc.Encode(s.Handle(ctx, p, m)); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
