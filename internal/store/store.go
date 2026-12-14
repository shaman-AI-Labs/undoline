// Package store keeps Undoline's event log in SQLite (WAL mode, safe for concurrent hook processes).
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shaman-ai-labs/undoline/internal/datadir"
	_ "modernc.org/sqlite"
)

// Store is the event database.
type Store struct{ db *sql.DB }

// Workspace is a folder Undoline records.
type Workspace struct {
	ID      string
	Root    string
	Created time.Time
}

// Event is one entry in a workspace's timeline.
type Event struct {
	ID          int64
	WorkspaceID string
	Time        time.Time
	Agent       string // claude-code, run:<command>, user, undl
	Session     string
	Kind        string // tool, external-change, checkpoint, change, restore, run-start, run-end
	Tool        string
	ToolUseID   string
	Summary     string
	Input       string // redacted and truncated
	Status      string // pending, ok, failed
	SnapBefore  string // shadow commit before the step
	SnapAfter   string // shadow commit after the step
	Files       []string
	Note        string
}

const schema = `
CREATE TABLE IF NOT EXISTS workspaces(
  id TEXT PRIMARY KEY,
  root TEXT UNIQUE NOT NULL,
  created_us INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS events(
  id INTEGER PRIMARY KEY,
  ws_id TEXT NOT NULL REFERENCES workspaces(id),
  ts_us INTEGER NOT NULL,
  agent TEXT NOT NULL,
  session TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL,
  tool TEXT NOT NULL DEFAULT '',
  tool_use_id TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL DEFAULT '',
  input TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT '',
  snap_before TEXT NOT NULL DEFAULT '',
  snap_after TEXT NOT NULL DEFAULT '',
  files TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS events_ws ON events(ws_id, id);
CREATE INDEX IF NOT EXISTS events_tool_use ON events(ws_id, tool_use_id);
PRAGMA user_version = 1;`

// Open opens (and if needed creates) the database at path with mode 0600.
func Open(path string) (*Store, error) {
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		f.Close()
	} else {
		return nil, err
	}
	db, err := sql.Open("sqlite", fileURI(path)+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		db.Close()
		return nil, err
	}
	switch {
	case v == 0:
		if _, err := db.Exec(schema); err != nil {
			db.Close()
			return nil, fmt.Errorf("create schema: %w", err)
		}
	case v > 1:
		db.Close()
		return nil, fmt.Errorf("database schema version %d is newer than this undl understands (1)", v)
	}
	return &Store{db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// AddWorkspace registers a workspace; registering it again is a no-op.
func (s *Store) AddWorkspace(ctx context.Context, w Workspace) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO workspaces(id, root, created_us) VALUES(?,?,?) ON CONFLICT(id) DO NOTHING",
		w.ID, w.Root, w.Created.UnixMicro())
	return err
}

// Workspaces lists registered workspaces.
func (s *Store) Workspaces(ctx context.Context) ([]Workspace, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, root, created_us FROM workspaces ORDER BY root")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		var w Workspace
		var us int64
		if err := rows.Scan(&w.ID, &w.Root, &us); err != nil {
			return nil, err
		}
		w.Created = time.UnixMicro(us)
		out = append(out, w)
	}
	return out, rows.Err()
}

// FindWorkspace returns the registered workspace that contains path (the deepest one), or nil.
func (s *Store) FindWorkspace(ctx context.Context, path string) (*Workspace, error) {
	ws, err := s.Workspaces(ctx)
	if err != nil {
		return nil, err
	}
	var best *Workspace
	for i := range ws {
		r := ws[i].Root
		if datadir.Within(r, path) {
			if best == nil || len(r) > len(best.Root) {
				best = &ws[i]
			}
		}
	}
	return best, nil
}

// Insert appends an event and returns its id.
func (s *Store) Insert(ctx context.Context, e Event) (int64, error) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO events(ws_id, ts_us, agent, session, kind, tool, tool_use_id, summary, input,
		status, snap_before, snap_after, files, note) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.WorkspaceID, e.Time.UnixMicro(), e.Agent, e.Session, e.Kind, e.Tool, e.ToolUseID, e.Summary, e.Input,
		e.Status, e.SnapBefore, e.SnapAfter, strings.Join(e.Files, "\n"), e.Note)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FindPending returns the open (pending) tool event for a tool-use id, or nil.
func (s *Store) FindPending(ctx context.Context, wsID, toolUseID string) (*Event, error) {
	if toolUseID == "" {
		return nil, nil
	}
	evs, err := s.query(ctx, "WHERE ws_id = ? AND tool_use_id = ? AND status = 'pending' ORDER BY id DESC LIMIT 1", wsID, toolUseID)
	if err != nil || len(evs) == 0 {
		return nil, err
	}
	return &evs[0], nil
}

// Complete closes a pending tool event.
func (s *Store) Complete(ctx context.Context, id int64, status, snapAfter string, files []string, note string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE events SET status = ?, snap_after = ?, files = ?,
		note = CASE WHEN note = '' THEN ? WHEN ? = '' THEN note ELSE note || '; ' || ? END WHERE id = ?`,
		status, snapAfter, strings.Join(files, "\n"), note, note, note, id)
	return err
}

// Get returns one event of a workspace.
func (s *Store) Get(ctx context.Context, wsID string, id int64) (*Event, error) {
	evs, err := s.query(ctx, "WHERE ws_id = ? AND id = ?", wsID, id)
	if err != nil {
		return nil, err
	}
	if len(evs) == 0 {
		return nil, fmt.Errorf("no step %d in this workspace", id)
	}
	return &evs[0], nil
}

// Timeline returns the newest events of a workspace, oldest first.
func (s *Store) Timeline(ctx context.Context, wsID string, limit int, all bool) ([]Event, error) {
	filter := ""
	if !all {
		filter = " AND (snap_before != '' OR snap_after != '' OR status IN ('pending','failed') OR kind != 'tool')"
	}
	evs, err := s.query(ctx, "WHERE ws_id = ?"+filter+" ORDER BY id DESC LIMIT ?", wsID, limit)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
	return evs, nil
}

// LastSnapshot returns the most recent shadow commit recorded for a workspace.
func (s *Store) LastSnapshot(ctx context.Context, wsID string) (string, error) {
	var snap string
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN snap_after != '' THEN snap_after ELSE snap_before END FROM events
		WHERE ws_id = ? AND (snap_after != '' OR snap_before != '') ORDER BY id DESC LIMIT 1`, wsID).Scan(&snap)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return snap, err
}

// Count returns the number of events of a workspace.
func (s *Store) Count(ctx context.Context, wsID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE ws_id = ?", wsID).Scan(&n)
	return n, err
}

func (s *Store) query(ctx context.Context, where string, args ...any) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, ws_id, ts_us, agent, session, kind, tool, tool_use_id, summary, input,
		status, snap_before, snap_after, files, note FROM events `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var us int64
		var files string
		if err := rows.Scan(&e.ID, &e.WorkspaceID, &us, &e.Agent, &e.Session, &e.Kind, &e.Tool, &e.ToolUseID, &e.Summary,
			&e.Input, &e.Status, &e.SnapBefore, &e.SnapAfter, &files, &e.Note); err != nil {
			return nil, err
		}
		e.Time = time.UnixMicro(us)
		if files != "" {
			e.Files = strings.Split(files, "\n")
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// fileURI turns a file path into an SQLite URI that also works for Windows paths (C:\...) and for paths
// with spaces or URI-special characters: file:///home/u/x.db, file:///C:/Users/Jane%20Doe/x.db.
func fileURI(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/… becomes /C:/…
	}
	r := strings.NewReplacer("%", "%25", " ", "%20", "?", "%3f", "#", "%23")
	return "file://" + r.Replace(p)
}
