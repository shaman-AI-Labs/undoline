package adapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/shaman-ai-labs/undoline/internal/core"
)

func setup(t *testing.T) (*core.Core, string) {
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
	if _, err := c.Init(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	return c, root
}

func js(v any) []byte { b, _ := json.Marshal(v); return b }

// send parses a payload with an adapter and records it, like `undl hook` does.
func send(t *testing.T, c *core.Core, a Adapter, payload any, args ...string) Event {
	t.Helper()
	ev, err := a.Parse(js(payload), args)
	if err != nil {
		t.Fatal(err)
	}
	if err := Handle(context.Background(), c, ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

type row struct{ agent, kind, tool, status, files, summary string }

func timeline(t *testing.T, c *core.Core, root string) []row {
	t.Helper()
	ws, err := c.Workspace(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	evs, _ := c.Store.Timeline(context.Background(), ws.ID, 100, true)
	var out []row
	for _, e := range evs[1:] { // skip the initial snapshot
		out = append(out, row{e.Agent, e.Kind, e.Tool, e.Status, strings.Join(e.Files, ","), e.Summary})
	}
	return out
}

func get(t *testing.T, name string) Adapter {
	a, ok := Get(name)
	if !ok {
		t.Fatalf("adapter %s missing", name)
	}
	return a
}

func TestRegistry(t *testing.T) {
	if got := strings.Join(Names(), ","); got != "claude-code,codex,copilot,gemini" {
		t.Fatalf("adapters = %s", got)
	}
}

func TestCodexSession(t *testing.T) {
	c, root := setup(t)
	a := get(t, "codex")
	base := func(kv ...any) map[string]any {
		m := map[string]any{"session_id": "thr_1", "transcript_path": nil, "cwd": root, "model": "m", "permission_mode": "default", "turn_id": "turn_1"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	send(t, c, a, base("hook_event_name", "SessionStart", "source", "startup"))
	patch := "*** Begin Patch\n*** Update File: app.txt\n@@\n-v1\n+v2\n*** Add File: docs/new.md\n+hello\n*** End Patch\n"
	in := map[string]any{"command": patch}
	send(t, c, a, base("hook_event_name", "PreToolUse", "tool_name", "apply_patch", "tool_use_id", "call_1", "tool_input", in))
	os.WriteFile(filepath.Join(root, "app.txt"), []byte("v2\n"), 0o644)
	os.MkdirAll(filepath.Join(root, "docs"), 0o755)
	os.WriteFile(filepath.Join(root, "docs/new.md"), []byte("hello\n"), 0o644)
	send(t, c, a, base("hook_event_name", "PostToolUse", "tool_name", "apply_patch", "tool_use_id", "call_1", "tool_input", in, "tool_response", "Success"))
	sh := map[string]any{"command": []any{"bash", "-lc", "echo hi > out.txt"}}
	send(t, c, a, base("hook_event_name", "PreToolUse", "tool_name", "Bash", "tool_use_id", "call_2", "tool_input", sh))
	os.WriteFile(filepath.Join(root, "out.txt"), []byte("hi\n"), 0o644)
	send(t, c, a, base("hook_event_name", "PostToolUse", "tool_name", "Bash", "tool_use_id", "call_2", "tool_input", sh))
	stop := send(t, c, a, base("hook_event_name", "Stop", "stop_hook_active", false, "last_assistant_message", "done"))
	if a.Reply(stop) != "{}" {
		t.Fatal("Codex Stop hooks must answer with a JSON object")
	}
	got := timeline(t, c, root)
	want := []row{
		{"codex", "tool", "apply_patch", "ok", "M app.txt,A docs/new.md", "apply_patch app.txt, docs/new.md"},
		{"codex", "tool", "Bash", "ok", "A out.txt", "Shell: bash -lc echo hi > out.txt"},
	}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("timeline:\n%+v\nwant\n%+v", got, want)
	}
}

func TestPatchFiles(t *testing.T) {
	p := "*** Begin Patch\n*** Update File: a.go\n*** Move to: b.go\n*** Delete File: c.go\r\n*** Add File: d/e.go\n*** Update File: a.go\n*** End Patch"
	if got := strings.Join(PatchFiles(p), ","); got != "a.go,b.go,c.go,d/e.go" {
		t.Fatalf("PatchFiles = %s", got)
	}
	if PatchFiles("not a patch") != nil {
		t.Fatal("no files expected")
	}
}

func TestGeminiSession(t *testing.T) {
	c, root := setup(t)
	a := get(t, "gemini")
	base := func(kv ...any) map[string]any {
		m := map[string]any{"session_id": "g1", "transcript_path": "/home/user/.gemini/t.json", "cwd": root, "timestamp": "2026-12-14T10:00:00Z"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	send(t, c, a, base("hook_event_name", "BeforeAgent", "prompt", "private prompt"))
	in := map[string]any{"file_path": filepath.Join(root, "app.txt"), "old_string": "v1", "new_string": "v2", "instruction": "x"}
	ev := send(t, c, a, base("hook_event_name", "BeforeTool", "tool_name", "replace", "tool_input", in, "original_request_name", "replace"))
	if a.Reply(ev) != "{}" {
		t.Fatal("Gemini hooks must print a JSON object")
	}
	os.WriteFile(filepath.Join(root, "app.txt"), []byte("v2\n"), 0o644)
	send(t, c, a, base("hook_event_name", "AfterTool", "tool_name", "replace", "tool_input", in,
		"tool_response", map[string]any{"llmContent": "ok", "returnDisplay": "ok"}))
	sh := map[string]any{"command": "make deploy TO" + "KEN=" + "abcdef" + "123456", "dir_path": "."} // fake secret, assembled so scanners never see it whole
	send(t, c, a, base("hook_event_name", "BeforeTool", "tool_name", "run_shell_command", "tool_input", sh))
	send(t, c, a, base("hook_event_name", "AfterTool", "tool_name", "run_shell_command", "tool_input", sh,
		"tool_response", map[string]any{"llmContent": "", "error": "exit 2"}))
	send(t, c, a, base("hook_event_name", "AfterTool", "tool_name", "read_file", "tool_input", map[string]any{"file_path": "app.txt"}))
	send(t, c, a, base("hook_event_name", "AfterAgent", "prompt", "p", "prompt_response", "r", "stop_hook_active", false))
	send(t, c, a, base("hook_event_name", "BeforeModel", "llm_request", map[string]any{}))
	got := timeline(t, c, root)
	if len(got) != 3 || got[0].files != "M app.txt" || got[0].status != "ok" || got[1].status != "failed" ||
		!strings.Contains(got[1].summary, "TOKEN=[REDACTED]") || got[2].tool != "read_file" {
		t.Fatalf("timeline: %+v", got)
	}
}

func TestCopilotSession(t *testing.T) {
	c, root := setup(t)
	a := get(t, "copilot")
	send(t, c, a, map[string]any{"sessionId": "c1", "timestamp": 1704614400000, "cwd": root, "source": "new"}, "sessionStart")
	// toolArgs as a JSON string (allowed by the docs' loose typing) for edit …
	editArgs := `{"path":"app.txt","old_str":"v1","new_str":"v2"}`
	send(t, c, a, map[string]any{"timestamp": 1, "cwd": root, "toolName": "edit", "toolArgs": editArgs}, "preToolUse")
	os.WriteFile(filepath.Join(root, "app.txt"), []byte("v2\n"), 0o644)
	send(t, c, a, map[string]any{"timestamp": 2, "cwd": root, "toolName": "edit", "toolArgs": editArgs,
		"toolResult": map[string]any{"resultType": "success", "textResultForLlm": "ok"}}, "postToolUse")
	// … and as an object for bash.
	sh := map[string]any{"command": "rm -f gone.txt && echo x > new.txt"}
	send(t, c, a, map[string]any{"timestamp": 3, "cwd": root, "toolName": "bash", "toolArgs": sh}, "preToolUse")
	os.WriteFile(filepath.Join(root, "new.txt"), []byte("x\n"), 0o644)
	send(t, c, a, map[string]any{"timestamp": 4, "cwd": root, "toolName": "bash", "toolArgs": sh, "error": "boom"}, "postToolUseFailure")
	send(t, c, a, map[string]any{"timestamp": 5, "cwd": root, "toolName": "view", "toolArgs": map[string]any{"path": "app.txt"}}, "postToolUse")
	send(t, c, a, map[string]any{"timestamp": 6, "cwd": root}, "agentStop")
	send(t, c, a, map[string]any{"timestamp": 7, "cwd": root}, "notification")
	got := timeline(t, c, root)
	if len(got) != 3 || got[0].files != "M app.txt" || got[0].summary != "edit app.txt" ||
		got[1].status != "failed" || got[1].files != "A new.txt" || got[2].tool != "view" {
		t.Fatalf("timeline: %+v", got)
	}
}

func TestClaudeSettingsReadByCopilotAreLabelledAndDeduplicated(t *testing.T) {
	c, root := setup(t)
	cl := get(t, "claude-code")
	// Copilot in snake_case (PascalCase event names) running hooks from .claude/settings.local.json.
	p := func(ev string) map[string]any {
		return map[string]any{"hook_event_name": ev, "session_id": "c", "timestamp": "2026-12-14T10:00:00Z", "cwd": root,
			"tool_name": "Write", "tool_input": map[string]any{"file_path": "app.txt", "content": "v2"}}
	}
	send(t, c, cl, p("PreToolUse"))
	os.WriteFile(filepath.Join(root, "app.txt"), []byte("v2\n"), 0o644)
	send(t, c, cl, p("PostToolUse"))
	got := timeline(t, c, root)
	if len(got) != 1 || got[0].agent != "copilot" || got[0].files != "M app.txt" {
		t.Fatalf("want one copilot step, got %+v", got)
	}
	// With Copilot's own hooks installed, the copies from Claude's settings are skipped.
	if _, err := get(t, "copilot").Install(root, "/usr/local/bin/undl hook copilot"); err != nil {
		t.Fatal(err)
	}
	send(t, c, cl, p("PreToolUse"))
	send(t, c, cl, p("PostToolUse"))
	if n := len(timeline(t, c, root)); n != 1 {
		t.Fatalf("duplicate recorded: %d steps", n)
	}
}

func TestInstallUninstallEveryAdapter(t *testing.T) {
	user := map[string]string{
		"claude-code": `{"permissions":{"allow":["Bash(ls)"]},"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"my-guard.sh"}]}]}}`,
		"codex":       `{"hooks":{"PostToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"lint.sh","timeout":10}]}]}}`,
		"gemini":      `{"theme":"dark","hooks":{"BeforeTool":[{"matcher":"write_file","hooks":[{"name":"guard","type":"command","command":"g.sh"}]}]}}`,
	}
	files := map[string]string{"claude-code": ".claude/settings.local.json", "codex": ".codex/hooks.json", "gemini": ".gemini/settings.json", "copilot": ".github/hooks/undoline.json"}
	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			a := get(t, name)
			path := filepath.Join(ws, files[name])
			if u := user[name]; u != "" {
				os.MkdirAll(filepath.Dir(path), 0o755)
				os.WriteFile(path, []byte(u), 0o644)
			}
			cmd, err := HookCommand("/opt/undl dir/undl", name, "/data dir")
			if runtime.GOOS == "windows" {
				cmd, err = HookCommand(`C:\Tools\undl.exe`, name, `C:\Data\undl`)
			}
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ { // idempotent
				res, err := a.Install(ws, cmd)
				if err != nil {
					t.Fatal(err)
				}
				if res.File != path || len(res.Notes) == 0 {
					t.Fatalf("install result %+v", res)
				}
			}
			if !a.IsInstalled(ws) {
				t.Fatal("not installed")
			}
			b, _ := os.ReadFile(path)
			if n := strings.Count(string(b), "hook "+name); n == 0 || (name != "copilot" && n != len(mustEvents(t, b))) {
				t.Fatalf("%d undl entries after two installs:\n%s", n, b)
			}
			want := `'/opt/undl dir/undl' hook ` + name + ` --data-dir '/data dir'`
			if runtime.GOOS == "windows" {
				want = `C:/Tools/undl.exe hook ` + name + ` --data-dir C:/Data/undl`
			}
			if !strings.Contains(string(b), want) {
				t.Fatalf("command not quoted: %s", b)
			}
			removed, err := a.Uninstall(ws)
			if err != nil || !removed {
				t.Fatal("uninstall", err)
			}
			if a.IsInstalled(ws) {
				t.Fatal("still installed")
			}
			if u := user[name]; u != "" {
				var after, orig any
				b, _ := os.ReadFile(path)
				json.Unmarshal(b, &after)
				json.Unmarshal([]byte(u), &orig)
				if string(js(after)) != string(js(orig)) {
					t.Fatalf("user settings not restored:\n got %s\nwant %s", js(after), js(orig))
				}
			} else if _, err := os.Stat(path); name == "copilot" && err == nil {
				t.Fatal("Undoline's own Copilot file should be removed")
			}
		})
	}
}

func mustEvents(t *testing.T, b []byte) map[string]any {
	var s struct{ Hooks map[string]any }
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	for k, v := range s.Hooks {
		if strings.Contains(string(js(v)), "undl") {
			out[k] = v
		}
	}
	return out
}

func TestCopilotRefusesForeignFile(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, ".github/hooks/undoline.json")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(`{"version":1,"hooks":{}}`), 0o644)
	if _, err := get(t, "copilot").Install(ws, "undl hook copilot"); err == nil {
		t.Fatal("must not overwrite a file Undoline did not write")
	}
}

func TestBrokenSettingsAreNotOverwritten(t *testing.T) {
	for _, name := range []string{"claude-code", "codex", "gemini"} {
		ws := t.TempDir()
		a := get(t, name)
		res, _ := a.Install(t.TempDir(), "x")
		rel, _ := filepath.Rel(filepath.Dir(filepath.Dir(res.File)), res.File)
		path := filepath.Join(ws, rel)
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, []byte("{broken"), 0o644)
		if _, err := a.Install(ws, "undl hook "+name); err == nil {
			t.Fatalf("%s: broken settings overwritten", name)
		}
	}
}

func TestOutsideWorkspaceAndUnregistered(t *testing.T) {
	c, root := setup(t)
	a := get(t, "claude-code")
	in := map[string]any{"file_path": filepath.Join(t.TempDir(), "x.txt")} // absolute on every system
	send(t, c, a, map[string]any{"hook_event_name": "PreToolUse", "cwd": root, "session_id": "s", "tool_name": "Write", "tool_use_id": "o", "tool_input": in})
	send(t, c, a, map[string]any{"hook_event_name": "PostToolUse", "cwd": root, "session_id": "s", "tool_name": "Write", "tool_use_id": "o", "tool_input": in})
	got := timeline(t, c, root)
	if len(got) != 1 || !strings.Contains(got[0].summary, "outside the workspace") {
		t.Fatalf("%+v", got)
	}
	other := t.TempDir()
	send(t, c, a, map[string]any{"hook_event_name": "PreToolUse", "cwd": other, "tool_name": "Bash", "tool_use_id": "u", "tool_input": map[string]any{"command": "ls"}})
	if ws, _ := c.Store.Workspaces(context.Background()); len(ws) != 1 {
		t.Fatal("hooks must not register workspaces")
	}
}

// Regression (found by CI on macOS, where /var is a symlink to /private/var): an agent that reaches the
// project through a symlinked path must still have its file changes recorded.
func TestProjectReachedThroughSymlink(t *testing.T) {
	t.Setenv("UNDL_DATA_DIR", filepath.Join(t.TempDir(), "data"))
	t.Setenv("UNDL_MIN_FREE_MB", "1")
	c, err := core.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	base := t.TempDir()
	real := filepath.Join(base, "real")
	os.MkdirAll(real, 0o755)
	os.WriteFile(filepath.Join(real, "app.txt"), []byte("v1\n"), 0o644)
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("symlinks not available:", err)
	}
	if _, err := c.Init(context.Background(), link); err != nil {
		t.Fatal(err)
	}
	a := get(t, "claude-code")
	for _, f := range []string{"app.txt", "new/created.txt"} {
		in := map[string]any{"file_path": filepath.Join(link, f)}
		send(t, c, a, map[string]any{"hook_event_name": "PreToolUse", "cwd": link, "tool_name": "Write", "tool_use_id": f, "tool_input": in})
		os.MkdirAll(filepath.Dir(filepath.Join(real, f)), 0o755)
		os.WriteFile(filepath.Join(real, f), []byte("v2\n"), 0o644)
		send(t, c, a, map[string]any{"hook_event_name": "PostToolUse", "cwd": link, "tool_name": "Write", "tool_use_id": f, "tool_input": in})
	}
	got := timeline(t, c, link)
	if len(got) != 2 || got[0].files != "M app.txt" || got[1].files != "A new/created.txt" || strings.Contains(got[0].summary, "outside") {
		t.Fatalf("symlinked project not recorded: %+v", got)
	}
}

// Undoline's own MCP tools record their own steps; the hooks must not add a second entry for them.
func TestUndolineToolsAreNotRecordedTwice(t *testing.T) {
	c, root := setup(t)
	for _, name := range []string{"mcp__undoline__undl_restore", "mcp_undoline_undl_checkpoint"} {
		if !IsUndolineTool(name) {
			t.Fatalf("%s not recognised", name)
		}
		send(t, c, get(t, "claude-code"), map[string]any{"hook_event_name": "PreToolUse", "cwd": root, "tool_name": name, "tool_use_id": name, "tool_input": map[string]any{"step": 1}})
		send(t, c, get(t, "claude-code"), map[string]any{"hook_event_name": "PostToolUse", "cwd": root, "tool_name": name, "tool_use_id": name, "tool_input": map[string]any{"step": 1}})
	}
	if IsUndolineTool("mcp__other__restore") || IsUndolineTool("Bash") {
		t.Fatal("false positive")
	}
	if got := timeline(t, c, root); len(got) != 0 {
		t.Fatalf("hook recorded Undoline's own tools: %+v", got)
	}
}

// On Windows the hook command must run the same way in PowerShell, cmd and Git Bash, so it never contains
// quotes or backslashes, and a path with spaces is written in its short form (or refused).
func TestHookCommandOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	dir := filepath.Join(t.TempDir(), "folder with spaces")
	os.MkdirAll(dir, 0o755)
	exe := filepath.Join(dir, "undl.exe")
	os.WriteFile(exe, []byte("x"), 0o755)
	cmd, err := HookCommand(exe, "codex", "")
	if err != nil {
		t.Skip("8.3 short names are disabled on this volume:", err)
	}
	if strings.ContainsAny(cmd, "\\'\"") {
		t.Fatalf("command contains quotes or backslashes: %q", cmd)
	}
	if strings.Contains(cmd, "with spaces") {
		t.Fatalf("spaces not replaced by the short path: %q", cmd)
	}
	if _, err := HookCommand(`C:\Tools\undl&calc.exe`, "codex", ""); err == nil {
		t.Fatal("a path with shell metacharacters must be refused")
	}
}

// A file whose name starts with two dots is inside the project and must be recorded; a path that leaves the
// project must be flagged, on every system (Windows writes "..\\" instead of "../").
func TestDotDotNamesAndOutsidePaths(t *testing.T) {
	c, root := setup(t)
	a := get(t, "claude-code")
	inside := map[string]any{"file_path": filepath.Join(root, "..notes.txt")}
	send(t, c, a, map[string]any{"hook_event_name": "PreToolUse", "cwd": root, "session_id": "s", "tool_name": "Write", "tool_use_id": "d", "tool_input": inside})
	os.WriteFile(filepath.Join(root, "..notes.txt"), []byte("x\n"), 0o644)
	send(t, c, a, map[string]any{"hook_event_name": "PostToolUse", "cwd": root, "session_id": "s", "tool_name": "Write", "tool_use_id": "d", "tool_input": inside})
	outside := map[string]any{"file_path": filepath.Join(root, "..", "elsewhere.txt")}
	send(t, c, a, map[string]any{"hook_event_name": "PreToolUse", "cwd": root, "session_id": "s", "tool_name": "Write", "tool_use_id": "o", "tool_input": outside})
	send(t, c, a, map[string]any{"hook_event_name": "PostToolUse", "cwd": root, "session_id": "s", "tool_name": "Write", "tool_use_id": "o", "tool_input": outside})
	got := timeline(t, c, root)
	if len(got) != 2 || got[0].files != "A ..notes.txt" || strings.Contains(got[0].summary, "outside") {
		t.Fatalf("file named ..notes.txt not recorded as inside: %+v", got)
	}
	if !strings.Contains(got[1].summary, "outside the workspace") {
		t.Fatalf("path leaving the project not flagged: %+v", got[1])
	}
}

func TestSettingsFileKeepsUserContentAndFormat(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, ".claude", "settings.local.json")
	os.MkdirAll(filepath.Dir(path), 0o755)
	user := "{\n  \"zeta\": 1,\n  \"permissions\": {\"allow\": [\"Bash(npm test && echo <ok>)\"]},\n  \"big\": 12345678901234567890,\n" +
		"  \"hooks\": {\"Stop\": [{\"hooks\": []}], \"Notification\": [{\"matcher\": \"x\", \"hooks\": [{\"type\": \"command\", \"command\": \"notify-send hi\"}]}]},\n  \"alpha\": true\n}\n"
	os.WriteFile(path, []byte(user), 0o644)
	a := get(t, "claude-code")
	if _, err := a.Install(ws, "undl hook claude-code"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	s := string(b)
	for _, want := range []string{`"Bash(npm test && echo <ok>)"`, "12345678901234567890", "notify-send hi"} {
		if !strings.Contains(s, want) {
			t.Fatalf("install changed user content (%s):\n%s", want, s)
		}
	}
	if !(strings.Index(s, `"zeta"`) < strings.Index(s, `"permissions"`) && strings.Index(s, `"hooks"`) < strings.Index(s, `"alpha"`)) {
		t.Fatalf("key order changed:\n%s", s)
	}
	if _, err := a.Uninstall(ws); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(path)
	if strings.Contains(string(b), "null") || !strings.Contains(string(b), `"Stop": [`) || strings.Contains(string(b), "undl hook") {
		t.Fatalf("uninstall damaged the user's hooks:\n%s", b)
	}
}

func TestBackupKeepsTheOriginal(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, ".gemini", "settings.json")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(`{"theme":"dark"}`), 0o644)
	a := get(t, "gemini")
	var backups []string
	for i := 0; i < 3; i++ {
		res, err := a.Install(ws, "undl hook gemini")
		if err != nil {
			t.Fatal(err)
		}
		backups = append(backups, res.Backup)
	}
	if backups[0] == "" || backups[0] != backups[2] {
		t.Fatalf("backups = %v", backups)
	}
	if b, _ := os.ReadFile(backups[0]); string(b) != `{"theme":"dark"}` {
		t.Fatalf("backup no longer holds the original: %s", b)
	}
}

func TestSettingsAreNeverWrittenThroughLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symbolic links needs extra rights on Windows")
	}
	outside := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(outside, []byte("precious\n"), 0o644)
	a := get(t, "claude-code")

	// A planted temporary file that links outside the project.
	ws := t.TempDir()
	os.MkdirAll(filepath.Join(ws, ".claude"), 0o755)
	os.Symlink(outside, filepath.Join(ws, ".claude", "settings.local.json.undl-tmp"))
	if _, err := a.Install(ws, "undl hook claude-code"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(outside); string(b) != "precious\n" {
		t.Fatal("a file outside the project was overwritten")
	}
	if fi, _ := os.Lstat(filepath.Join(ws, ".claude", "settings.local.json")); fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("settings became a link")
	}

	// The settings file, or its folder, is itself a link.
	for _, link := range []string{".claude/settings.local.json", ".claude"} {
		ws := t.TempDir()
		target := outside
		if link == ".claude" {
			target = t.TempDir()
		} else {
			os.MkdirAll(filepath.Join(ws, ".claude"), 0o755)
		}
		os.Symlink(target, filepath.Join(ws, filepath.FromSlash(link)))
		if _, err := a.Install(ws, "undl hook claude-code"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("%s: install through a link was not refused: %v", link, err)
		}
	}
	if b, _ := os.ReadFile(outside); string(b) != "precious\n" {
		t.Fatal("a file outside the project was overwritten")
	}

	// Copilot's uninstall must not delete through a linked .github folder.
	ws = t.TempDir()
	elsewhere := t.TempDir()
	os.MkdirAll(filepath.Join(elsewhere, "hooks"), 0o755)
	foreign := filepath.Join(elsewhere, "hooks", "undoline.json")
	os.WriteFile(foreign, []byte(`{"hooks":{"x":[{"bash":"undl hook copilot x"}]}}`), 0o644)
	os.Symlink(elsewhere, filepath.Join(ws, ".github"))
	if _, err := get(t, "copilot").Uninstall(ws); err == nil {
		t.Fatal("uninstall through a link was not refused")
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatal("a file outside the project was deleted")
	}
}
