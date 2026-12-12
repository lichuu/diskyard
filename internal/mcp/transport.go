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

// message is any JSON-RPC message: a request (method and id), a
// notification (method, no id) or a response (id and result or error).
type message struct {
	rpcReq
	HasID bool
}

func parseMessage(data []byte) (message, error) {
	var m message
	if err := json.Unmarshal(data, &m.rpcReq); err != nil {
		return message{}, err
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return message{}, err
	}
	id, ok := probe["id"]
	m.HasID = ok && string(id) != "null"
	return m, nil
}

// isRequest reports whether a message expects a response. Notifications and
// responses never get one (JSON-RPC 2.0; MCP "MUST NOT send a response").
func (m message) isRequest() bool { return m.HasID && m.Method != "" }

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
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && trimmed[0] == '[' {
		writeRPC(w, http.StatusBadRequest, rpcResp{JSONRPC: "2.0", Error: &rpcError{Code: -32600, Message: "JSON-RPC batches are not supported; send one message per request"}})
		return
	}
	m, err := parseMessage(body)
	if err != nil {
		writeRPC(w, http.StatusBadRequest, rpcResp{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
		return
	}
	if !m.isRequest() {
		// A notification or a response: accepted, no body.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeRPC(w, http.StatusOK, s.Handle(r.Context(), p, m.rpcReq))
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
		m, err := parseMessage(line)
		if err != nil {
			if err := enc.Encode(rpcResp{JSONRPC: "2.0", ID: nil, Error: &rpcError{Code: -32700, Message: "parse error"}}); err != nil {
				return err
			}
			continue
		}
		if !m.isRequest() {
			continue
		}
		if err := enc.Encode(s.Handle(ctx, p, m.rpcReq)); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
