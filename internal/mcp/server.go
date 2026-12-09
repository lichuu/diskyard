package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"diskyard/internal/app"
)

// The protocol versions this server speaks. A client asking for another gets
// the newest, and decides itself whether it can go on. All are revisions
// with the initialize handshake; 2026-07-28 removed it (DESIGN.md, "MCP
// server"), so it is not offered. A client that speaks both eras asks
// server/discover first, gets "method not supported" (or, over HTTP, a 400
// without a modern error), and falls back to initialize.
var protocolVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}

const latestProtocol = "2025-11-25"

// SupportedProtocol reports whether v is a protocol version this server
// speaks; the HTTP transport checks the MCP-Protocol-Version header with it.
func SupportedProtocol(v string) bool {
	for _, p := range protocolVersions {
		if v == p {
			return true
		}
	}
	return false
}

// Server answers the MCP methods with diskyard's operations.
type Server struct {
	App *app.App
	// AllowChanges offers the tools that change the host. Without it they
	// are not listed and calling one is refused.
	AllowChanges bool
	// ReadOnlyNote, when set, replaces the stdio wording that says why the
	// changing tools are missing ("started read-only ... --allow-changes"):
	// over HTTP the reason is the key's role or the config. One or two
	// sentences, used in the instructions and in the refusal.
	ReadOnlyNote string
	Version      string
	Log          *log.Logger
}

const instructionsBase = `diskyard manages the SMB (Samba) and NFS shares of this Linux host. A share is a directory offered to the network over SMB, NFS or both. Start with get_status or list_shares. Use preview_share to see the exact Samba and NFS configuration a share would produce before anything changes. ` +
	`Share users (the accounts allowed to sign in to SMB shares) and their passwords are managed only by a person, with the diskyard command line or web UI: no tool takes, returns or changes a password, and there is no tool to add, change or remove users, so passwords never pass through this conversation. Never ask the user for a password; if a share needs a user that does not exist yet, ask the user to add it with "diskyard user add NAME".`

const instructionsChanges = ` Every change needs the revision from your latest read (get_status, list_shares or get_share). If the shares changed since, the change is refused as stale: read again, check the change still makes sense, and retry with the new revision. A refused change leaves the host as it was.`

const instructionsReadOnly = ` This server was started read-only: it can read and preview, but it cannot change anything. A person can restart it with --allow-changes to allow changes.`

func (s *Server) instructions() string {
	if s.AllowChanges {
		return instructionsBase + instructionsChanges
	}
	if s.ReadOnlyNote != "" {
		return instructionsBase + " This connection can read and preview, but it cannot change anything. " + s.ReadOnlyNote
	}
	return instructionsBase + instructionsReadOnly
}

func invalidParams(format string, a ...any) *RPCError {
	return &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf(format, a...)}
}

// Handle implements Handler.
func (s *Server) Handle(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
	switch method {
	case "initialize":
		return s.initialize(params)
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": s.tools()}, nil
	case "tools/call":
		return s.callTool(ctx, params)
	}
	return nil, &RPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("Method %q is not supported.", method)}
}

func (s *Server) initialize(params json.RawMessage) (any, *RPCError) {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if !isObject(params) || json.Unmarshal(params, &p) != nil {
		return nil, invalidParams("initialize needs params with a protocolVersion string.")
	}
	version := latestProtocol
	for _, v := range protocolVersions {
		if p.ProtocolVersion == v {
			version = v
		}
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "diskyard", "version": s.Version},
		"instructions":    s.instructions(),
	}, nil
}

// tools lists the tools this server offers: the changing ones only when
// changes are allowed.
func (s *Server) tools() []*tool {
	var out []*tool
	for _, t := range allTools {
		if (!t.changes && !t.privileged) || s.AllowChanges {
			out = append(out, t)
		}
	}
	return out
}

func findTool(name string) *tool {
	for _, t := range allTools {
		if t.Name == name {
			return t
		}
	}
	return nil
}

func (s *Server) callTool(ctx context.Context, params json.RawMessage) (any, *RPCError) {
	// Not strict: clients may send _meta alongside.
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if !isObject(params) || json.Unmarshal(params, &p) != nil || p.Name == "" {
		return nil, invalidParams("tools/call needs params with the tool name.")
	}
	t := findTool(p.Name)
	if t == nil {
		return nil, invalidParams("Unknown tool %q.", p.Name)
	}
	// arguments, when sent, must be an object (the CallToolRequest schema);
	// anything else is a malformed request, not a mistake in the input.
	if a := bytes.TrimSpace(p.Arguments); len(a) > 0 && !bytes.Equal(a, []byte("null")) && a[0] != '{' {
		return nil, invalidParams("tools/call arguments must be an object.")
	}
	if t.privileged && !s.AllowChanges {
		return nil, invalidParams("%s shows what only a connection that may change the host can see, and this connection cannot.", p.Name)
	}
	if t.changes && !s.AllowChanges && s.ReadOnlyNote != "" {
		return nil, invalidParams("%s changes the host, and this connection is read-only. %s", p.Name, s.ReadOnlyNote)
	}
	if t.changes && !s.AllowChanges {
		return nil, invalidParams("%s changes the host, and this diskyard MCP server was started read-only. A person can restart it with --allow-changes to allow changes.", p.Name)
	}
	value, target, err := t.call(ctx, s.App, p.Arguments)
	if hv, ok := value.(app.HealthView); ok {
		hv.Version = s.Version // the same answer as GET /api/health
		value = hv
	}
	// Arguments the tool refused (a missing field, a wrong type, an unknown
	// one) are a tool execution error the model can read and correct, not a
	// protocol error: input validation is a tool result with isError in
	// every revision, and 2025-11-25 says so outright.
	var rerr *RPCError
	if errors.As(err, &rerr) {
		return callResult{Content: []textContent{{Type: "text", Text: app.CodeInvalid + ": " + rerr.Message}}, IsError: true}, nil
	}
	if t.changes {
		s.logChange(p.Name, target, err)
	}
	if err != nil {
		return s.toolError(p.Name, err), nil
	}
	return toolResult(value)
}

// logChange writes one line per change to stderr, as the web server does.
func (s *Server) logChange(tool, target string, err error) {
	if s.Log == nil {
		return
	}
	var ae *app.Error
	switch {
	case err == nil:
		s.Log.Printf("mcp %s %q: ok", tool, target)
	case errors.As(err, &ae) && ae.Code != app.CodeInternal:
		s.Log.Printf("mcp %s %q: %s", tool, target, ae.Code)
	default:
		s.Log.Printf("mcp %s %q: internal: %q", tool, target, err.Error())
	}
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callResult struct {
	Content           []textContent `json:"content"`
	StructuredContent any           `json:"structuredContent,omitempty"`
	IsError           bool          `json:"isError"`
}

// toolResult returns value both as text, for clients that only read content,
// and as structuredContent.
func toolResult(value any) (any, *RPCError) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, &RPCError{Code: CodeInternal, Message: "The result could not be encoded."}
	}
	return callResult{
		Content:           []textContent{{Type: "text", Text: string(data)}},
		StructuredContent: json.RawMessage(data),
	}, nil
}

// internalMessage is all a model is told of a host failure, as the web API
// tells a browser: the real error can name files and commands on the host and
// goes to diskyard's log instead.
const internalMessage = "Something went wrong on the host; details are in diskyard's log."

// toolError reports a failed operation as a result the model can read: the
// app layer's code and message unchanged, except for internal errors.
func (s *Server) toolError(tool string, err error) callResult {
	code, msg := app.CodeInternal, err.Error()
	var ae *app.Error
	if errors.As(err, &ae) {
		code, msg = ae.Code, ae.Msg
	}
	if code == app.CodeInternal {
		if s.Log != nil {
			s.Log.Printf("mcp %s: internal error: %q", tool, msg)
		}
		msg = internalMessage
	}
	return callResult{Content: []textContent{{Type: "text", Text: code + ": " + msg}}, IsError: true}
}

// isObject reports whether raw is a JSON object, as params must be here.
func isObject(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && t[0] == '{'
}

// decodeArgs decodes tool arguments strictly: unknown fields are refused.
// Missing arguments are an empty object.
func decodeArgs(tool string, raw json.RawMessage, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		raw = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalidParams("Arguments for %s are not valid: %v", tool, err)
	}
	return nil
}
