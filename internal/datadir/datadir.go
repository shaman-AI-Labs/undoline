// Package datadir locates Undoline's private data directory and the per-workspace layout inside it.
package datadir

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Dir is the root of Undoline's data: the event database and one folder per workspace.
type Dir struct{ Root string }

// Resolve returns the data directory: $UNDL_DATA_DIR, else %LOCALAPPDATA%\\undoline on Windows,
// else $XDG_DATA_HOME/undoline, else ~/.local/share/undoline.
func Resolve() (Dir, error) {
	if d := os.Getenv("UNDL_DATA_DIR"); d != "" {
		abs, err := filepath.Abs(d)
		return Dir{abs}, err
	}
	if runtime.GOOS == "windows" {
		if l := os.Getenv("LOCALAPPDATA"); l != "" && filepath.IsAbs(l) {
			return Dir{filepath.Join(l, "undoline")}, nil
		}
	}
	if x := os.Getenv("XDG_DATA_HOME"); x != "" && filepath.IsAbs(x) {
		return Dir{filepath.Join(x, "undoline")}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Dir{}, fmt.Errorf("no home directory: set UNDL_DATA_DIR: %w", err)
	}
	return Dir{filepath.Join(home, ".local", "share", "undoline")}, nil
}

// Ensure creates the directory with mode 0700 and refuses one that other users can read or write.
func (d Dir) Ensure() error {
	if err := os.MkdirAll(d.Root, 0o700); err != nil {
		return err
	}
	fi, err := os.Stat(d.Root)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", d.Root)
	}
	return checkPrivate(d.Root, fi)
}

// DBPath is the event database.
func (d Dir) DBPath() string { return filepath.Join(d.Root, "undoline.db") }

// LogPath collects hook errors, which are never shown to the agent.
func (d Dir) LogPath() string { return filepath.Join(d.Root, "hook-errors.log") }

// WorkspaceID derives a stable id from the workspace's absolute, symlink-resolved path.
func WorkspaceID(root string) string {
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:8])
}

// WorkspaceDir holds a workspace's shadow repository and lock file.
func (d Dir) WorkspaceDir(id string) string { return filepath.Join(d.Root, "workspaces", id) }

// ShadowGitDir is the shadow repository of a workspace.
func (d Dir) ShadowGitDir(id string) string { return filepath.Join(d.WorkspaceDir(id), "shadow.git") }

// LockPath serialises snapshots of one workspace across processes.
func (d Dir) LockPath(id string) string { return filepath.Join(d.WorkspaceDir(id), "lock") }

// FreeBytes reports the free space available to this user on the data directory's file system.
func (d Dir) FreeBytes() (uint64, error) { return freeBytes(d.Root) }

// Within reports whether path is root itself or inside it. Paths are compared by element, and without
// regard to case on Windows, where the file system ignores it.
func Within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// CanonicalPath makes a path absolute and resolves symlinks, so the same folder always gets the same id.
// For a path that does not exist yet (a file an agent is about to create), the deepest existing parent is
// resolved and the rest appended: on macOS, for example, /var/… and /private/var/… must compare equal.
func CanonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cur, rest := abs, []string{}
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(append([]string{real}, rest...)...), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
}
