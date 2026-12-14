package adapter

import (
	"encoding/json"
)

// gemini records Google Gemini CLI through the "hooks" section of the project's .gemini/settings.json.
type gemini struct{ f hooksFile }

func init() {
	register(gemini{hooksFile{
		agent:   "gemini",
		rel:     ".gemini/settings.json",
		events:  []string{"SessionStart", "BeforeAgent", "BeforeTool", "AfterTool", "AfterAgent"},
		matcher: func(string) (string, bool) { return "*", true },
		handler: func(cmd string) map[string]any {
			return map[string]any{"name": "undoline", "type": "command", "command": cmd, "timeout": 30000,
				"description": "Undoline: record steps for undo (observe only)"}
		},
	}})
}

func (a gemini) Name() string                      { return "gemini" }
func (a gemini) Title() string                     { return "Google Gemini CLI" }
func (a gemini) Uninstall(ws string) (bool, error) { return a.f.uninstall(ws) }
func (a gemini) IsInstalled(ws string) bool        { return a.f.installed(ws) }
func (a gemini) Install(ws, cmd string) (Installed, error) {
	res, err := a.f.install(ws, cmd)
	res.Notes = []string{
		"Gemini CLI warns before running new or changed project hooks: accept Undoline's hooks the first time.",
		"Restart Gemini CLI in this folder so it loads the hooks (check with /hooks panel).",
	}
	return res, err
}

// Reply: Gemini CLI parses stdout as JSON, so an observer answers with an empty object.
func (a gemini) Reply(Event) string { return "{}" }

var geminiReadOnly = set("read_file", "read_many_files", "list_directory", "glob", "grep_search", "search_file_content",
	"google_web_search", "web_fetch", "write_todos", "ask_user", "activate_skill", "enter_plan_mode", "exit_plan_mode", "update_topic")

type geminiPayload struct {
	SessionID    string          `json:"session_id"`
	Cwd          string          `json:"cwd"`
	Event        string          `json:"hook_event_name"`
	ToolName     string          `json:"tool_name"`
	ToolInput    json.RawMessage `json:"tool_input"`
	ToolResponse struct {
		Error any `json:"error"`
	} `json:"tool_response"`
}

func (a gemini) Parse(raw []byte, _ []string) (Event, error) {
	var p geminiPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return Event{}, err
	}
	ev := Event{Agent: "gemini", Session: p.SessionID, Cwd: p.Cwd, Tool: p.ToolName}
	switch p.Event {
	case "SessionStart":
		ev.Phase = SessionStart
	case "BeforeAgent":
		ev.Phase = Prompt
	case "AfterAgent":
		ev.Phase = Stop
	case "BeforeTool":
		ev.Phase = Pre
	case "AfterTool":
		ev.Phase = Post
		if e := p.ToolResponse.Error; e != nil && e != "" {
			ev.Phase = PostFail
		}
	default:
		return Event{}, nil
	}
	if ev.Phase == SessionStart || ev.Phase == Prompt || ev.Phase == Stop {
		return ev, nil
	}
	// Gemini CLI sends no tool-call id: pair before and after by session, tool and input.
	var in map[string]any
	_ = json.Unmarshal(p.ToolInput, &in)
	canon, _ := json.Marshal(in)
	ev.ToolUseID = syntheticID(p.SessionID, p.ToolName, string(canon))
	switch {
	case geminiReadOnly[p.ToolName]:
		ev.ReadOnly = true
		ev.Summary = p.ToolName
	case p.ToolName == "write_file" || p.ToolName == "replace":
		fileStep(&ev, []string{str(in, "file_path", "absolute_path")})
	case p.ToolName == "run_shell_command":
		shellStep(&ev, str(in, "command"))
	default:
		otherStep(&ev, p.ToolInput)
	}
	return ev, nil
}
