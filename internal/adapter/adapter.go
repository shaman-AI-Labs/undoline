// Package adapter translates each AI agent's hook events into Undoline steps.
//
// Every adapter only observes: hooks never print a decision, never exit non-zero and give up on their own
// deadline, so Undoline cannot block, stall or change what an agent does.
package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/shaman-ai-labs/undoline/internal/core"
	"github.com/shaman-ai-labs/undoline/internal/datadir"
	"github.com/shaman-ai-labs/undoline/internal/redact"
	"github.com/shaman-ai-labs/undoline/internal/store"
)

// Phase is where in an agent's loop an event happens.
type Phase int

const (
	Ignore       Phase = iota
	SessionStart       // a session starts or resumes
	Prompt             // the user sent a prompt
	Pre                // a tool is about to run
	Post               // a tool finished
	PostFail           // a tool failed
	Stop               // the agent finished a turn
)

// Event is an agent-neutral hook event.
type Event struct {
	Phase     Phase
	Agent     string // shown in the timeline, e.g. "codex" or "claude-code/helper"
	Session   string
	Cwd       string
	Tool      string
	ToolUseID string   // pairs a Pre with its Post; synthesised when the agent sends none
	ReadOnly  bool     // the tool cannot change files: no snapshots
	Paths     []string // files a Post needs to rescan; nil = whole workspace
	Summary   string
	Input     string // redacted
	// DuplicateOf names an agent whose own Undoline hooks make this event redundant (some agents also
	// run hooks from other agents' settings files).
	DuplicateOf string
}

// Adapter is one agent's hook integration.
type Adapter interface {
	Name() string
	Title() string // human name, e.g. "OpenAI Codex CLI"
	// Parse turns hook input into an event. args are the extra command-line words after `undl hook <name>`.
	Parse(raw []byte, args []string) (Event, error)
	// Reply is what the hook prints on stdout (some agents require a JSON object; most accept nothing).
	Reply(ev Event) string
	// Install adds Undoline's hooks to the project's configuration for this agent; returns the files written.
	Install(wsRoot, hookCmd string) (Installed, error)
	Uninstall(wsRoot string) (bool, error)
	IsInstalled(wsRoot string) bool
}

// Installed reports what an install changed.
type Installed struct {
	File   string
	Backup string   // "" when the file is new
	Notes  []string // steps the user still has to take (for example, trusting the hooks)
}

var registry = map[string]Adapter{}

func register(a Adapter) { registry[a.Name()] = a }

// Get returns an adapter by name.
func Get(name string) (Adapter, bool) {
	a, ok := registry[name]
	return a, ok
}

// Names lists the available adapters.
func Names() []string {
	var n []string
	for k := range registry {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

// HookCommand is the command line an agent runs, e.g. `'/path/undl' hook codex --data-dir '/x'`.
// The data directory is written into the command because some agents run hooks with a cleaned environment.
// On Windows, where agents may run the command through PowerShell, cmd or Git Bash, the paths are written
// without any quoting (see commandPath), which all three read the same way.
func HookCommand(exe, agent, dataDir string, extra ...string) (string, error) {
	e, err := commandPath(exe)
	if err != nil {
		return "", err
	}
	parts := []string{e, "hook", agent}
	if dataDir != "" {
		d, err := commandPath(dataDir)
		if err != nil {
			return "", err
		}
		parts = append(parts, "--data-dir", d)
	}
	return strings.Join(append(parts, extra...), " "), nil
}

func isOurCommand(cmd, agent string) bool {
	return strings.Contains(cmd, "undl") && strings.Contains(cmd, " hook "+agent)
}

// Handle records an event. Events from folders that are not Undoline workspaces are ignored.
func Handle(ctx context.Context, c *core.Core, ev Event) error {
	if ev.Phase == Ignore {
		return nil
	}
	cwd := ev.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	ws, err := c.Workspace(ctx, cwd)
	if err == core.ErrNotInitialized {
		return nil
	}
	if err != nil {
		return err
	}
	if ev.DuplicateOf != "" {
		if other, ok := Get(ev.DuplicateOf); ok && other.IsInstalled(ws.Root) {
			return nil
		}
	}
	if IsUndolineTool(ev.Tool) {
		if ev.Phase == Pre || ev.Phase == Post || ev.Phase == PostFail {
			return nil // the MCP tool records its own step
		}
	}
	relativise(&ev, ws)
	st := core.Step{Agent: ev.Agent, Session: ev.Session, Tool: ev.Tool, ToolUseID: ev.ToolUseID,
		Summary: ev.Summary, Input: ev.Input, Paths: ev.Paths}
	switch ev.Phase {
	case SessionStart:
		_, err = c.Checkpoint(ctx, ws, ev.Agent, ev.Session, "external-change", "changes made outside the agent (found at session start)", true)
	case Prompt:
		_, err = c.Checkpoint(ctx, ws, ev.Agent, ev.Session, "external-change", "changes made outside the agent (found before a prompt)", true)
	case Stop:
		_, err = c.Checkpoint(ctx, ws, ev.Agent, ev.Session, "external-change", "changes not tied to a tool call (found at end of turn)", true)
	case Pre:
		if !ev.ReadOnly {
			_, err = c.BeginStep(ctx, ws, st)
		}
	case Post, PostFail:
		if ev.ReadOnly {
			return c.RecordReadOnly(ctx, ws, st, ev.Phase == Post)
		}
		err = c.EndStep(ctx, ws, st, ev.Phase == Post)
	}
	return err
}

// ---------------------------------------------------------------- helpers shared by adapters

// IsUndolineTool reports whether a tool name is one of Undoline's own MCP tools (as each agent names them,
// e.g. mcp__undoline__undl_restore or mcp_undoline_undl_restore). Those tools record their own steps, so
// hooks treat them as read-only to avoid a second, redundant entry.
func IsUndolineTool(name string) bool {
	n := strings.ToLower(name)
	return strings.Contains(n, "undoline") && strings.Contains(n, "undl_")
}

// fileStep fills an event for a tool that changes the given files (relative to cwd, or absolute).
// The summary is finalised by relativise once the workspace is known.
func fileStep(ev *Event, files []string) {
	var abs []string
	for _, f := range files {
		if f == "" {
			continue
		}
		if !filepath.IsAbs(f) && ev.Cwd != "" {
			f = filepath.Join(ev.Cwd, f)
		}
		abs = append(abs, filepath.Clean(f))
	}
	ev.Summary = ev.Tool
	if len(abs) > 0 {
		ev.Paths = abs
	}
}

// shellStep fills an event for a shell command: the whole workspace is rescanned afterwards.
func shellStep(ev *Event, cmd string) {
	cmd = redact.String(cmd)
	first := strings.SplitN(strings.TrimSpace(cmd), "\n", 2)[0]
	ev.Summary = "Shell: " + redact.Truncate(first, 160)
	if ev.Tool != "" && !strings.EqualFold(ev.Tool, "bash") && !strings.EqualFold(ev.Tool, "shell") {
		ev.Summary = ev.Tool + ": " + redact.Truncate(first, 160)
	}
	b, _ := json.Marshal(map[string]any{"command": redact.Truncate(cmd, 4000)})
	ev.Input = string(b)
	ev.Paths = nil
}

// otherStep fills an event for a tool Undoline does not know: a redacted summary of its input (no file
// contents), full rescan.
func otherStep(ev *Event, input []byte) {
	ev.Summary = ev.Tool
	ev.Input = redact.Input(input)
	ev.Paths = nil
}

// commandString accepts a command given as a string or as an argv array.
func commandString(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, p := range c {
			parts = append(parts, fmt.Sprint(p))
		}
		return strings.Join(parts, " ")
	}
	return ""
}

func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// syntheticID pairs a before and an after event when the agent sends no tool-call id.
func syntheticID(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "undl-" + hex.EncodeToString(h[:8])
}

// relativise rewrites absolute file paths in a summary relative to the workspace, once it is known.
func relativise(ev *Event, ws *store.Workspace) {
	if ev.Paths == nil {
		return
	}
	var rels []string
	inside := []string{}
	outside := false
	for _, p := range ev.Paths {
		if canon, err := datadir.CanonicalPath(p); err == nil {
			p = canon // the agent may reach the project through a symlink
		}
		rel, err := filepath.Rel(ws.Root, p)
		if err != nil || !datadir.Within(ws.Root, p) { // Within works with \ on Windows as well as /
			outside = true
			rels = append(rels, p)
			continue
		}
		rels = append(rels, filepath.ToSlash(rel))
		inside = append(inside, p)
	}
	ev.Paths = inside
	ev.Summary = ev.Tool + " " + strings.Join(rels, ", ")
	if outside {
		ev.Summary += " (outside the workspace: not covered)"
	}
	b, _ := json.Marshal(map[string]any{"files": rels})
	ev.Input = string(b)
}

// commandPath writes a path for a command line. On Unix it is shell-quoted when needed. On Windows it is
// written with forward slashes and, if it contains spaces, as its 8.3 short form, so that no quoting is
// needed: PowerShell, cmd and Git Bash then all accept it.
func commandPath(p string) (string, error) {
	if runtime.GOOS != "windows" {
		return shellQuote(p), nil
	}
	if strings.ContainsAny(p, " ") {
		if sp, err := shortPath(p); err == nil {
			p = sp
		}
	}
	p = filepath.ToSlash(p)
	if strings.ContainsAny(p, " \t'\"&|<>^%!()`$;,") {
		return "", fmt.Errorf("the path %q contains spaces or special characters that agents on Windows cannot run safely; move undl (and UNDL_DATA_DIR) to a folder without them", p)
	}
	return p, nil
}

func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
