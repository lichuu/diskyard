package web_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Tools that go through the API must reach the route of their own method, not
// the one of the POST that called them.
func TestToolsOverHTTPReachTheirRoutes(t *testing.T) {
	srv, _, admin := oidcServer(t, nil)
	h := srv.Handler()
	for _, tc := range []struct {
		tool, args, want string
		fails            bool
	}{
		{tool: "get_recovery_readiness", want: `"shares"`},
		{tool: "export_config", want: `"exportedAt"`},
		{tool: "link_user", args: `{"name":"nobody-here","email":"a@example.com"}`, want: "(HTTP 404)", fails: true},
		{tool: "unlink_user", args: `{"name":"nobody-here"}`, want: "", fails: false},
		{tool: "rollback_share", args: `{"name":"nothing","id":7}`, want: "(HTTP 404)", fails: true},
	} {
		args := json.RawMessage(`{}`)
		if tc.args != "" {
			args = json.RawMessage(tc.args)
		}
		for _, path := range []string{"/mcp", "/api/v1/mcp"} {
			rec := doJSON(h, http.MethodPost, path, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": tc.tool, "arguments": args}}, admin, "")
			var out struct {
				Result struct {
					IsError bool
					Content []struct{ Text string }
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || len(out.Result.Content) != 1 {
				t.Fatalf("%s: %d %s", tc.tool, rec.Code, rec.Body)
			}
			if text := out.Result.Content[0].Text; out.Result.IsError != tc.fails || !strings.Contains(text, tc.want) {
				t.Errorf("%s at %s: %v %.300s", tc.tool, path, out.Result.IsError, text)
			}
		}
	}
}
