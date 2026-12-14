// Command genfixtures writes SYNTHETIC Claude Code hook payloads (PreToolUse / PostToolUse pairs)
// as JSON Lines, for tests and benchmarks.
//
// Every value is invented: the project lives under /home/user/project, session and tool-use ids are
// derived from the seed, and no real session content is ever used. Output is deterministic for a
// given -seed and -n.
//
//	go run ./tools/genfixtures -n 100 -seed 1 > testdata/hooks.jsonl
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path"
)

const projectDir = "/home/user/project"

type payload struct {
	SessionID      string         `json:"session_id"`
	TranscriptPath string         `json:"transcript_path"`
	Cwd            string         `json:"cwd"`
	PermissionMode string         `json:"permission_mode"`
	HookEventName  string         `json:"hook_event_name"`
	ToolName       string         `json:"tool_name"`
	ToolInput      map[string]any `json:"tool_input"`
	ToolResponse   any            `json:"tool_response,omitempty"`
	ToolUseID      string         `json:"tool_use_id"`
	DurationMS     int            `json:"duration_ms,omitempty"`
}

var files = []string{"main.go", "README.md", "internal/store/store.go", "internal/store/store_test.go", "docs/notes.md", "cmd/app/main.go"}

var commands = []string{"go test ./...", "go build ./...", "ls -la", "git status --short", "make lint"}

func fakeUUID(r *rand.Rand) string {
	return fmt.Sprintf("%08x-%04x-4%03x-%04x-%012x", r.Uint32(), r.Uint32()&0xffff, r.Uint32()&0xfff, 0x8000|r.Uint32()&0x3fff, r.Uint64()&0xffffffffffff)
}

func toolCall(r *rand.Rand) (string, map[string]any, any) {
	file := path.Join(projectDir, files[r.IntN(len(files))])
	switch r.IntN(4) {
	case 0:
		cmd := commands[r.IntN(len(commands))]
		return "Bash", map[string]any{"command": cmd, "description": "synthetic command"},
			map[string]any{"stdout": "ok\n", "stderr": "", "interrupted": false}
	case 1:
		return "Edit", map[string]any{"file_path": file, "old_string": "oldValue", "new_string": "newValue", "replace_all": false},
			map[string]any{"filePath": file, "success": true}
	case 2:
		return "Write", map[string]any{"file_path": file, "content": fmt.Sprintf("// synthetic content %d\n", r.IntN(1000))},
			map[string]any{"filePath": file, "success": true}
	default:
		return "Read", map[string]any{"file_path": file},
			map[string]any{"filePath": file, "lines": r.IntN(400) + 1}
	}
}

func main() {
	n := flag.Int("n", 20, "number of tool calls (each yields a PreToolUse and a PostToolUse line)")
	seed := flag.Uint64("seed", 1, "random seed; the same seed gives the same output")
	sessions := flag.Int("sessions", 1, "number of synthetic sessions to spread the calls over")
	flag.Parse()
	if *n < 0 || *sessions < 1 {
		fmt.Fprintln(os.Stderr, "genfixtures: -n must be >= 0 and -sessions >= 1")
		os.Exit(2)
	}

	r := rand.New(rand.NewPCG(*seed, 0x756e646f6c696e65))
	ids := make([]string, *sessions)
	for i := range ids {
		ids[i] = fakeUUID(r)
	}

	w := bufio.NewWriter(os.Stdout)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for i := 0; i < *n; i++ {
		sid := ids[i%len(ids)]
		name, in, resp := toolCall(r)
		base := payload{
			SessionID:      sid,
			TranscriptPath: path.Join("/home/user/.claude/projects/-home-user-project", sid+".jsonl"),
			Cwd:            projectDir,
			PermissionMode: "default",
			ToolName:       name,
			ToolInput:      in,
			ToolUseID:      fmt.Sprintf("toolu_synthetic_%06d", i),
		}
		pre := base
		pre.HookEventName = "PreToolUse"
		post := base
		post.HookEventName = "PostToolUse"
		post.ToolResponse = resp
		post.DurationMS = r.IntN(2000) + 1
		for _, p := range []payload{pre, post} {
			if err := enc.Encode(p); err != nil {
				fmt.Fprintln(os.Stderr, "genfixtures:", err)
				os.Exit(1)
			}
		}
	}
	if err := w.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, "genfixtures:", err)
		os.Exit(1)
	}
}
