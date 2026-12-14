package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// copilot records GitHub Copilot (Copilot CLI and VS Code agents on the Copilot harness) through
// .github/hooks/undoline.json, a file that belongs to Undoline alone.
type copilot struct{}

func init() { register(copilot{}) }

const copilotRel = ".github/hooks/undoline.json"

// Copilot's camelCase payloads carry no event name, so the event is passed on the command line.
var copilotEvents = []string{"sessionStart", "userPromptSubmitted", "preToolUse", "postToolUse", "postToolUseFailure", "agentStop"}

func (copilot) Name() string       { return "copilot" }
func (copilot) Title() string      { return "GitHub Copilot" }
func (copilot) Reply(Event) string { return "" } // empty stdout = no decision

func (copilot) path(ws string) string { return filepath.Join(ws, filepath.FromSlash(copilotRel)) }

func (a copilot) Install(ws, cmd string) (Installed, error) {
	path := a.path(ws)
	res := Installed{File: path, Notes: []string{
		"Copilot loads repository hooks at startup in a trusted repository: restart Copilot CLI (or reload VS Code) in this folder.",
		copilotRel + " is inside the project; add it to .gitignore if it should not be committed.",
	}}
	if err := checkNoLinks(ws, path); err != nil {
		return Installed{}, err
	}
	if raw, err := os.ReadFile(path); err == nil {
		if !strings.Contains(string(raw), " hook copilot") {
			return Installed{}, fmt.Errorf("%s exists and was not written by Undoline; not overwriting it", path)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Installed{}, err
	}
	hooks := map[string]any{}
	for _, ev := range copilotEvents {
		// The same command works in bash and PowerShell (on Windows the paths are written without quoting).
		hooks[ev] = []any{map[string]any{"type": "command", "bash": cmd + " " + ev, "powershell": cmd + " " + ev, "timeoutSec": 30}}
	}
	d := &doc{vals: map[string]json.RawMessage{}}
	if err := d.set("version", 1); err != nil {
		return Installed{}, err
	}
	if err := d.set("hooks", hooks); err != nil {
		return Installed{}, err
	}
	return res, writeFile(ws, path, d.bytes())
}

func (a copilot) Uninstall(ws string) (bool, error) {
	if !a.IsInstalled(ws) {
		return false, nil
	}
	if err := checkNoLinks(ws, a.path(ws)); err != nil {
		return false, err
	}
	return true, os.Remove(a.path(ws))
}

func (a copilot) IsInstalled(ws string) bool {
	raw, err := os.ReadFile(a.path(ws))
	return err == nil && strings.Contains(string(raw), " hook copilot")
}

var copilotReadOnly = set("view", "read", "Read", "grep", "Grep", "glob", "Glob", "web_fetch", "ask_user", "task", "report_intent", "think")

type copilotPayload struct {
	SessionID  string `json:"sessionId"`
	SessionID2 string `json:"session_id"`
	Cwd        string `json:"cwd"`
	ToolName   string `json:"toolName"`
	ToolName2  string `json:"tool_name"`
	ToolArgs   any    `json:"toolArgs"`
	ToolInput  any    `json:"tool_input"`
}

func (a copilot) Parse(raw []byte, args []string) (Event, error) {
	var p copilotPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return Event{}, err
	}
	event := ""
	if len(args) > 0 {
		event = args[0]
	}
	ev := Event{Agent: "copilot", Session: first(p.SessionID, p.SessionID2), Cwd: p.Cwd, Tool: first(p.ToolName, p.ToolName2)}
	switch event {
	case "sessionStart":
		ev.Phase = SessionStart
	case "userPromptSubmitted":
		ev.Phase = Prompt
	case "agentStop":
		ev.Phase = Stop
	case "preToolUse":
		ev.Phase = Pre
	case "postToolUse":
		ev.Phase = Post
	case "postToolUseFailure":
		ev.Phase = PostFail
	default:
		return Event{}, nil
	}
	if ev.Phase == SessionStart || ev.Phase == Prompt || ev.Phase == Stop {
		return ev, nil
	}
	// Tool arguments may arrive as an object or as a JSON string.
	argsV := p.ToolArgs
	if argsV == nil {
		argsV = p.ToolInput
	}
	if s, ok := argsV.(string); ok {
		var parsed any
		if json.Unmarshal([]byte(s), &parsed) == nil {
			argsV = parsed
		}
	}
	in, _ := argsV.(map[string]any)
	canon, _ := json.Marshal(argsV)
	ev.ToolUseID = syntheticID(ev.Session, ev.Tool, string(canon))
	switch tool := ev.Tool; {
	case copilotReadOnly[tool]:
		ev.ReadOnly = true
		ev.Summary = tool
	case tool == "create" || tool == "edit" || tool == "write" || tool == "Edit" || tool == "Write" || tool == "str_replace_editor":
		if f := str(in, "path", "file_path", "filePath", "filename"); f != "" {
			fileStep(&ev, []string{f})
		} else {
			otherStep(&ev, canon)
		}
	case tool == "bash" || tool == "powershell" || tool == "Bash" || tool == "shell":
		shellStep(&ev, commandString(firstOf(in, "command", "cmd")))
	default:
		otherStep(&ev, canon)
	}
	return ev, nil
}

func first(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
