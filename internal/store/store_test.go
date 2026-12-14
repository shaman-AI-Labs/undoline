package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// The database must open in folders whose names need escaping in an SQLite URI (spaces, # and %), as is
// common on Windows (C:\Users\Jane Doe\...).
func TestOpenInAwkwardFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Jane Doe #1 100%")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "undoline.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddWorkspace(context.Background(), Workspace{ID: "w", Root: dir}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database not created at the exact path: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Dir(dir))
	if len(entries) != 1 {
		t.Fatalf("stray files next to the folder (path was misread): %d entries", len(entries))
	}
	s, err = Open(path) // reopen: schema already there
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ws, _ := s.Workspaces(context.Background())
	if len(ws) != 1 {
		t.Fatalf("data not persisted: %v", ws)
	}
}

func TestFileURI(t *testing.T) {
	cases := map[string]string{
		"/home/u/x.db":    "file:///home/u/x.db",
		"/a b/c#d%e?f.db": "file:///a%20b/c%23d%25e%3ff.db",
	}
	for in, want := range cases {
		if got := fileURI(in); got != want {
			t.Errorf("fileURI(%q) = %q, want %q", in, got, want)
		}
	}
}
