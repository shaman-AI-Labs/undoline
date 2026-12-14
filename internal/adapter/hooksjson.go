package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// hooksFile edits the common settings layout used by Claude Code, Codex and Gemini CLI:
//
//	{"hooks": {"<Event>": [{"matcher": "...", "hooks": [{"type": "command", "command": "...", ...}]}]}}
//
// Everything else in the file is kept; only entries whose command runs `undl hook <agent>` are touched.
type hooksFile struct {
	agent   string
	rel     string                            // settings file, relative to the workspace root
	events  []string                          // events to listen to
	matcher func(event string) (string, bool) // matcher value for an event, and whether to set one
	handler func(cmd string) map[string]any   // one hook entry
	command func(base, event string) string   // command for an event (base = undl hook <agent> …)
}

func (h hooksFile) path(ws string) string { return filepath.Join(ws, filepath.FromSlash(h.rel)) }

func (h hooksFile) install(ws, base string) (Installed, error) {
	path := h.path(ws)
	settings, raw, err := loadJSON(path)
	if err != nil {
		return Installed{}, err
	}
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	h.remove(hooks)
	for _, ev := range h.events {
		cmd := base
		if h.command != nil {
			cmd = h.command(base, ev)
		}
		group := map[string]any{"hooks": []any{h.handler(cmd)}}
		if m, ok := h.matcher(ev); ok {
			group["matcher"] = m
		}
		list, _ := hooks[ev].([]any)
		hooks[ev] = append(list, group)
	}
	settings["hooks"] = hooks
	res := Installed{File: path}
	if raw != nil {
		res.Backup = path + ".undl-backup-" + time.Now().UTC().Format("20060102T150405Z")
		if err := os.WriteFile(res.Backup, raw, 0o600); err != nil {
			return Installed{}, err
		}
	}
	return res, saveJSON(path, settings)
}

func (h hooksFile) uninstall(ws string) (bool, error) {
	path := h.path(ws)
	settings, raw, err := loadJSON(path)
	if err != nil || raw == nil {
		return false, err
	}
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil || !h.remove(hooks) {
		return false, nil
	}
	if len(hooks) == 0 {
		delete(settings, "hooks")
	}
	return true, saveJSON(path, settings)
}

func (h hooksFile) installed(ws string) bool {
	settings, raw, err := loadJSON(h.path(ws))
	if err != nil || raw == nil {
		return false
	}
	hooks, _ := settings["hooks"].(map[string]any)
	for _, v := range hooks {
		groups, _ := v.([]any)
		for _, g := range groups {
			gm, _ := g.(map[string]any)
			hs, _ := gm["hooks"].([]any)
			for _, x := range hs {
				if h.ours(x) {
					return true
				}
			}
		}
	}
	return false
}

func (h hooksFile) ours(x any) bool {
	m, _ := x.(map[string]any)
	cmd, _ := m["command"].(string)
	return isOurCommand(cmd, h.agent)
}

func (h hooksFile) remove(hooks map[string]any) bool {
	removed := false
	for ev, v := range hooks {
		groups, ok := v.([]any)
		if !ok {
			continue
		}
		var keptGroups []any
		for _, g := range groups {
			gm, ok := g.(map[string]any)
			if !ok {
				keptGroups = append(keptGroups, g)
				continue
			}
			hs, _ := gm["hooks"].([]any)
			var kept []any
			for _, x := range hs {
				if h.ours(x) {
					removed = true
				} else {
					kept = append(kept, x)
				}
			}
			if len(kept) == 0 && len(hs) > 0 {
				continue
			}
			gm["hooks"] = kept
			keptGroups = append(keptGroups, gm)
		}
		if len(keptGroups) == 0 {
			delete(hooks, ev)
		} else {
			hooks[ev] = keptGroups
		}
	}
	return removed
}

func loadJSON(path string) (map[string]any, []byte, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]any{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	settings := map[string]any{}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return nil, nil, fmt.Errorf("%s is not valid JSON; fix it first: %w", path, err)
		}
	}
	return settings, raw, nil
}

func saveJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp := path + ".undl-tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
