package adapter

import (
	"encoding/json"
	"strings"
)

// claudeCode records Claude Code through the hooks in the project's .claude/settings.local.json
// (local and uncommitted; the user's global settings are never touched).
type claudeCode struct{ f hooksFile }

func init() {
	register(claudeCode{hooksFile{
		agent:   "claude-code",
		rel:     ".claude/settings.local.json",
		events:  []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "Stop", "SubagentStop"},
		matcher: func(ev string) (string, bool) { return "*", strings.Contains(ev, "ToolUse") },
		handler: func(cmd string) map[string]any {
			return map[string]any{"type": "command", "command": cmd, "timeout": 30}
		},
	}})
}

func (a claudeCode) Name() string                      { return "claude-code" }
func (a claudeCode) Title() string                     { return "Claude Code" }
func (a claudeCode) Reply(Event) string                { return "" }
func (a claudeCode) Uninstall(ws string) (bool, error) { return a.f.uninstall(ws) }
func (a claudeCode) IsInstalled(ws string) bool        { return a.f.installed(ws) }
func (a claudeCode) Install(ws, cmd string) (Installed, error) {
	res, err := a.f.install(ws, cmd)
	res.Notes = []string{"Restart Claude Code in this folder so it loads the hooks."}
	return res, err
}

// claudeReadOnly tools cannot change files, so they are logged without snapshots.
var claudeReadOnly = set("Read", "Glob", "Grep", "LS", "WebFetch", "WebSearch", "TodoWrite", "TodoRead", "Task", "Agent",
	"NotebookRead", "ToolSearch", "AskUserQuestion", "EnterPlanMode", "ExitPlanMode", "ListMcpResourcesTool",
	"ReadMcpResourceTool", "BashOutput", "Skill")

// claudeFileTools change exactly the files named in their input.
var claudeFileTools = map[string]string{"Edit": "file_path", "Write": "file_path", "MultiEdit": "file_path", "NotebookEdit": "notebook_path"}

type claudePayload struct {
	SessionID string          `json:"session_id"`
	Cwd       string          `json:"cwd"`
	Event     string          `json:"hook_event_name"`
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
	ToolUseID string          `json:"tool_use_id"`
	AgentType string          `json:"agent_type"`
	// Fields that only other agents send when they load Claude Code's settings.
	Timestamp     any `json:"timestamp"`
	CursorVersion any `json:"cursor_version"`
}

func (a claudeCode) Parse(raw []byte, _ []string) (Event, error) {
	var p claudePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return Event{}, err
	}
	ev := Event{Agent: "claude-code", Session: p.SessionID, Cwd: p.Cwd, Tool: p.ToolName, ToolUseID: p.ToolUseID}
	// GitHub Copilot and some other agents also read .claude/settings*.json. Label their events honestly,
	// and skip them when that agent has Undoline's own hooks installed (to avoid recording twice).
	switch {
	case p.CursorVersion != nil:
		ev.Agent = "cursor"
	case p.Timestamp != nil:
		ev.Agent = "copilot"
		ev.DuplicateOf = "copilot"
	}
	if p.AgentType != "" {
		ev.Agent += "/" + p.AgentType
	}
	switch p.Event {
	case "SessionStart":
		ev.Phase = SessionStart
	case "UserPromptSubmit":
		ev.Phase = Prompt
	case "Stop", "SubagentStop":
		ev.Phase = Stop
	case "PreToolUse":
		ev.Phase = Pre
	case "PostToolUse":
		ev.Phase = Post
	case "PostToolUseFailure":
		ev.Phase = PostFail
	default:
		return Event{}, nil
	}
	if ev.Phase != Pre && ev.Phase != Post && ev.Phase != PostFail {
		return ev, nil
	}
	if ev.ToolUseID == "" {
		ev.ToolUseID = syntheticID(p.SessionID, p.ToolName, string(p.ToolInput))
	}
	var in map[string]any
	_ = json.Unmarshal(p.ToolInput, &in)
	switch {
	case claudeReadOnly[p.ToolName]:
		ev.ReadOnly = true
		ev.Summary = p.ToolName
		if fp := str(in, "file_path", "path", "pattern"); fp != "" {
			ev.Summary += " " + fp
		}
	case claudeFileTools[p.ToolName] != "":
		fileStep(&ev, []string{str(in, claudeFileTools[p.ToolName])})
	case p.ToolName == "Bash":
		shellStep(&ev, commandString(in["command"]))
	default:
		otherStep(&ev, p.ToolInput)
	}
	return ev, nil
}

func set(items ...string) map[string]bool {
	m := map[string]bool{}
	for _, i := range items {
		m[i] = true
	}
	return m
}
