package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// BackupDir, when set, is where copies of agent settings files are kept before Undoline first changes them
// (Undoline's data directory, so a copy can never be committed with the project). When empty, the copy is
// kept next to the file.
var BackupDir string

// hooksFile edits the common settings layout used by Claude Code, Codex and Gemini CLI:
//
//	{"hooks": {"<Event>": [{"matcher": "...", "hooks": [{"type": "command", "command": "...", ...}]}]}}
//
// Everything outside "hooks" is kept as it was, including key order and formatting. Inside "hooks", only
// entries whose command runs `undl hook <agent>` change; the rest keeps its content but is re-indented, with
// keys in alphabetical order.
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
	if err := checkNoLinks(ws, path); err != nil {
		return Installed{}, err
	}
	d, raw, err := loadDoc(path)
	if err != nil {
		return Installed{}, err
	}
	hooks, err := d.object("hooks")
	if err != nil {
		return Installed{}, fmt.Errorf("%s: %w", path, err)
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
	if err := d.set("hooks", hooks); err != nil {
		return Installed{}, err
	}
	res := Installed{File: path}
	if raw != nil {
		if res.Backup, err = backup(ws, h.rel, raw); err != nil {
			return Installed{}, err
		}
	}
	return res, writeFile(ws, path, d.bytes())
}

func (h hooksFile) uninstall(ws string) (bool, error) {
	path := h.path(ws)
	d, raw, err := loadDoc(path)
	if err != nil || raw == nil {
		return false, err
	}
	hooks, err := d.object("hooks")
	if err != nil || !h.remove(hooks) {
		return false, nil
	}
	if err := checkNoLinks(ws, path); err != nil {
		return false, err
	}
	if len(hooks) == 0 {
		d.del("hooks")
	} else if err := d.set("hooks", hooks); err != nil {
		return false, err
	}
	return true, writeFile(ws, path, d.bytes())
}

func (h hooksFile) installed(ws string) bool {
	d, raw, err := loadDoc(h.path(ws))
	if err != nil || raw == nil {
		return false
	}
	hooks, err := d.object("hooks")
	if err != nil {
		return false
	}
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

// remove takes Undoline's entries out of a hooks object. Groups and events that hold none of them are left
// exactly as they are.
func (h hooksFile) remove(hooks map[string]any) bool {
	removed := false
	for ev, v := range hooks {
		groups, ok := v.([]any)
		if !ok {
			continue
		}
		changed := false
		var keptGroups []any
		for _, g := range groups {
			gm, ok := g.(map[string]any)
			if !ok {
				keptGroups = append(keptGroups, g)
				continue
			}
			hs, _ := gm["hooks"].([]any)
			var kept []any
			ours := false
			for _, x := range hs {
				if h.ours(x) {
					ours = true
				} else {
					kept = append(kept, x)
				}
			}
			if !ours {
				keptGroups = append(keptGroups, g)
				continue
			}
			removed, changed = true, true
			if len(kept) == 0 {
				continue // the group held only Undoline's hooks
			}
			gm["hooks"] = kept
			keptGroups = append(keptGroups, gm)
		}
		switch {
		case !changed:
		case len(keptGroups) == 0:
			delete(hooks, ev)
		default:
			hooks[ev] = keptGroups
		}
	}
	return removed
}

// ---------------------------------------------------------------- settings files

// doc is a JSON object whose top-level keys keep their order and their original text.
type doc struct {
	keys []string
	vals map[string]json.RawMessage
}

func loadDoc(path string) (*doc, []byte, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &doc{vals: map[string]json.RawMessage{}}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	d, err := parseDoc(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("%s is not valid JSON; fix it first: %w", path, err)
	}
	return d, raw, nil
}

func parseDoc(raw []byte) (*doc, error) {
	d := &doc{vals: map[string]json.RawMessage{}}
	if len(bytes.TrimSpace(raw)) == 0 {
		return d, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("the file must hold a JSON object")
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		if _, dup := d.vals[k]; !dup {
			d.keys = append(d.keys, k)
		}
		d.vals[k] = v
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected content after the JSON object")
	}
	return d, nil
}

// object decodes a top-level value that must be an object (or absent). Numbers keep their exact digits.
func (d *doc) object(key string) (map[string]any, error) {
	raw, ok := d.vals[key]
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("%q is not a JSON object", key)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func (d *doc) set(key string, v any) error {
	b, err := encode(v, "  ")
	if err != nil {
		return err
	}
	if _, ok := d.vals[key]; !ok {
		d.keys = append(d.keys, key)
	}
	d.vals[key] = b
	return nil
}

func (d *doc) del(key string) {
	delete(d.vals, key)
	for i, k := range d.keys {
		if k == key {
			d.keys = append(d.keys[:i], d.keys[i+1:]...)
			break
		}
	}
}

func (d *doc) bytes() []byte {
	if len(d.keys) == 0 {
		return []byte("{}\n")
	}
	var b bytes.Buffer
	b.WriteString("{\n")
	for i, k := range d.keys {
		kb, _ := encode(k, "")
		b.WriteString("  ")
		b.Write(kb)
		b.WriteString(": ")
		b.Write(d.vals[k])
		if i < len(d.keys)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("}\n")
	return b.Bytes()
}

// encode writes indented JSON without escaping <, > and & (settings often hold shell commands).
func encode(v any, prefix string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent(prefix, "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// checkNoLinks refuses to write a settings file reached through a symbolic link: a cloned project could
// otherwise point Undoline's write at a file outside the project.
func checkNoLinks(ws, path string) error {
	rel, err := filepath.Rel(ws, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s is outside the project", path)
	}
	p := ws
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		p = filepath.Join(p, part)
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link; Undoline does not write through links. Replace it with a regular file or folder, or add the hooks by hand", p)
		}
	}
	return nil
}

// writeFile replaces path atomically through a new temporary file in the same folder (never an existing
// file or link), keeping the old file's permissions.
func writeFile(ws, path string, data []byte) error {
	if err := checkNoLinks(ws, path); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := checkNoLinks(ws, path); err != nil { // the folders exist now: check them again
		return err
	}
	mode := os.FileMode(0o600)
	if fi, err := os.Lstat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".undl-tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, mode)
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		os.Remove(tmp)
	}
	return werr
}

// backup keeps a copy of a settings file as it was before Undoline first changed it. The first copy is
// never overwritten, so it stays the user's original even after several installs.
func backup(ws, rel string, raw []byte) (string, error) {
	var path string
	if BackupDir != "" {
		if err := os.MkdirAll(BackupDir, 0o700); err != nil {
			return "", err
		}
		path = filepath.Join(BackupDir, strings.NewReplacer("/", "_", "\\", "_").Replace(rel)+".before-undl")
	} else {
		path = filepath.Join(ws, filepath.FromSlash(rel)) + ".undl-backup"
		if err := checkNoLinks(ws, path); err != nil {
			return "", err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return path, nil // the original is already saved
	}
	if err != nil {
		return "", err
	}
	_, werr := f.Write(raw)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return path, werr
}
