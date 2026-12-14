package main_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// jsonPath escapes a path for use inside a JSON string (Windows paths contain backslashes).
func jsonPath(p string) string {
	b, _ := json.Marshal(p)
	return string(b[1 : len(b)-1])
}

type cli struct {
	t    *testing.T
	bin  string
	data string
	dir  string
}

func newCLI(t *testing.T) *cli {
	t.Helper()
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "undl")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	dir := filepath.Join(tmp, "project")
	os.MkdirAll(dir, 0o755)
	return &cli{t: t, bin: bin, data: filepath.Join(tmp, "data"), dir: dir}
}

func (c *cli) run(stdin string, args ...string) (string, int) {
	c.t.Helper()
	cmd := exec.Command(c.bin, args...)
	cmd.Dir = c.dir
	cmd.Env = append(os.Environ(), "UNDL_DATA_DIR="+c.data, "UNDL_MIN_FREE_MB=1")
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		c.t.Fatal(err)
	}
	return string(out), code
}

func (c *cli) ok(args ...string) string {
	c.t.Helper()
	out, code := c.run("", args...)
	if code != 0 {
		c.t.Fatalf("undl %v exited %d:\n%s", args, code, out)
	}
	return out
}

func (c *cli) hook(event, tool, id string, input map[string]any) {
	c.t.Helper()
	b, _ := json.Marshal(map[string]any{"session_id": "s", "cwd": c.dir, "hook_event_name": event, "tool_name": tool,
		"tool_use_id": id, "tool_input": input})
	out, code := c.run(string(b), "hook", "claude-code")
	if code != 0 || out != "" {
		c.t.Fatalf("hook must exit 0 silently, got %d %q", code, out)
	}
}

func (c *cli) file(rel string) string {
	b, err := os.ReadFile(filepath.Join(c.dir, rel))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

type step struct {
	ID      int64
	Kind    string
	Tool    string
	Summary string
	Files   []string
	Status  string
}

func (c *cli) timeline() []step {
	c.t.Helper()
	var s []step
	if err := json.Unmarshal([]byte(c.ok("timeline", "--json", "-n", "100")), &s); err != nil {
		c.t.Fatal(err)
	}
	return s
}

func TestClaudeCodeFlow(t *testing.T) {
	c := newCLI(t)
	os.WriteFile(filepath.Join(c.dir, "notes.md"), []byte("v1\n"), 0o644)

	out := c.ok("install", "claude-code")
	if !strings.Contains(out, "Claude Code is now recorded") {
		t.Fatal(out)
	}
	if !strings.Contains(c.ok("status"), "Claude Code") {
		t.Fatal("status does not show the hooks")
	}
	in := map[string]any{"file_path": filepath.Join(c.dir, "notes.md"), "content": "v2\n"}
	c.hook("PreToolUse", "Write", "w1", in)
	os.WriteFile(filepath.Join(c.dir, "notes.md"), []byte("v2\n"), 0o644)
	c.hook("PostToolUse", "Write", "w1", in)

	steps := c.timeline()
	last := steps[len(steps)-1]
	if last.Tool != "Write" || last.Status != "ok" || strings.Join(last.Files, ",") != "M notes.md" {
		t.Fatalf("unexpected last step %+v", last)
	}
	if d := c.ok("diff", fmt.Sprint(last.ID)); !strings.Contains(d, "-v1") || !strings.Contains(d, "+v2") {
		t.Fatalf("diff: %s", d)
	}
	plan := c.ok("restore", fmt.Sprint(last.ID))
	if !strings.Contains(plan, "revert") || c.file("notes.md") != "v2\n" {
		t.Fatalf("plan must not change files: %s", plan)
	}
	res := c.ok("restore", fmt.Sprint(last.ID), "--yes")
	if c.file("notes.md") != "v1\n" || !strings.Contains(res, "To undo this restore") {
		t.Fatalf("restore: %s / %q", res, c.file("notes.md"))
	}
	if out, code := c.run("", "restore", "999"); code == 0 {
		t.Fatalf("unknown step must fail: %s", out)
	}
	if !strings.Contains(c.ok("uninstall", "claude-code"), "Removed") {
		t.Fatal("uninstall")
	}
}

func TestHookNeverFails(t *testing.T) {
	c := newCLI(t)
	for _, in := range []string{"", "not json", `{"hook_event_name":"PreToolUse"}`, strings.Repeat("x", 1<<20)} {
		out, code := c.run(in, "hook", "claude-code")
		if code != 0 || out != "" {
			t.Fatalf("hook with input %.20q: code %d, output %q", in, code, out)
		}
	}
}

func TestRunAnyAgent(t *testing.T) {
	c := newCLI(t)
	os.WriteFile(filepath.Join(c.dir, "keep.txt"), []byte("original\n"), 0o644)
	agent := []string{"sh", "-c", "echo one > a.txt; sleep 0.6; echo two >> a.txt; echo changed > keep.txt; exit 3"}
	if runtime.GOOS == "windows" {
		agent = []string{"powershell", "-NoProfile", "-Command",
			"Set-Content a.txt one; Start-Sleep -Milliseconds 600; Add-Content a.txt two; Set-Content keep.txt changed; exit 3"}
	}
	start := time.Now()
	out, code := c.run("", append([]string{"run", "--interval", "200ms", "--"}, agent...)...)
	if code != 3 {
		t.Fatalf("exit code not passed through: %d\n%s", code, out)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("run took too long")
	}
	steps := c.timeline()
	var kinds []string
	changes := 0
	for _, s := range steps {
		kinds = append(kinds, s.Kind)
		if s.Kind == "change" {
			changes++
		}
	}
	if kinds[0] != "checkpoint" || kinds[1] != "run-start" || kinds[len(kinds)-1] != "run-end" || changes < 2 {
		t.Fatalf("want init, run-start, ≥2 changes, run-end; got %v", kinds)
	}
	// Undo everything the agent did: restore to the state before the first change.
	c.ok("restore", fmt.Sprint(steps[1].ID), "--after", "--yes")
	if c.file("keep.txt") != "original\n" || c.file("a.txt") != "<missing>" {
		t.Fatalf("run not undone: keep=%q a=%q", c.file("keep.txt"), c.file("a.txt"))
	}
}

func TestUsageErrors(t *testing.T) {
	c := newCLI(t)
	if _, code := c.run(""); code != 2 {
		t.Fatal("no args must exit 2")
	}
	if out, code := c.run("", "timeline"); code != 1 || !strings.Contains(out, "undl init") {
		t.Fatalf("timeline outside a workspace: %d %s", code, out)
	}
	if out, code := c.run("", "install", "cursor"); code != 1 || !strings.Contains(out, "undl run") {
		t.Fatalf("unknown agent: %d %s", code, out)
	}
}

// Every adapter end to end through the binary. The hook runs with an empty environment (as Gemini CLI's
// sanitised one), so it must find the data directory from the --data-dir in the installed command.
func TestEveryAgentThroughTheBinary(t *testing.T) {
	type agent struct {
		name, file, pre, post string
		args                  []string
	}
	agents := []agent{
		{"claude-code", ".claude/settings.local.json",
			`{"hook_event_name":"PreToolUse","session_id":"s","cwd":"%s","tool_name":"Write","tool_use_id":"t","tool_input":{"file_path":"notes.md"}}`,
			`{"hook_event_name":"PostToolUse","session_id":"s","cwd":"%s","tool_name":"Write","tool_use_id":"t","tool_input":{"file_path":"notes.md"}}`, nil},
		{"codex", ".codex/hooks.json",
			`{"hook_event_name":"PreToolUse","session_id":"s","cwd":"%s","tool_name":"apply_patch","tool_use_id":"t","tool_input":{"command":"*** Begin Patch\n*** Update File: notes.md\n*** End Patch"}}`,
			`{"hook_event_name":"PostToolUse","session_id":"s","cwd":"%s","tool_name":"apply_patch","tool_use_id":"t","tool_input":{"command":"*** Begin Patch\n*** Update File: notes.md\n*** End Patch"}}`, nil},
		{"gemini", ".gemini/settings.json",
			`{"hook_event_name":"BeforeTool","session_id":"s","cwd":"%s","tool_name":"write_file","tool_input":{"file_path":"notes.md","content":"v2"}}`,
			`{"hook_event_name":"AfterTool","session_id":"s","cwd":"%s","tool_name":"write_file","tool_input":{"file_path":"notes.md","content":"v2"},"tool_response":{"llmContent":"ok"}}`, nil},
		{"copilot", ".github/hooks/undoline.json",
			`{"timestamp":1,"cwd":"%s","toolName":"create","toolArgs":{"path":"notes.md"}}`,
			`{"timestamp":2,"cwd":"%s","toolName":"create","toolArgs":{"path":"notes.md"}}`, []string{"preToolUse", "postToolUse"}},
	}
	for _, ag := range agents {
		t.Run(ag.name, func(t *testing.T) {
			c := newCLI(t)
			os.WriteFile(filepath.Join(c.dir, "notes.md"), []byte("v1\n"), 0o644)
			out := c.ok("install", ag.name)
			if !strings.Contains(out, "is now recorded") {
				t.Fatal(out)
			}
			// Find the exact command the agent would run.
			b, err := os.ReadFile(filepath.Join(c.dir, ag.file))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(b), "--data-dir") {
				t.Fatalf("data dir missing from hook command: %s", b)
			}
			hook := func(payload, event string) string {
				args := []string{"hook", ag.name, "--data-dir", c.data}
				if event != "" {
					args = append(args, event)
				}
				cmd := exec.Command(c.bin, args...)
				cmd.Dir = c.dir
				cmd.Env = []string{} // sanitised environment
				if runtime.GOOS == "windows" {
					cmd.Env = []string{"SystemRoot=" + os.Getenv("SystemRoot")} // Windows programs need it to start
				}
				cmd.Stdin = strings.NewReader(fmt.Sprintf(payload, jsonPath(c.dir)))
				o, err := cmd.Output()
				if err != nil {
					t.Fatalf("hook failed: %v", err)
				}
				return string(o)
			}
			ev := func(i int) string {
				if ag.args == nil {
					return ""
				}
				return ag.args[i]
			}
			reply := hook(ag.pre, ev(0))
			if (ag.name == "gemini") != (reply == "{}") || (ag.name != "gemini" && reply != "") {
				t.Fatalf("unexpected hook output %q", reply)
			}
			os.WriteFile(filepath.Join(c.dir, "notes.md"), []byte("v2\n"), 0o644)
			hook(ag.post, ev(1))
			steps := c.timeline()
			last := steps[len(steps)-1]
			if strings.Join(last.Files, ",") != "M notes.md" || last.Status != "ok" {
				t.Fatalf("last step %+v", last)
			}
			if !strings.Contains(c.ok("status"), "Hooks:") {
				t.Fatal("status")
			}
			c.ok("restore", fmt.Sprint(last.ID), "--yes")
			if c.file("notes.md") != "v1\n" {
				t.Fatal("not restored")
			}
			// Restoring to the very first snapshot (before the install) must keep the hooks.
			c.ok("restore", "1", "--yes")
			if _, err := os.Stat(filepath.Join(c.dir, ag.file)); err != nil {
				t.Fatalf("restore removed the %s hooks: %v", ag.name, err)
			}
			if !strings.Contains(c.ok("uninstall", ag.name), "Removed") {
				t.Fatal("uninstall")
			}
		})
	}
}
