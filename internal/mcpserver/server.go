// Package mcpserver exposes Undoline to any MCP client over stdio (`undl mcp`).
//
// It speaks both protocol eras: modern revisions (2026-07-28 and later), where every request carries its
// protocol version in _meta and the server answers server/discover, and legacy revisions (2025-11-25 and
// earlier), which open with an initialize handshake. Messages are newline-delimited JSON-RPC 2.0; nothing
// but MCP messages is ever written to stdout.
package mcpserver

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/shaman-ai-labs/undoline/internal/core"
	"github.com/shaman-ai-labs/undoline/internal/shadow"
	"github.com/shaman-ai-labs/undoline/internal/store"
)

var (
	modernVersions = []string{"2026-07-28"}
	legacyVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}
)

const (
	metaVersion    = "io.modelcontextprotocol/protocolVersion"
	metaClientInfo = "io.modelcontextprotocol/clientInfo"
	metaServerInfo = "io.modelcontextprotocol/serverInfo"

	codeParseError         = -32700
	codeInvalidRequest     = -32600
	codeMethodNotFound     = -32601
	codeInvalidParams      = -32602
	codeInternal           = -32603
	codeUnsupportedVersion = -32022

	maxDiffBytes   = 200_000
	maxLineBytes   = 16 << 20
	maxClientRunes = 64
)

const instructions = `Undoline records every step an agent takes in this project and can put the project back to any recorded point.
Use undl_timeline to see recorded steps, undl_diff to inspect one, and undl_checkpoint before risky work.
undl_restore first returns a plan and a confirmation code; call it again with that code to apply. The code only guards against
applying a plan after the project changed; it is not a human approval. Every restore can itself be undone.`

// Server is one stdio session.
type Server struct {
	Core    *core.Core
	Dir     string // project folder (the client's working directory)
	Version string

	mu     sync.Mutex
	client string // client name, for the timeline
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve reads requests from in and writes responses to out until in is closed or ctx is cancelled.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	rd := bufio.NewReaderSize(in, 64*1024)
	enc := json.NewEncoder(out) // Encode writes one line per message; json escapes newlines inside strings
	null := json.RawMessage("null")
	for {
		if ctx.Err() != nil {
			return nil
		}
		raw, tooLong, err := readLine(rd, maxLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if tooLong {
			enc.Encode(response{JSONRPC: "2.0", ID: null, Error: &rpcError{Code: codeInvalidRequest, Message: "request too large"}})
			continue
		}
		line := strings.TrimSpace(string(raw))
		if line == "" {
			continue
		}
		if !json.Valid([]byte(line)) {
			enc.Encode(response{JSONRPC: "2.0", ID: null, Error: &rpcError{Code: codeParseError, Message: "parse error"}})
			continue
		}
		var req request
		if line[0] != '{' || json.Unmarshal([]byte(line), &req) != nil {
			// A batch (JSON array) or a value that is not a request object.
			enc.Encode(response{JSONRPC: "2.0", ID: null, Error: &rpcError{Code: codeInvalidRequest, Message: "invalid request: expected one JSON-RPC request object per line (batches are not supported)"}})
			continue
		}
		if len(req.ID) == 0 { // a notification: never answered
			continue
		}
		if req.JSONRPC != "2.0" || req.Method == "" {
			enc.Encode(response{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: codeInvalidRequest, Message: "invalid request"}})
			continue
		}
		result, rerr := s.handle(ctx, req)
		resp := response{JSONRPC: "2.0", ID: req.ID}
		if rerr != nil {
			resp.Error = rerr
		} else {
			resp.Result = result
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
}

// readLine reads one newline-terminated line. A line longer than max is read to its end and discarded
// (tooLong), so one oversized message cannot stop the server.
func readLine(rd *bufio.Reader, max int) (line []byte, tooLong bool, err error) {
	for {
		chunk, err := rd.ReadSlice('\n')
		if !tooLong {
			if len(line)+len(chunk) > max {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		switch {
		case err == nil:
			return line, tooLong, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && (len(line) > 0 || tooLong):
			return line, tooLong, nil
		default:
			return nil, false, err
		}
	}
}

type params struct {
	Meta            map[string]json.RawMessage `json:"_meta"`
	ProtocolVersion string                     `json:"protocolVersion"` // legacy initialize
	ClientInfo      struct {
		Name string `json:"name"`
	} `json:"clientInfo"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *Server) handle(ctx context.Context, req request) (any, *rpcError) {
	var p params
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "invalid params"}
		}
	}
	modern := false
	if raw, ok := p.Meta[metaVersion]; ok {
		var v string
		json.Unmarshal(raw, &v)
		if !slices.Contains(modernVersions, v) {
			return nil, &rpcError{Code: codeUnsupportedVersion, Message: "Unsupported protocol version",
				Data: map[string]any{"supported": slices.Clone(modernVersions), "requested": v}}
		}
		modern = true
		if raw, ok := p.Meta[metaClientInfo]; ok {
			var ci struct{ Name string }
			if json.Unmarshal(raw, &ci) == nil && ci.Name != "" {
				s.setClient(ci.Name)
			}
		}
	}
	done := func(m map[string]any) map[string]any {
		if modern {
			m["resultType"] = "complete"
		}
		return m
	}
	switch req.Method {
	case "initialize":
		if p.ClientInfo.Name != "" {
			s.setClient(p.ClientInfo.Name)
		}
		v := p.ProtocolVersion
		if !slices.Contains(legacyVersions, v) {
			v = legacyVersions[0]
		}
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "undoline", "title": "Undoline", "version": s.Version},
			"instructions":    instructions,
		}, nil
	case "server/discover":
		return done(map[string]any{
			"supportedVersions": append(slices.Clone(modernVersions), legacyVersions...),
			"capabilities":      map[string]any{"tools": map[string]any{}},
			"_meta":             map[string]any{metaServerInfo: map[string]any{"name": "undoline", "version": s.Version}},
			"instructions":      instructions,
		}), nil
	case "ping":
		return done(map[string]any{}), nil
	case "tools/list":
		return done(map[string]any{"tools": toolDefs()}), nil
	case "tools/call":
		res, rerr := s.call(ctx, p.Name, p.Arguments)
		if rerr != nil {
			return nil, rerr
		}
		return done(res), nil
	}
	return nil, &rpcError{Code: codeMethodNotFound, Message: "method not found: " + req.Method}
}

func (s *Server) setClient(name string) {
	// The name ends up in the timeline a person reads: keep it short and printable.
	var b strings.Builder
	n := 0
	for _, r := range name {
		if n == maxClientRunes {
			break
		}
		if unicode.IsPrint(r) {
			b.WriteRune(r)
			n++
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client = strings.TrimSpace(b.String())
}

func (s *Server) agent() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == "" {
		return "mcp"
	}
	return "mcp:" + strings.ToLower(strings.ReplaceAll(s.client, " ", "-"))
}

// ---------------------------------------------------------------- tools

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func toolDefs() []map[string]any {
	readOnly := map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}
	return []map[string]any{
		{
			"name": "undl_status", "title": "Undoline status",
			"description": "Show whether this project is being recorded, how many steps exist, which agents' hooks are installed and what is not covered by undo.",
			"inputSchema": obj(map[string]any{}), "annotations": readOnly,
		},
		{
			"name": "undl_timeline", "title": "Recorded steps",
			"description": "List the most recent recorded steps (oldest first): step number, time, agent, what happened, changed files.",
			"inputSchema": obj(map[string]any{
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "default": 20, "description": "How many steps to return."},
				"all":   map[string]any{"type": "boolean", "default": false, "description": "Include read-only tool calls."},
			}),
			"annotations": readOnly,
		},
		{
			"name": "undl_diff", "title": "Changes of one step",
			"description": "Show the file changes made by one recorded step as a unified diff (or a summary with stat=true).",
			"inputSchema": obj(map[string]any{
				"step": map[string]any{"type": "integer", "minimum": 1, "description": "Step number from undl_timeline."},
				"stat": map[string]any{"type": "boolean", "default": false, "description": "Only a per-file summary."},
			}, "step"),
			"annotations": readOnly,
		},
		{
			"name": "undl_checkpoint", "title": "Save a checkpoint",
			"description": "Take a snapshot of the project now, for example before a risky change. Files are not modified.",
			"inputSchema": obj(map[string]any{
				"message": map[string]any{"type": "string", "maxLength": 200, "description": "Short label shown in the timeline."},
			}),
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false},
		},
		{
			"name": "undl_restore", "title": "Restore the project",
			"description": "Put the project's files back to how they were before (or, with after=true, after) a recorded step. " +
				"Call it first without confirm: it changes nothing and returns the plan and a confirmation code. " +
				"Then call it again with confirm set to that code to apply. The code is only valid while the project is unchanged; " +
				"it is not an approval by the user, so show the plan to the user before applying it. " +
				"The current state is saved first, so the restore itself appears as a step and can be undone. Ignored files are never touched.",
			"inputSchema": obj(map[string]any{
				"step":    map[string]any{"type": "integer", "minimum": 1, "description": "Step number from undl_timeline."},
				"after":   map[string]any{"type": "boolean", "default": false, "description": "Restore the state after the step instead of before it."},
				"confirm": map[string]any{"type": "string", "description": "Confirmation code from a previous undl_restore preview."},
			}, "step"),
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false, "openWorldHint": false},
		},
	}
}

func text(msg string, structured any) map[string]any {
	res := map[string]any{"content": []any{map[string]any{"type": "text", "text": msg}}, "isError": false}
	if structured != nil {
		res["structuredContent"] = structured
	}
	return res
}

func toolError(msg string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": msg}}, "isError": true}
}

type args struct {
	Limit   *int    `json:"limit"`
	All     bool    `json:"all"`
	Step    *int64  `json:"step"`
	Stat    bool    `json:"stat"`
	Message string  `json:"message"`
	After   bool    `json:"after"`
	Confirm *string `json:"confirm"`
}

func (s *Server) call(ctx context.Context, name string, raw json.RawMessage) (map[string]any, *rpcError) {
	known := false
	for _, t := range toolDefs() {
		if t["name"] == name {
			known = true
		}
	}
	if !known {
		return nil, &rpcError{Code: codeInvalidParams, Message: "Unknown tool: " + name}
	}
	var a args
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&a); err != nil {
			return toolError("Invalid arguments: " + err.Error()), nil
		}
	}
	ws, err := s.Core.Workspace(ctx, s.Dir)
	if errors.Is(err, core.ErrNotInitialized) {
		return toolError("This project is not recorded by Undoline yet. Ask the user to run `undl init` (or `undl install <agent>`) in the project folder."), nil
	}
	if err != nil {
		return toolError("Undoline error: " + err.Error()), nil
	}
	switch name {
	case "undl_status":
		return s.status(ctx, ws)
	case "undl_timeline":
		limit := 20
		if a.Limit != nil {
			limit = *a.Limit
		}
		if limit < 1 || limit > 200 {
			return toolError("limit must be between 1 and 200"), nil
		}
		return s.timeline(ctx, ws, limit, a.All)
	case "undl_diff":
		if a.Step == nil || *a.Step < 1 {
			return toolError("step is required (a step number from undl_timeline)"), nil
		}
		return s.diff(ctx, ws, *a.Step, a.Stat)
	case "undl_checkpoint":
		msg := strings.TrimSpace(a.Message)
		if msg == "" {
			msg = "checkpoint"
		}
		if utf8.RuneCountInString(msg) > 200 {
			return toolError("message is longer than 200 characters"), nil
		}
		if strings.IndexFunc(msg, unicode.IsControl) >= 0 {
			return toolError("message must be one line of text without control characters"), nil
		}
		ev, err := s.Core.Checkpoint(ctx, ws, s.agent(), "", "checkpoint", msg, false)
		if err != nil {
			return toolError("Checkpoint failed: " + err.Error()), nil
		}
		if ev.Note != "" {
			return toolError("Checkpoint not saved: " + ev.Note), nil
		}
		return text(fmt.Sprintf("Checkpoint saved as step %d (%d file(s) changed since the previous snapshot).", ev.ID, len(ev.Files)),
			map[string]any{"step": ev.ID, "files_changed": len(ev.Files)}), nil
	case "undl_restore":
		if a.Step == nil || *a.Step < 1 {
			return toolError("step is required (a step number from undl_timeline)"), nil
		}
		return s.restore(ctx, ws, *a.Step, a.After, a.Confirm)
	}
	return nil, &rpcError{Code: codeInternal, Message: "unreachable"}
}

func (s *Server) status(ctx context.Context, ws *store.Workspace) (map[string]any, *rpcError) {
	n, err := s.Core.Store.Count(ctx, ws.ID)
	if err != nil {
		return toolError(err.Error()), nil
	}
	last, _ := s.Core.Store.LastSnapshot(ctx, ws.ID)
	msg := fmt.Sprintf("Recording this project. %d step(s) recorded; latest snapshot %s.\nNot covered by undo: files ignored by .gitignore or .undlignore, dependency and build folders, nested git repositories, anything outside the project folder.",
		n, short(last))
	return text(msg, map[string]any{"recording": true, "steps": n}), nil
}

type stepOut struct {
	Step    int64    `json:"step"`
	Time    string   `json:"time"`
	Agent   string   `json:"agent"`
	Kind    string   `json:"kind"`
	Tool    string   `json:"tool,omitempty"`
	Summary string   `json:"summary"`
	Files   []string `json:"files,omitempty"`
	Status  string   `json:"status"`
	Note    string   `json:"note,omitempty"`
}

func (s *Server) timeline(ctx context.Context, ws *store.Workspace, limit int, all bool) (map[string]any, *rpcError) {
	evs, err := s.Core.Store.Timeline(ctx, ws.ID, limit, all)
	if err != nil {
		return toolError(err.Error()), nil
	}
	steps := make([]stepOut, 0, len(evs))
	var b strings.Builder
	if len(evs) == 0 {
		b.WriteString("No steps recorded yet.")
	}
	for _, e := range evs {
		o := stepOut{Step: e.ID, Time: e.Time.UTC().Format("2006-01-02T15:04:05Z"), Agent: e.Agent, Kind: e.Kind, Tool: e.Tool,
			Summary: e.Summary, Files: e.Files, Status: e.Status, Note: e.Note}
		steps = append(steps, o)
		fmt.Fprintf(&b, "#%d %s %s [%s] %s", o.Step, o.Time, o.Agent, o.Kind, o.Summary)
		if len(o.Files) > 0 {
			fmt.Fprintf(&b, " — %d file(s): %s", len(o.Files), strings.Join(firstN(o.Files, 5), ", "))
		}
		if o.Status != "ok" {
			fmt.Fprintf(&b, " (%s)", o.Status)
		}
		if o.Note != "" {
			fmt.Fprintf(&b, " note: %s", o.Note)
		}
		b.WriteString("\n")
	}
	return text(strings.TrimRight(b.String(), "\n"), map[string]any{"steps": steps}), nil
}

func (s *Server) diff(ctx context.Context, ws *store.Workspace, id int64, stat bool) (map[string]any, *rpcError) {
	ev, err := s.Core.Store.Get(ctx, ws.ID, id)
	if err != nil {
		return toolError(err.Error()), nil
	}
	if ev.SnapAfter == "" {
		return toolError(fmt.Sprintf("Step %d has no snapshot after it (%s).", id, orDefault(ev.Note, ev.Status))), nil
	}
	out, err := s.Core.Repo(ws).Diff(ctx, ev.SnapBefore, ev.SnapAfter, stat)
	if err != nil {
		return toolError(err.Error()), nil
	}
	if strings.TrimSpace(out) == "" {
		out = "(no file changes)"
	}
	if len(out) > maxDiffBytes {
		out = out[:maxDiffBytes] + fmt.Sprintf("\n… diff truncated at %d bytes; use stat=true for a summary.", maxDiffBytes)
	}
	return text(fmt.Sprintf("Step %d: %s — %s\n%s", ev.ID, ev.Agent, ev.Summary, out), nil), nil
}

// confirmCode binds a restore to the exact plan the caller saw: the step, the direction and the
// project's state at preview time. Any change to the project invalidates it.
func confirmCode(id int64, after bool, state string) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%d|%t|%s", id, after, state)))
	return hex.EncodeToString(h[:6])
}

func (s *Server) restore(ctx context.Context, ws *store.Workspace, id int64, after bool, confirm *string) (map[string]any, *rpcError) {
	tree, plan, err := s.Core.PlanRestore(ctx, ws, id, after)
	if err != nil {
		return toolError("Cannot restore: " + err.Error()), nil
	}
	which := "before"
	if after {
		which = "after"
	}
	code := confirmCode(id, after, tree) // the project's content, not the snapshot id
	ch := plan.Changes
	if len(ch) == 0 {
		return text(fmt.Sprintf("The project already matches the state %s step %d. Nothing to do.%s", which, id, skippedNote(plan.Skipped)),
			map[string]any{"changes": 0}), nil
	}
	if confirm == nil {
		var b strings.Builder
		fmt.Fprintf(&b, "Preview only, nothing was changed. Restoring the state %s step %d would change %d file(s):\n", which, id, len(ch))
		writeChanges(&b, ch)
		b.WriteString(skippedNote(plan.Skipped))
		fmt.Fprintf(&b, "\nShow this plan to the user. To apply, call undl_restore again with step=%d, after=%t, confirm=%q. Ignored files are not touched; the current state is saved first, so this can be undone.", id, after, code)
		return text(b.String(), map[string]any{"preview": true, "changes": len(ch), "confirm": code}), nil
	}
	mismatch := "The confirmation code does not match: the project changed since the preview, or the step or direction differ. Nothing was changed. Call undl_restore without confirm to get a fresh plan."
	if *confirm != code {
		return toolError(mismatch), nil
	}
	res, rid, err := s.Core.RestoreAs(ctx, ws, id, after, s.agent(), tree)
	if errors.Is(err, core.ErrChanged) {
		return toolError(mismatch), nil
	}
	if err != nil {
		return toolError("Restore failed: " + err.Error()), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Restored the state %s step %d (%d file(s) changed):\n", which, id, len(res.Changes))
	writeChanges(&b, res.Changes)
	b.WriteString(skippedNote(res.Skipped))
	if !res.Exact {
		b.WriteString("\nWarning: the project does not match the snapshot exactly.")
	}
	fmt.Fprintf(&b, "\nThis restore is step %d; to undo it, restore the state before step %d.", rid, rid)
	return text(b.String(), map[string]any{"restored": true, "step": rid, "changes": len(res.Changes), "exact": res.Exact}), nil
}

func skippedNote(sk []shadow.Skip) string {
	if len(sk) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nLeft alone (%d):\n", len(sk))
	for i, x := range sk {
		if i == 20 {
			fmt.Fprintf(&b, "  … and %d more\n", len(sk)-20)
			break
		}
		fmt.Fprintf(&b, "  %s (%s)\n", x.Path, x.Reason)
	}
	return b.String()
}

func writeChanges(b *strings.Builder, ch []shadow.Change) {
	words := map[string]string{"A": "recreate", "M": "revert", "D": "delete", "T": "replace"}
	for i, c := range ch {
		if i == 100 {
			fmt.Fprintf(b, "  … and %d more\n", len(ch)-100)
			return
		}
		fmt.Fprintf(b, "  %-8s %s\n", words[c.Status], c.Path)
	}
}

func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	if s == "" {
		return "(none)"
	}
	return s
}

func firstN(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return append(slices.Clone(s[:n]), fmt.Sprintf("… %d more", len(s)-n))
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
