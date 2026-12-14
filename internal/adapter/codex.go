package adapter

import (
	"encoding/json"
	"strings"
)

// codex records OpenAI Codex CLI through the project's .codex/hooks.json.
type codex struct{ f hooksFile }

func init() {
	register(codex{hooksFile{
		agent:   "codex",
		rel:     ".codex/hooks.json",
		events:  []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop", "SubagentStop"},
		matcher: func(string) (string, bool) { return "", false }, // no matcher: every tool
		handler: func(cmd string) map[string]any {
			return map[string]any{"type": "command", "command": cmd, "timeout": 30}
		},
	}})
}

func (a codex) Name() string                      { return "codex" }
func (a codex) Title() string                     { return "OpenAI Codex CLI" }
func (a codex) Uninstall(ws string) (bool, error) { return a.f.uninstall(ws) }
func (a codex) IsInstalled(ws string) bool        { return a.f.installed(ws) }
func (a codex) Install(ws, cmd string) (Installed, error) {
	res, err := a.f.install(ws, cmd)
	res.Notes = []string{
		"Codex runs project hooks only after you trust them: start `codex` in this folder and approve Undoline's hooks with /hooks.",
		".codex/hooks.json is inside the project; add it to .gitignore if it should not be committed.",
	}
	return res, err
}

// Reply: Codex expects a JSON object (not plain text) from Stop and SubagentStop hooks.
func (a codex) Reply(ev Event) string {
	if ev.Phase == Stop {
		return "{}"
	}
	return ""
}

// codexReadOnly tools cannot change files.
var codexReadOnly = set("update_plan", "view_image", "spawn_agent", "Agent", "read_file", "list_dir", "grep_files", "web_search")

func (a codex) Parse(raw []byte, _ []string) (Event, error) {
	var p claudePayload // Codex uses the same field names as Claude Code
	if err := json.Unmarshal(raw, &p); err != nil {
		return Event{}, err
	}
	ev := Event{Agent: "codex", Session: p.SessionID, Cwd: p.Cwd, Tool: p.ToolName, ToolUseID: p.ToolUseID}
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
	default:
		return Event{}, nil
	}
	if ev.Phase == SessionStart || ev.Phase == Prompt || ev.Phase == Stop {
		return ev, nil
	}
	if ev.ToolUseID == "" {
		ev.ToolUseID = syntheticID(p.SessionID, p.ToolName, string(p.ToolInput))
	}
	var in map[string]any
	_ = json.Unmarshal(p.ToolInput, &in)
	switch {
	case codexReadOnly[p.ToolName]:
		ev.ReadOnly = true
		ev.Summary = p.ToolName
	case p.ToolName == "apply_patch" || p.ToolName == "Edit" || p.ToolName == "Write":
		patch := str(in, "command", "patch", "input")
		if files := PatchFiles(patch); len(files) > 0 {
			fileStep(&ev, files)
		} else {
			otherStep(&ev, p.ToolInput) // unknown patch format: rescan everything
		}
	case p.ToolName == "Bash" || p.ToolName == "shell" || p.ToolName == "exec_command" || p.ToolName == "unified_exec":
		shellStep(&ev, commandString(firstOf(in, "command", "cmd")))
	default:
		otherStep(&ev, p.ToolInput)
	}
	return ev, nil
}

// PatchFiles lists the files an apply_patch envelope adds, updates, deletes or moves.
func PatchFiles(patch string) []string {
	var files []string
	seen := map[string]bool{}
	for _, line := range strings.Split(patch, "\n") {
		line = strings.TrimRight(line, "\r")
		for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
			if strings.HasPrefix(line, prefix) {
				f := strings.TrimSpace(strings.TrimPrefix(line, prefix))
				if f != "" && !seen[f] {
					seen[f] = true
					files = append(files, f)
				}
			}
		}
	}
	return files
}

func firstOf(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v
		}
	}
	return nil
}
