package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

// session runs a server over in-memory pipes, as a client would see it.
type session struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *bufio.Reader
	done chan error
	dir  string
}

func newSession(t *testing.T, allowChanges bool, users ...string) *session {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "mnt", "media"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := system.DevConfig(dir)
	if err := system.WriteAtomic(cfg.SambaMain, []byte("[global]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := app.New(&system.System{Cfg: cfg, Runner: system.NewDevRunner()}, &store.Store{Path: cfg.StateFile})
	for _, u := range users {
		if err := a.AddUser(context.Background(), u, "a good password"); err != nil {
			t.Fatal(err)
		}
	}
	return serveApp(t, a, allowChanges, dir)
}

// serveApp runs a server for a over in-memory pipes.
func serveApp(t *testing.T, a *app.App, allowChanges bool, dir string) *session {
	t.Helper()
	srv := &Server{App: a, AllowChanges: allowChanges, Version: "test", Log: log.New(io.Discard, "", 0)}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &session{t: t, in: inW, out: bufio.NewReaderSize(outR, 1<<16), done: make(chan error, 1), dir: dir}
	go func() {
		err := Serve(context.Background(), inR, outW, srv, log.New(io.Discard, "", 0))
		_ = outW.Close()
		s.done <- err
	}()
	t.Cleanup(func() { _ = inW.Close() })
	return s
}

func (s *session) send(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		s.t.Fatal(err)
	}
}

// recv reads one reply, failing the test if none comes within a few seconds.
func (s *session) recv() map[string]any {
	s.t.Helper()
	type got struct {
		line string
		err  error
	}
	ch := make(chan got, 1)
	go func() {
		l, err := s.out.ReadString('\n')
		ch <- got{l, err}
	}()
	select {
	case g := <-ch:
		if g.err != nil {
			s.t.Fatalf("reading a reply: %v", g.err)
		}
		if strings.Count(g.line, "\n") != 1 || !strings.HasSuffix(g.line, "\n") {
			s.t.Fatalf("reply is not one line: %q", g.line)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(g.line), &m); err != nil {
			s.t.Fatalf("reply is not JSON: %q", g.line)
		}
		return m
	case <-time.After(5 * time.Second):
		s.t.Fatal("no reply")
	}
	return nil
}

// call sends a request and returns its reply, checking the id comes back.
func (s *session) call(id int, method string, params any) map[string]any {
	s.t.Helper()
	p, _ := json.Marshal(params)
	s.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, id, method, p))
	r := s.recv()
	if r["id"] != float64(id) || r["jsonrpc"] != "2.0" {
		s.t.Fatalf("reply to %d: %v", id, r)
	}
	return r
}

func errCode(r map[string]any) int {
	e, ok := r["error"].(map[string]any)
	if !ok {
		return 0
	}
	return int(e["code"].(float64))
}

func result(t *testing.T, r map[string]any) map[string]any {
	t.Helper()
	res, ok := r["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", r)
	}
	return res
}

// toolCall calls a tool and returns its result, with isError.
func (s *session) toolCall(id int, name string, args any) (map[string]any, bool) {
	s.t.Helper()
	r := s.call(id, "tools/call", map[string]any{"name": name, "arguments": args})
	res := result(s.t, r)
	content := res["content"].([]any)[0].(map[string]any)
	if content["type"] != "text" {
		s.t.Fatalf("content: %v", content)
	}
	isErr, _ := res["isError"].(bool)
	if isErr {
		return map[string]any{"text": content["text"]}, true
	}
	// The text and structuredContent carry the same value.
	var fromText any
	if err := json.Unmarshal([]byte(content["text"].(string)), &fromText); err != nil {
		s.t.Fatalf("text is not JSON: %v", content["text"])
	}
	a, _ := json.Marshal(fromText)
	b, _ := json.Marshal(res["structuredContent"])
	if string(a) != string(b) {
		s.t.Fatalf("text %s differs from structuredContent %s", a, b)
	}
	return res["structuredContent"].(map[string]any), false
}

func TestInitializeVersions(t *testing.T) {
	tests := []struct {
		asked, want string
	}{
		{"2024-11-05", "2024-11-05"},
		{"2025-03-26", "2025-03-26"},
		{"2025-06-18", "2025-06-18"},
		{"2025-11-25", "2025-11-25"},
		// Unknown, including 2026-07-28, which has no initialize: the newest.
		{"2026-07-28", "2025-11-25"},
		{"2099-01-01", "2025-11-25"},
		{"", "2025-11-25"},
	}
	s := newSession(t, false)
	for i, tt := range tests {
		r := s.call(i+1, "initialize", map[string]any{"protocolVersion": tt.asked, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"}})
		res := result(t, r)
		if res["protocolVersion"] != tt.want {
			t.Errorf("%q: got %v", tt.asked, res["protocolVersion"])
		}
		info := res["serverInfo"].(map[string]any)
		if info["name"] != "diskyard" || info["version"] != "test" {
			t.Errorf("serverInfo: %v", info)
		}
		if caps := res["capabilities"].(map[string]any); caps["tools"] == nil {
			t.Errorf("capabilities: %v", caps)
		}
		if instr, _ := res["instructions"].(string); !strings.Contains(instr, "password") || !strings.Contains(instr, "read-only") {
			t.Errorf("instructions: %q", instr)
		}
	}
	if r := s.call(9, "initialize", nil); errCode(r) != CodeInvalidParams {
		t.Errorf("no params: %v", r)
	}
	s.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if r := s.call(10, "ping", nil); result(t, r) == nil {
		t.Errorf("ping: %v", r)
	}
}

func toolNames(t *testing.T, s *session) map[string]map[string]any {
	t.Helper()
	res := result(t, s.call(1, "tools/list", map[string]any{}))
	out := map[string]map[string]any{}
	for _, x := range res["tools"].([]any) {
		tool := x.(map[string]any)
		out[tool["name"].(string)] = tool
	}
	return out
}

func TestToolsList(t *testing.T) {
	reads := []string{"get_status", "get_storage", "get_backups", "get_clients", "get_alerts", "get_health", "list_shares", "get_share", "list_users", "list_folders", "get_pool_history", "get_pool_log", "preview_share", "get_disk_guidance",
		"get_smb_options", "get_share_clients", "preview_schedule", "get_volumes", "list_snapshots", "get_folder_options", "get_time_machine", "get_history", "get_folder_permissions", "get_remote_folders", "get_mirrors", "get_replications"}
	// preview_import is a read, offered only where changes are.
	changes := []string{"create_share", "update_share", "delete_share", "reapply", "create_folder", "run_backup", "start_pool_operation", "stop_pool_operation",
		"preview_import", "import_shares", "start_service", "test_backup_ssh", "create_snapshot", "delete_snapshot", "set_share_limit",
		"restore_from_snapshot", "restore_from_backup", "run_mirror", "run_replication"}
	for _, allow := range []bool{false, true} {
		tools := toolNames(t, newSession(t, allow))
		want := append([]string{}, reads...)
		if allow {
			want = append(want, changes...)
		}
		if len(tools) != len(want) {
			t.Errorf("allow=%v: got %d tools, want %d", allow, len(tools), len(want))
		}
		for _, name := range want {
			tool, ok := tools[name]
			if !ok {
				t.Errorf("allow=%v: %s missing", allow, name)
				continue
			}
			schema := tool["inputSchema"].(map[string]any)
			if schema["type"] != "object" || schema["additionalProperties"] != false {
				t.Errorf("%s: schema %v", name, schema)
			}
			ann := tool["annotations"].(map[string]any)
			for _, k := range []string{"readOnlyHint", "destructiveHint", "idempotentHint"} {
				if _, ok := ann[k]; !ok {
					t.Errorf("%s: annotation %s missing", name, k)
				}
			}
			if desc, _ := tool["description"].(string); len(desc) < 40 {
				t.Errorf("%s: description %q", name, desc)
			}
		}
		for _, name := range reads {
			if tools[name]["annotations"].(map[string]any)["readOnlyHint"] != true {
				t.Errorf("%s is not marked read-only", name)
			}
		}
	}
	// No tool mentions a password field or handles users.
	for name, tool := range toolNames(t, newSession(t, true)) {
		b, _ := json.Marshal(tool["inputSchema"])
		if strings.Contains(strings.ToLower(string(b)), "password") {
			t.Errorf("%s takes a password", name)
		}
		if strings.Contains(name, "user") && name != "list_users" {
			t.Errorf("%s changes users", name)
		}
	}
}

func (s *session) share(name string) map[string]any {
	return map[string]any{
		"name": name, "path": filepath.Join(s.dir, "mnt", "media"), "comment": "",
		"smb": map[string]any{"enabled": true, "browseable": true, "access": "public"},
		"nfs": map[string]any{"enabled": true, "clients": []any{map[string]any{"host": "192.0.2.0/24", "readOnly": true, "squash": "root"}}},
	}
}

func TestReadOnlyRefusesChanges(t *testing.T) {
	s := newSession(t, false)
	r := s.call(1, "tools/call", map[string]any{"name": "create_share", "arguments": map[string]any{"revision": 0, "share": s.share("media")}})
	if errCode(r) != CodeInvalidParams || !strings.Contains(r["error"].(map[string]any)["message"].(string), "read-only") {
		t.Fatalf("got %v", r)
	}
	if sum, isErr := s.toolCall(2, "get_status", nil); isErr || sum["revision"] != float64(0) {
		t.Fatalf("a refused call changed something: %v", sum)
	}
}

func TestCreateStaleDelete(t *testing.T) {
	s := newSession(t, true)

	prev, isErr := s.toolCall(1, "preview_share", map[string]any{"share": s.share("media")})
	if isErr || !strings.Contains(prev["samba"].(map[string]any)["content"].(string), "[media]") ||
		!strings.Contains(prev["nfs"].(map[string]any)["content"].(string), "192.0.2.0/24(ro") {
		t.Fatalf("preview: %v", prev)
	}

	res, isErr := s.toolCall(2, "create_share", map[string]any{"revision": 0, "share": s.share("media")})
	if isErr || res["revision"] != float64(1) {
		t.Fatalf("create: %v", res)
	}
	got, isErr := s.toolCall(3, "get_share", map[string]any{"name": "MEDIA"})
	if isErr || got["revision"] != float64(1) || got["share"].(map[string]any)["name"] != "media" {
		t.Fatalf("get_share: %v", got)
	}

	// A model acting on its first read is refused, as the web UI is.
	stale, isErr := s.toolCall(4, "delete_share", map[string]any{"revision": 0, "name": "media"})
	if !isErr || !strings.HasPrefix(stale["text"].(string), "stale: ") {
		t.Fatalf("stale delete: %v", stale)
	}
	dup, isErr := s.toolCall(5, "create_share", map[string]any{"revision": 1, "share": s.share("Media")})
	if !isErr || !strings.HasPrefix(dup["text"].(string), "invalid: ") {
		t.Fatalf("duplicate: %v", dup)
	}

	res, isErr = s.toolCall(6, "delete_share", map[string]any{"revision": 1, "name": "media"})
	if isErr || res["revision"] != float64(2) {
		t.Fatalf("delete: %v", res)
	}
	list, _ := s.toolCall(7, "list_shares", nil)
	if list["revision"] != float64(2) || len(list["shares"].([]any)) != 0 {
		t.Fatalf("list: %v", list)
	}
}

// A recycle bin set through the tool reaches the generated file.
func TestRecycleBin(t *testing.T) {
	s := newSession(t, true)
	sh := s.share("bin")
	sh["smb"].(map[string]any)["recycleBin"] = true
	prev, isErr := s.toolCall(1, "preview_share", map[string]any{"share": sh})
	if isErr || !strings.Contains(prev["samba"].(map[string]any)["content"].(string), "vfs objects = recycle\n") {
		t.Fatalf("preview: %v", prev)
	}
}

// Time Machine through the tools: refused on a public share and with a
// recycle bin, in preview and create alike, with the sentences the web UI
// and CLI give; written with fruit when right; and get_time_machine asks
// about it.
func TestTimeMachine(t *testing.T) {
	s := newSession(t, true, "alice")
	sh := s.share("tm")
	sh["smb"].(map[string]any)["timeMachine"] = true
	for i, call := range []string{"preview_share", "create_share"} {
		args := map[string]any{"share": sh}
		if call == "create_share" {
			args["revision"] = 0
		}
		res, isErr := s.toolCall(i+1, call, args)
		if !isErr || !strings.Contains(res["text"].(string), model.TimeMachineAccessMsg) {
			t.Errorf("%s public: %v", call, res)
		}
	}
	sh["smb"] = map[string]any{"enabled": true, "browseable": true, "access": "private", "users": map[string]any{"alice": "rw"},
		"timeMachine": true, "timeMachineMaxGB": 500, "recycleBin": true}
	if res, isErr := s.toolCall(3, "preview_share", map[string]any{"share": sh}); !isErr || !strings.Contains(res["text"].(string), model.TimeMachineRecycleBinMsg) {
		t.Errorf("recycle bin: %v", res)
	}
	sh["smb"].(map[string]any)["recycleBin"] = false
	prev, isErr := s.toolCall(4, "preview_share", map[string]any{"share": sh})
	if isErr || !strings.Contains(prev["samba"].(map[string]any)["content"].(string), "fruit:time machine max size = 500G\n") {
		t.Fatalf("preview: %v", prev)
	}
	st, isErr := s.toolCall(5, "get_time_machine", map[string]any{"share": "tm"})
	if isErr || st["state"] == "" || !strings.Contains(st["beta"].(string), "beta") {
		t.Errorf("get_time_machine: %v", st)
	}
}

func TestBadArguments(t *testing.T) {
	s := newSession(t, true)
	sh := s.share("media")
	partial := map[string]any{"name": "media", "path": sh["path"]}
	tests := []struct {
		name string
		args any
	}{
		{"get_share", map[string]any{}},
		{"get_share", map[string]any{"name": "media", "extra": 1}},
		{"get_status", map[string]any{"verbose": true}},
		{"create_share", map[string]any{"share": sh}},
		{"create_share", map[string]any{"revision": 0, "share": partial}},
		{"create_share", map[string]any{"revision": "0", "share": sh}},
		{"update_share", map[string]any{"revision": 0, "share": sh}},
		{"delete_share", map[string]any{"name": "media"}},
		{"reapply", map[string]any{}},
		{"no_such_tool", map[string]any{}},
	}
	// Arguments a tool refuses are a tool execution error the model can
	// correct (isError, the reason as text), not a protocol error.
	for i, tt := range tests {
		if tt.name == "no_such_tool" {
			continue
		}
		res, isErr := s.toolCall(i+1, tt.name, tt.args)
		if !isErr || !strings.HasPrefix(res["text"].(string), "invalid: ") {
			t.Errorf("%s %v: got %v", tt.name, tt.args, res)
		}
	}
	withUnknown := s.share("media")
	withUnknown["smb"].(map[string]any)["guestOk"] = true
	if res, isErr := s.toolCall(50, "create_share", map[string]any{"revision": 0, "share": withUnknown}); !isErr || !strings.Contains(res["text"].(string), "guestOk") {
		t.Errorf("unknown nested field: %v", res)
	}
	// An unknown tool and arguments that are not an object are malformed
	// requests: protocol errors.
	if r := s.call(51, "tools/call", map[string]any{"name": "no_such_tool", "arguments": map[string]any{}}); errCode(r) != CodeInvalidParams {
		t.Errorf("unknown tool: %v", r)
	}
	for i, args := range []any{"x", 1, []any{}} {
		if r := s.call(52+i, "tools/call", map[string]any{"name": "get_status", "arguments": args}); errCode(r) != CodeInvalidParams {
			t.Errorf("arguments %v: %v", args, r)
		}
	}
	if res, isErr := s.toolCall(60, "get_status", nil); isErr {
		t.Errorf("null arguments: %v", res)
	}
}

// Tool names and schemas follow the 2025-11-25 rules: names of 1-128
// characters from A-Z, a-z, 0-9, _, - and ., unique; every inputSchema an
// object schema in JSON Schema 2020-12 (the default when $schema is absent),
// so no draft-07 keyword.
func TestToolDefinitionsFollowSpec(t *testing.T) {
	nameRe := regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	seen := map[string]bool{}
	var walk func(tool, path string, v any)
	walk = func(tool, path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, sub := range x {
				switch k {
				case "$schema", "definitions", "dependencies", "additionalItems":
					t.Errorf("%s: %s%s is not JSON Schema 2020-12", tool, path, k)
				case "items":
					if _, ok := sub.([]any); ok {
						t.Errorf("%s: %sitems is an array (draft-07 tuple form)", tool, path)
					}
				}
				walk(tool, path+k+".", sub)
			}
		case []any:
			for _, sub := range x {
				walk(tool, path, sub)
			}
		}
	}
	for _, tl := range allTools {
		if !nameRe.MatchString(tl.Name) || seen[tl.Name] {
			t.Errorf("tool name %q", tl.Name)
		}
		seen[tl.Name] = true
		data, err := json.Marshal(tl.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema map[string]any
		if err := json.Unmarshal(data, &schema); err != nil || schema == nil || schema["type"] != "object" {
			t.Errorf("%s: inputSchema %s", tl.Name, data)
		}
		walk(tl.Name, "", schema)
	}
}

func TestProtocolErrors(t *testing.T) {
	s := newSession(t, false)

	s.send(`{"jsonrpc":"2.0","id":1,"method":`)
	if r := s.recv(); errCode(r) != CodeParse || r["id"] != nil {
		t.Fatalf("malformed: %v", r)
	}
	s.send(strings.Repeat("x", MaxLine+10))
	if r := s.recv(); errCode(r) != CodeParse {
		t.Fatalf("oversize: %v", r)
	}
	// A valid but oversize request is refused too, and the next line is read
	// as the start of a new message.
	s.send(`{"jsonrpc":"2.0","id":2,"method":"ping","params":{"pad":"` + strings.Repeat("a", MaxLine) + `"}}`)
	if r := s.recv(); errCode(r) != CodeParse {
		t.Fatalf("oversize request: %v", r)
	}
	s.send(`[{"jsonrpc":"2.0","id":3,"method":"ping"}]`)
	if r := s.recv(); errCode(r) != CodeInvalidRequest {
		t.Fatalf("batch: %v", r)
	}
	s.send(`{"jsonrpc":"1.0","id":4,"method":"ping"}`)
	if r := s.recv(); errCode(r) != CodeInvalidRequest || r["id"] != float64(4) {
		t.Fatalf("wrong version: %v", r)
	}
	if r := s.call(5, "resources/list", nil); errCode(r) != CodeMethodNotFound {
		t.Fatalf("unknown method: %v", r)
	}

	// Notifications, known or not, and blank lines get no reply: the next
	// reply is the ping's.
	s.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	s.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	s.send(`{"jsonrpc":"2.0","method":"tools/list"}`)
	s.send(``)
	s.send(`{"jsonrpc":"2.0","id":"last","method":"ping"}`)
	if r := s.recv(); r["id"] != "last" || r["result"] == nil {
		t.Fatalf("after notifications: %v", r)
	}

	_ = s.in.Close()
	select {
	case err := <-s.done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not end with its input")
	}
}

// A host failure is not handed to the model verbatim: it can name files and
// commands. Other codes keep their message.
func TestInternalErrorHidden(t *testing.T) {
	s := newSession(t, true)
	if err := os.WriteFile(filepath.Join(s.dir, "state.json"), []byte("{damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, isErr := s.toolCall(1, "list_shares", nil)
	if !isErr || res["text"] != "internal: Something went wrong on the host; details are in diskyard's log." {
		t.Fatalf("%v", res)
	}
	if err := os.Remove(filepath.Join(s.dir, "state.json")); err != nil {
		t.Fatal(err)
	}
	res, isErr = s.toolCall(2, "get_share", map[string]any{"name": "nope"})
	if !isErr || res["text"] != `not_found: There is no share named "nope".` {
		t.Fatalf("%v", res)
	}
}

// No secret, env-file content or env value reaches a get_storage,
// get_backups or get_status result, even when a tool prints one.
func TestHealthToolsShowNoSecrets(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets := []string{"s3cret-restic-value", "b2-key-secret-value", "borg-pass-secret"}
	names := []string{"RESTIC_PASSWORD", "B2_ACCOUNT_KEY", "BORG_PASSPHRASE"}
	recent := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339Nano)
	files := map[string]string{
		"etc/diskyard/offsite.env": "RESTIC_PASSWORD=s3cret-restic-value\nB2_ACCOUNT_KEY=b2-key-secret-value\n",
		"etc/diskyard/local.env":   "# borg\nBORG_PASSPHRASE=borg-pass-secret\n",
		"backups.json": `[{"name":"offsite","kind":"restic","repository":"s3:https://s3.example.com/b","env_file":"/etc/diskyard/offsite.env"},
			{"name":"local","kind":"borg","repository":"/mnt/backup/borg","env_file":"/etc/diskyard/local.env"}]`,
		// A tool that echoes a secret in what it lists, and one in its error.
		"fake/restic-offsite.json":    `[{"time":"` + recent + `","hostname":"nas-s3cret-restic-value","paths":["/mnt/media","/mnt/b2-key-secret-value"],"id":"0123456789abcdef","short_id":"01234567"}]`,
		"fake/borg-local.json":        "# exit 2\n",
		"fake/borg-local.json.stderr": "passphrase borg-pass-secret is wrong\n",
	}
	for name, content := range files {
		if err := system.WriteAtomic(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := serveApp(t, app.New(sys, &store.Store{Path: sys.HostPath(sys.Cfg.StateFile)}), false, dir)
	var all strings.Builder
	for i, name := range []string{"get_backups", "get_storage", "get_status", "get_clients", "get_alerts", "get_health"} {
		r := s.call(i+1, "tools/call", map[string]any{"name": name, "arguments": map[string]any{}})
		b, _ := json.Marshal(r)
		all.Write(b)
	}
	out := all.String()
	for _, v := range append(append(secrets, names...), dir) {
		if strings.Contains(out, v) {
			t.Errorf("result contains %q", v)
		}
	}
	// The checks did run and did see the secrets, which were replaced.
	for _, want := range []string{`"state":"ok"`, `"state":"failed"`, "nas-[redacted]", "/mnt/[redacted]", "passphrase [redacted] is wrong"} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
}

// get_folder_permissions reads, in words, and refuses what is not inside a
// share root; nothing changes permissions over MCP.
func TestGetFolderPermissions(t *testing.T) {
	s := newSession(t, true)
	p := filepath.Join(s.dir, "mnt", "media")
	got, isErr := s.toolCall(1, "get_folder_permissions", map[string]any{"path": p})
	if isErr || got["mode"] != "0755" || got["othersCan"].(map[string]any)["words"] != "read only" || got["version"] == "" {
		t.Errorf("read: %v", got)
	}
	if res, isErr := s.toolCall(2, "get_folder_permissions", map[string]any{"path": "/etc"}); !isErr || !strings.Contains(res["text"].(string), "share roots") {
		t.Errorf("/etc: %v", res)
	}
	if res, isErr := s.toolCall(3, "get_folder_permissions", map[string]any{}); !isErr || !strings.Contains(res["text"].(string), "path is required") {
		t.Errorf("no path: %v", res)
	}
}

// get_folder_permissions gives the counts of the last change to everything
// inside, never the names of the files in it.
func TestGetFolderPermissionsNamesNoFiles(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "mnt", "media")
	if err := os.MkdirAll(filepath.Join(p, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(p, "inside", "salaries-2026.txt")
	if err := os.WriteFile(secret, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(dir, "mnt", "elsewhere.txt")); err != nil {
		t.Fatal(err)
	}
	cfg := system.DevConfig(dir)
	a := app.New(&system.System{Cfg: cfg, Runner: system.NewDevRunner(), Owners: &system.FakeOwners{File: filepath.Join(dir, "owners.json")}}, &store.Store{Path: cfg.StateFile})
	ctx := context.Background()
	res, err := a.ChangeFolderPermissions(ctx, app.PermRequest{Path: p, Change: model.PermChange{OthersCan: model.CanNothing}, Recursive: true}, nil)
	if err != nil || res.Run == nil || len(res.Run.Progress.HardLinkNames) != 1 {
		t.Fatalf("%+v %v", res.Run, err)
	}
	s := serveApp(t, a, false, dir)
	got, isErr := s.toolCall(1, "get_folder_permissions", map[string]any{"path": p})
	raw, _ := json.Marshal(got)
	if isErr || strings.Contains(string(raw), "salaries") || !strings.Contains(string(raw), `"hardLinks":1`) {
		t.Errorf("%s", raw)
	}
}

// HandleMessage is the transport for one message received whole (POST /mcp):
// the same answers as a line on stdin.
func TestHandleMessage(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := system.DevConfig(dir)
	a := app.New(&system.System{Cfg: cfg, Runner: system.NewDevRunner()}, &store.Store{Path: cfg.StateFile})
	srv := &Server{App: a, Version: "test", ReadOnlyNote: "The key in use is a viewer key."}
	quiet := log.New(io.Discard, "", 0)
	reply := func(msg string) map[string]any {
		t.Helper()
		out := HandleMessage(context.Background(), srv, []byte(msg), quiet)
		if out == nil {
			return nil
		}
		var m map[string]any
		if err := json.Unmarshal(out, &m); err != nil || strings.Contains(string(out), "\n") {
			t.Fatalf("reply %q", out)
		}
		return m
	}
	if r := reply(" {\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n"); r["id"] != float64(1) || r["result"] == nil {
		t.Fatalf("ping: %v", r)
	}
	if r := reply(`{"jsonrpc":"2.0","method":"notifications/initialized"}`); r != nil {
		t.Fatalf("a notification was answered: %v", r)
	}
	for msg, code := range map[string]int{"": CodeParse, "[1]": CodeInvalidRequest, strings.Repeat(" ", MaxLine+1): CodeParse} {
		if r := reply(msg); errCode(r) != code {
			t.Errorf("%.20q: %v", msg, r)
		}
	}
	r := reply(`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if instr := r["result"].(map[string]any)["instructions"].(string); !strings.Contains(instr, "viewer key") || strings.Contains(instr, "--allow-changes") {
		t.Fatalf("instructions: %s", instr)
	}
	r = reply(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"reapply","arguments":{"revision":0}}}`)
	if msg := r["error"].(map[string]any)["message"].(string); errCode(r) != CodeInvalidParams || !strings.Contains(msg, "viewer key") || strings.Contains(msg, "--allow-changes") {
		t.Fatalf("refusal: %v", r)
	}
	for v, ok := range map[string]bool{"2024-11-05": true, "2025-03-26": true, "2025-06-18": true, "2025-11-25": true, "2026-07-28": false, "2099-01-01": false, "": false} {
		if SupportedProtocol(v) != ok {
			t.Errorf("SupportedProtocol(%q)", v)
		}
	}
}
