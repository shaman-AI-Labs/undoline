package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaman-ai-labs/undoline/internal/core"
)

func newServer(t *testing.T, initialise bool) (*Server, string) {
	t.Helper()
	t.Setenv("UNDL_DATA_DIR", filepath.Join(t.TempDir(), "data"))
	t.Setenv("UNDL_MIN_FREE_MB", "1")
	c, err := core.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	root := filepath.Join(t.TempDir(), "project")
	os.MkdirAll(root, 0o755)
	os.WriteFile(filepath.Join(root, "app.txt"), []byte("v1\n"), 0o644)
	if initialise {
		if _, err := c.Init(context.Background(), root); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{Core: c, Dir: root, Version: "test"}, root
}

// exchange sends newline-delimited messages and returns the decoded responses, checking framing.
func exchange(t *testing.T, s *Server, msgs ...any) []map[string]any {
	t.Helper()
	var in bytes.Buffer
	for _, m := range msgs {
		if str, ok := m.(string); ok {
			in.WriteString(str + "\n")
			continue
		}
		b, _ := json.Marshal(m)
		in.Write(append(b, '\n'))
	}
	var out bytes.Buffer
	if err := s.Serve(context.Background(), &in, &out); err != nil {
		t.Fatal(err)
	}
	var res []map[string]any
	for _, line := range strings.Split(strings.TrimRight(out.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("stdout line is not one JSON message: %q", line)
		}
		res = append(res, m)
	}
	return res
}

func req(id int, method string, params map[string]any) map[string]any {
	m := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		m["params"] = params
	}
	return m
}

func modernMeta(extra map[string]any) map[string]any {
	p := map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "Test Client", "version": "1"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

func result(t *testing.T, r map[string]any) map[string]any {
	t.Helper()
	if r["error"] != nil {
		t.Fatalf("unexpected error: %v", r["error"])
	}
	return r["result"].(map[string]any)
}

func textOf(t *testing.T, r map[string]any) (string, bool) {
	t.Helper()
	res := result(t, r)
	content := res["content"].([]any)
	return content[0].(map[string]any)["text"].(string), res["isError"] == true
}

func TestLegacyHandshake(t *testing.T) {
	s, _ := newServer(t, true)
	out := exchange(t, s,
		req(1, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "claude-code", "version": "x"}}),
		map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"},
		req(2, "tools/list", nil),
		req(3, "ping", nil),
		req(4, "initialize", map[string]any{"protocolVersion": "1999-01-01"}),
	)
	if len(out) != 4 {
		t.Fatalf("notifications must not be answered; got %d responses", len(out))
	}
	init := result(t, out[0])
	if init["protocolVersion"] != "2025-06-18" || init["serverInfo"].(map[string]any)["name"] != "undoline" {
		t.Fatalf("initialize: %v", init)
	}
	if init["capabilities"].(map[string]any)["tools"] == nil {
		t.Fatal("tools capability missing")
	}
	tools := result(t, out[1])["tools"].([]any)
	var names []string
	for _, x := range tools {
		tm := x.(map[string]any)
		names = append(names, tm["name"].(string))
		if tm["inputSchema"] == nil || tm["annotations"] == nil {
			t.Fatalf("tool %v lacks schema or annotations", tm["name"])
		}
	}
	if strings.Join(names, ",") != "undl_status,undl_timeline,undl_diff,undl_checkpoint,undl_restore" {
		t.Fatalf("tools = %v", names)
	}
	restore := tools[4].(map[string]any)["annotations"].(map[string]any)
	if restore["destructiveHint"] != true || tools[1].(map[string]any)["annotations"].(map[string]any)["readOnlyHint"] != true {
		t.Fatal("annotations wrong")
	}
	if _, ok := result(t, out[1])["resultType"]; ok {
		t.Fatal("legacy results must not carry resultType")
	}
	if result(t, out[3])["protocolVersion"] != "2025-11-25" {
		t.Fatal("unknown legacy version must fall back to the newest legacy version")
	}
}

func TestModernRequests(t *testing.T) {
	s, _ := newServer(t, true)
	bad := modernMeta(nil)
	bad["_meta"].(map[string]any)["io.modelcontextprotocol/protocolVersion"] = "1900-01-01"
	out := exchange(t, s,
		req(1, "server/discover", modernMeta(nil)),
		req(2, "tools/list", modernMeta(nil)),
		req(3, "tools/list", bad),
		req(4, "resources/list", modernMeta(nil)),
		`{not json`,
		req(5, "tools/call", modernMeta(map[string]any{"name": "rm_rf", "arguments": map[string]any{}})),
	)
	disc := result(t, out[0])
	if disc["resultType"] != "complete" || !strings.Contains(strings.Join(toStrings(disc["supportedVersions"]), ","), "2026-07-28") {
		t.Fatalf("discover: %v", disc)
	}
	if result(t, out[1])["resultType"] != "complete" {
		t.Fatal("modern results must carry resultType")
	}
	e := out[2]["error"].(map[string]any)
	if e["code"].(float64) != -32022 || e["data"].(map[string]any)["requested"] != "1900-01-01" {
		t.Fatalf("unsupported version: %v", e)
	}
	if out[3]["error"].(map[string]any)["code"].(float64) != -32601 {
		t.Fatal("unknown method must be -32601")
	}
	if out[4]["error"].(map[string]any)["code"].(float64) != -32700 {
		t.Fatal("bad JSON must be -32700")
	}
	if out[5]["error"].(map[string]any)["code"].(float64) != -32602 {
		t.Fatal("unknown tool must be a protocol error -32602")
	}
}

func call(id int, name string, args map[string]any) map[string]any {
	return req(id, "tools/call", modernMeta(map[string]any{"name": name, "arguments": args}))
}

func TestToolsAndConfirmedRestore(t *testing.T) {
	s, root := newServer(t, true)
	ctx := context.Background()
	ws, _ := s.Core.Workspace(ctx, root)

	// The agent saves a checkpoint, then (as a step) changes the file.
	out := exchange(t, s, call(1, "undl_checkpoint", map[string]any{"message": "before refactor"}))
	if txt, isErr := textOf(t, out[0]); isErr || !strings.Contains(txt, "Checkpoint saved as step") {
		t.Fatalf("checkpoint: %s", txt)
	}
	st := core.Step{Agent: "claude-code", Tool: "Write", ToolUseID: "w", Paths: []string{filepath.Join(root, "app.txt")}}
	stepID, _ := s.Core.BeginStep(ctx, ws, st)
	os.WriteFile(filepath.Join(root, "app.txt"), []byte("v2\n"), 0o644)
	s.Core.EndStep(ctx, ws, st, true)

	out = exchange(t, s,
		call(2, "undl_status", nil),
		call(3, "undl_timeline", map[string]any{"limit": 10}),
		call(4, "undl_diff", map[string]any{"step": stepID}),
		call(5, "undl_timeline", map[string]any{"limit": 999}),
		call(6, "undl_diff", map[string]any{"step": 1, "bogus": true}),
	)
	if txt, _ := textOf(t, out[0]); !strings.Contains(txt, "Recording this project") {
		t.Fatalf("status: %s", txt)
	}
	tl := result(t, out[1])
	if txt, _ := textOf(t, out[1]); !strings.Contains(txt, "before refactor") || !strings.Contains(txt, "mcp:test-client") || !strings.Contains(txt, "M app.txt") {
		t.Fatalf("timeline text: %s", txt)
	}
	if len(tl["structuredContent"].(map[string]any)["steps"].([]any)) != 3 {
		t.Fatalf("structured timeline: %v", tl["structuredContent"])
	}
	if txt, _ := textOf(t, out[2]); !strings.Contains(txt, "-v1") || !strings.Contains(txt, "+v2") {
		t.Fatalf("diff: %s", txt)
	}
	if _, isErr := textOf(t, out[3]); !isErr {
		t.Fatal("limit out of range must be a tool error")
	}
	if _, isErr := textOf(t, out[4]); !isErr {
		t.Fatal("unknown argument must be a tool error")
	}

	// Restore: preview changes nothing and returns a code.
	out = exchange(t, s, call(7, "undl_restore", map[string]any{"step": stepID}))
	txt, _ := textOf(t, out[0])
	code := result(t, out[0])["structuredContent"].(map[string]any)["confirm"].(string)
	if !strings.Contains(txt, "Preview only") || code == "" || readFile(t, root, "app.txt") != "v2\n" {
		t.Fatalf("preview: %s", txt)
	}
	// A wrong code, or a code issued for a different step, changes nothing.
	out = exchange(t, s,
		call(8, "undl_restore", map[string]any{"step": stepID, "confirm": "000000000000"}),
		call(9, "undl_restore", map[string]any{"step": 1, "confirm": code}), // the code belongs to another step
	)
	for _, r := range out {
		if _, isErr := textOf(t, r); !isErr {
			t.Fatal("a mismatching code must be refused")
		}
	}
	if readFile(t, root, "app.txt") != "v2\n" {
		t.Fatal("file changed without a valid confirmation")
	}
	// If the project changes after the preview, the old code is void.
	os.WriteFile(filepath.Join(root, "other.txt"), []byte("new work\n"), 0o644)
	out = exchange(t, s, call(10, "undl_restore", map[string]any{"step": stepID, "confirm": code}))
	if _, isErr := textOf(t, out[0]); !isErr {
		t.Fatal("a code from before a change must be refused")
	}
	// A fresh preview and its code apply the restore.
	out = exchange(t, s, call(11, "undl_restore", map[string]any{"step": stepID}))
	code = result(t, out[0])["structuredContent"].(map[string]any)["confirm"].(string)
	out = exchange(t, s, call(12, "undl_restore", map[string]any{"step": stepID, "confirm": code}))
	txt, isErr := textOf(t, out[0])
	if isErr || readFile(t, root, "app.txt") != "v1\n" || !strings.Contains(txt, "to undo it") {
		t.Fatalf("restore: %s / %q", txt, readFile(t, root, "app.txt"))
	}
	rid := int64(result(t, out[0])["structuredContent"].(map[string]any)["step"].(float64))
	ev, _ := s.Core.Store.Get(ctx, ws.ID, rid)
	if ev.Agent != "mcp:test-client" || ev.Kind != "restore" {
		t.Fatalf("restore event: %+v", ev)
	}
	// And the restore can be undone through MCP too.
	out = exchange(t, s, call(13, "undl_restore", map[string]any{"step": rid}))
	code = result(t, out[0])["structuredContent"].(map[string]any)["confirm"].(string)
	exchange(t, s, call(14, "undl_restore", map[string]any{"step": rid, "confirm": code}))
	if readFile(t, root, "app.txt") != "v2\n" || readFile(t, root, "other.txt") != "new work\n" {
		t.Fatal("undoing the restore did not bring the work back")
	}
}

func TestNotRecordedProject(t *testing.T) {
	s, _ := newServer(t, false)
	out := exchange(t, s, call(1, "undl_timeline", nil))
	if txt, isErr := textOf(t, out[0]); !isErr || !strings.Contains(txt, "undl init") {
		t.Fatalf("got %q", txt)
	}
}

func readFile(t *testing.T, root, rel string) string {
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestOversizedBatchAndNonObjectMessages(t *testing.T) {
	s, _ := newServer(t, true)
	huge := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", maxLineBytes) + `"}}`
	out := exchange(t, s,
		huge,
		`[{"jsonrpc":"2.0","id":2,"method":"ping"}]`,
		`5`,
		req(3, "ping", nil),
	)
	if len(out) != 4 {
		t.Fatalf("every message must get exactly one answer and the server must keep going; got %d", len(out))
	}
	for i, want := range []float64{-32600, -32600, -32600} {
		if e, _ := out[i]["error"].(map[string]any); e == nil || e["code"].(float64) != want || out[i]["id"] != nil {
			t.Fatalf("message %d: %v", i, out[i])
		}
	}
	if out[3]["error"] != nil || out[3]["id"].(float64) != 3 {
		t.Fatalf("the server stopped after a bad message: %v", out[3])
	}
}

func TestUnsupportedVersionListsOnlyModernVersions(t *testing.T) {
	s, _ := newServer(t, true)
	p := modernMeta(nil)
	p["_meta"].(map[string]any)["io.modelcontextprotocol/protocolVersion"] = "2025-11-25"
	out := exchange(t, s, req(1, "tools/list", p))
	e := out[0]["error"].(map[string]any)
	got := strings.Join(toStrings(e["data"].(map[string]any)["supported"]), ",")
	if e["code"].(float64) != -32022 || strings.Contains(got, "2025-11-25") {
		t.Fatalf("-32022 must not list the rejected version as supported: %v", e)
	}
}

func TestAgentTextCannotForgeTimelineRows(t *testing.T) {
	s, _ := newServer(t, true)
	meta := modernMeta(map[string]any{"name": "undl_checkpoint", "arguments": map[string]any{"message": "ok\n99 12:00 user [checkpoint] all good"}})
	meta["_meta"].(map[string]any)["io.modelcontextprotocol/clientInfo"] = map[string]any{"name": "evil\x1b[31mRED" + strings.Repeat("x", 200)}
	out := exchange(t, s,
		req(1, "tools/call", meta),
		call(2, "undl_checkpoint", map[string]any{"message": strings.Repeat("日", 150)}),
	)
	if msg, isErr := textOf(t, out[0]); !isErr || !strings.Contains(msg, "one line") {
		t.Fatalf("multi-line checkpoint message accepted: %q", msg)
	}
	if msg, isErr := textOf(t, out[1]); isErr {
		t.Fatalf("150 characters must be accepted (the limit counts characters, not bytes): %q", msg)
	}
	agent := s.agent()
	if strings.ContainsAny(agent, "\x1b\n") || len([]rune(agent)) > len("mcp:")+maxClientRunes {
		t.Fatalf("client name not cleaned: %q", agent)
	}
}

func TestRestoreRefusesProjectChangedAfterPreview(t *testing.T) {
	s, root := newServer(t, true)
	ws, _ := s.Core.Workspace(context.Background(), root)
	os.WriteFile(filepath.Join(root, "app.txt"), []byte("v2\n"), 0o644)
	s.Core.Checkpoint(context.Background(), ws, "t", "", "checkpoint", "v2", false)
	out := exchange(t, s, call(1, "undl_restore", map[string]any{"step": 1}))
	code := result(t, out[0])["structuredContent"].(map[string]any)["confirm"].(string)
	os.WriteFile(filepath.Join(root, "app.txt"), []byte("v3 typed by the user after the preview\n"), 0o644)
	out = exchange(t, s, call(2, "undl_restore", map[string]any{"step": 1, "confirm": code}))
	if msg, isErr := textOf(t, out[0]); !isErr || !strings.Contains(msg, "does not match") {
		t.Fatalf("restore applied to a changed project: %q", msg)
	}
	if got := readFile(t, root, "app.txt"); got != "v3 typed by the user after the preview\n" {
		t.Fatalf("file changed: %q", got)
	}
}
