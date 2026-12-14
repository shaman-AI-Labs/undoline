package core_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/shaman-ai-labs/undoline/internal/core"
	"github.com/shaman-ai-labs/undoline/internal/store"
)

// env gives each test its own data directory and project folder.
func env(t *testing.T) (*core.Core, string) {
	t.Helper()
	t.Setenv("UNDL_DATA_DIR", filepath.Join(t.TempDir(), "data"))
	t.Setenv("UNDL_MIN_FREE_MB", "1")
	c, err := core.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, filepath.Join(t.TempDir(), "project")
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// tree returns path → content for every file under root, skipping .git.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() {
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(root, p)
			out[filepath.ToSlash(rel)] = string(b)
		}
		return nil
	})
	return out
}

func dirs(t *testing.T, root string) []string {
	var out []string
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && p != root {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func same(t *testing.T, got, want map[string]string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("workspace differs\n got: %v\nwant: %v", got, want)
	}
}

func TestEditBashRestoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "src/a.txt", "hello\n")
	write(t, root, "b.txt", "keep\n")
	write(t, root, "node_modules/x/index.js", "dependency\n")
	initial := tree(t, root)

	res, err := c.Init(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	ws := &res.Workspace

	// Step 1: an Edit (partial snapshot of one file).
	edit := core.Step{Agent: "claude-code", Tool: "Edit", ToolUseID: "t1", Summary: "Edit src/a.txt", Paths: []string{filepath.Join(root, "src/a.txt")}}
	id1, err := c.BeginStep(ctx, ws, edit)
	if err != nil {
		t.Fatal(err)
	}
	write(t, root, "src/a.txt", "bye\n")
	if err := c.EndStep(ctx, ws, edit, true); err != nil {
		t.Fatal(err)
	}
	afterEdit := tree(t, root)

	// Step 2: a shell command that deletes, creates and nests (full snapshot).
	bash := core.Step{Agent: "claude-code", Tool: "Bash", ToolUseID: "t2", Summary: "Bash: rm b.txt"}
	id2, err := c.BeginStep(ctx, ws, bash)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(root, "b.txt"))
	write(t, root, "c.txt", "new\n")
	write(t, root, "deep/x/z.txt", "z\n")
	os.Chmod(filepath.Join(root, "c.txt"), 0o755)
	if err := c.EndStep(ctx, ws, bash, true); err != nil {
		t.Fatal(err)
	}
	afterBash := tree(t, root)

	ev2, err := c.Store.Get(ctx, ws.ID, id2)
	if err != nil {
		t.Fatal(err)
	}
	if ev2.Status != "ok" || ev2.SnapBefore == "" || ev2.SnapAfter == "" {
		t.Fatalf("step 2 not closed properly: %+v", ev2)
	}
	if got := strings.Join(ev2.Files, ","); got != "D b.txt,A c.txt,A deep/x/z.txt" {
		t.Fatalf("step 2 files = %q", got)
	}

	// Undo step 2: b.txt comes back, c.txt and deep/ disappear (empty folders too), node_modules untouched.
	r, _, err := c.Restore(ctx, ws, id2, false)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Exact {
		t.Fatal("restore not exact")
	}
	same(t, tree(t, root), afterEdit)
	if d := dirs(t, root); strings.Contains(strings.Join(d, ","), "deep") {
		t.Fatalf("empty folders left behind: %v", d)
	}

	// Undo step 1 as well: back to the very beginning.
	if _, _, err := c.Restore(ctx, ws, id1, false); err != nil {
		t.Fatal(err)
	}
	same(t, tree(t, root), initial)

	// Restores are steps too: redo to the state after step 2.
	if _, _, err := c.Restore(ctx, ws, id2, true); err != nil {
		t.Fatal(err)
	}
	same(t, tree(t, root), afterBash)
	if fi, _ := os.Stat(filepath.Join(root, "c.txt")); runtime.GOOS != "windows" && fi.Mode().Perm()&0o100 == 0 {
		t.Fatal("executable bit not restored") // Windows has no executable bit
	}
}

func TestUndoARestore(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "a.txt", "v1\n")
	res, _ := c.Init(ctx, root)
	ws := &res.Workspace
	st := core.Step{Agent: "t", Tool: "Write", ToolUseID: "w", Paths: []string{filepath.Join(root, "a.txt")}}
	id, _ := c.BeginStep(ctx, ws, st)
	write(t, root, "a.txt", "v2\n")
	c.EndStep(ctx, ws, st, true)
	write(t, root, "unsaved.txt", "work the agent never saw\n")
	before := tree(t, root)

	_, rid, err := c.Restore(ctx, ws, id, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "unsaved.txt")); err == nil {
		t.Fatal("restore should return to the exact earlier state")
	}
	// The restore saved the state first: undoing it brings back the unsaved file and v2.
	if _, _, err := c.Restore(ctx, ws, rid, false); err != nil {
		t.Fatal(err)
	}
	same(t, tree(t, root), before)
}

func TestUserRepositoryAndIgnoredFilesUntouched(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "main.go", "package main\n")
	write(t, root, ".gitignore", "secret.env\n")
	write(t, root, "secret.env", "TOKEN=1\n")
	write(t, root, ".undlignore", "big/\n")
	write(t, root, "big/blob.bin", "large\n")
	// The user's git must not do background work (auto gc, maintenance) that would change .git while the test
	// compares it: that once made the check flaky on macOS. userGit also hides the caller's GIT_* variables.
	userGit(t, root, "init", "-q")
	userGit(t, root, "add", "-A")
	userGit(t, root, "commit", "-qm", "user commit")
	userGitFiles := gitDirFiles(t, root) // every entry in .git, with its type and content hash
	if len(userGitFiles) < 5 || userGitFiles["HEAD"] == "" {
		t.Fatalf("the user's repository was not created where expected: %v", userGitFiles)
	}

	res, err := c.Init(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	ws := &res.Workspace
	st := core.Step{Agent: "t", Tool: "Bash", ToolUseID: "b"}
	id, _ := c.BeginStep(ctx, ws, st)
	write(t, root, "main.go", "package main // changed\n")
	write(t, root, "secret.env", "TOKEN=2\n")
	write(t, root, "big/blob.bin", "larger\n")
	c.EndStep(ctx, ws, st, true)
	ev, _ := c.Store.Get(ctx, ws.ID, id)
	if strings.Join(ev.Files, ",") != "M main.go" {
		t.Fatalf("ignored files were recorded: %v", ev.Files)
	}
	if _, _, err := c.Restore(ctx, ws, id, false); err != nil {
		t.Fatal(err)
	}
	got := tree(t, root)
	if got["main.go"] != "package main\n" || got["secret.env"] != "TOKEN=2\n" || got["big/blob.bin"] != "larger\n" {
		t.Fatalf("restore touched ignored files or missed main.go: %v", got)
	}
	if d := diffKeys(userGitFiles, gitDirFiles(t, root)); len(d) > 0 {
		t.Fatalf("the project's own .git was modified: %v", d)
	}
}

func TestParallelStepsAreSerialised(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "seed.txt", "0\n")
	res, _ := c.Init(ctx, root)
	ws := &res.Workspace
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st := core.Step{Agent: "t", Tool: "Write", ToolUseID: fmt.Sprintf("p%d", i), Paths: []string{filepath.Join(root, fmt.Sprintf("f%d.txt", i))}}
			if _, err := c.BeginStep(ctx, ws, st); err != nil {
				errs <- err
			}
			write(t, root, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("%d\n", i))
			if err := c.EndStep(ctx, ws, st, true); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	evs, _ := c.Store.Timeline(ctx, ws.ID, 100, true)
	n := 0
	for _, e := range evs {
		if e.Kind == "tool" {
			n++
			if e.Status != "ok" || e.SnapAfter == "" || e.Note != "" {
				t.Fatalf("bad event: %+v", e)
			}
		}
	}
	if n != 20 {
		t.Fatalf("want 20 tool events, got %d", n)
	}
	// The final snapshot contains every file.
	ev, _ := c.Checkpoint(ctx, ws, "t", "", "checkpoint", "final", false)
	ch, _ := c.Repo(ws).Changes(ctx, "", ev.SnapAfter)
	if len(ch) != 21 {
		t.Fatalf("want 21 files in final snapshot, got %d", len(ch))
	}
}

func TestExternalChangesAndUnregisteredFolders(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "a.txt", "1\n")
	res, _ := c.Init(ctx, root)
	ws := &res.Workspace
	if ev, err := c.Checkpoint(ctx, ws, "t", "", "external-change", "x", true); err != nil || ev != nil {
		t.Fatalf("unchanged workspace should record nothing: %v %v", ev, err)
	}
	write(t, root, "a.txt", "2\n")
	ev, err := c.Checkpoint(ctx, ws, "t", "", "external-change", "x", true)
	if err != nil || ev == nil || strings.Join(ev.Files, ",") != "M a.txt" {
		t.Fatalf("external change not recorded: %+v %v", ev, err)
	}
	if _, err := c.Workspace(ctx, t.TempDir()); err != core.ErrNotInitialized {
		t.Fatalf("want ErrNotInitialized, got %v", err)
	}
	os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	if _, err := c.Init(ctx, filepath.Join(root, "sub")); err == nil {
		t.Fatal("a folder inside a workspace must not become a second workspace")
	}
}

func TestTimeoutRecordsSkippedSnapshot(t *testing.T) {
	c, root := env(t)
	write(t, root, "a.txt", "1\n")
	res, _ := c.Init(context.Background(), root)
	ws := &res.Workspace
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // deadline already over
	id, err := c.BeginStep(ctx, ws, core.Step{Agent: "t", Tool: "Bash", ToolUseID: "late"})
	if err != nil {
		t.Fatal(err)
	}
	ev, _ := c.Store.Get(context.Background(), ws.ID, id)
	if ev.SnapBefore != "" || !strings.Contains(ev.Note, "skipped") {
		t.Fatalf("want a skipped-snapshot note, got %+v", ev)
	}
	// The shadow repository is still usable afterwards.
	if _, err := c.Checkpoint(context.Background(), ws, "t", "", "checkpoint", "ok", false); err != nil {
		t.Fatal(err)
	}
}

func TestNestedRepositoryIsReportedAndSkipped(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "a.txt", "1\n")
	write(t, root, "vendor/lib/x.txt", "x\n")
	userGit(t, filepath.Join(root, "vendor/lib"), "init", "-q")
	res, err := c.Init(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Nested, ",") != "vendor/lib" {
		t.Fatalf("nested = %v", res.Nested)
	}
	ch, _ := c.Repo(&res.Workspace).Changes(ctx, "", res.Snapshot)
	for _, x := range ch {
		if strings.HasPrefix(x.Path, "vendor/") {
			t.Fatalf("nested repository content was snapshotted: %v", x)
		}
	}
}

func TestDataDirectoryIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows protects the data directory with ACLs (private under %LOCALAPPDATA%), not mode bits")
	}
	c, _ := env(t)
	fi, err := os.Stat(c.Data.Root)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("data dir mode %o", fi.Mode().Perm())
	}
	db, _ := os.Stat(c.Data.DBPath())
	if db.Mode().Perm()&0o077 != 0 {
		t.Fatalf("database mode %o", db.Mode().Perm())
	}
	open := filepath.Join(t.TempDir(), "open")
	os.Mkdir(open, 0o755)
	t.Setenv("UNDL_DATA_DIR", open)
	if _, err := core.Open(); err == nil {
		t.Fatal("a data directory readable by others must be refused")
	}
}

var _ = store.Event{}

// Regression: a file created between snapshots (by a person or a tool without hooks) must survive
// undoing a later single-file edit, and Undoline's own hook settings must never be restored away.
func TestRestoreKeepsFilesCreatedBeforeTheStep(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "a.txt", "1\n")
	res, _ := c.Init(ctx, root)
	ws := &res.Workspace
	write(t, root, "made-by-hand.txt", "keep me\n")
	write(t, root, ".claude/settings.local.json", "{\"hooks\":{}}\n")
	st := core.Step{Agent: "t", Tool: "Edit", ToolUseID: "e", Paths: []string{filepath.Join(root, "a.txt")}}
	id, _ := c.BeginStep(ctx, ws, st)
	write(t, root, "a.txt", "2\n")
	c.EndStep(ctx, ws, st, true)
	if _, _, err := c.Restore(ctx, ws, id, false); err != nil {
		t.Fatal(err)
	}
	got := tree(t, root)
	if got["a.txt"] != "1\n" || got["made-by-hand.txt"] != "keep me\n" || got[".claude/settings.local.json"] == "" {
		t.Fatalf("restore lost files: %v", got)
	}
	// Even restoring to the very first snapshot keeps the hook settings.
	if _, _, err := c.Restore(ctx, ws, 1, false); err != nil {
		t.Fatal(err)
	}
	if tree(t, root)[".claude/settings.local.json"] == "" {
		t.Fatal("hook settings were removed by a restore")
	}
}

// gitDirFiles maps every entry of root/.git (relative to .git) to its type and content: files by hash,
// symbolic links by target, folders by name, so an added link or empty folder is noticed too.
func gitDirFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	gitDir := filepath.Join(root, ".git")
	out := map[string]string{}
	err := filepath.WalkDir(gitDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(gitDir, p)
		rel = filepath.ToSlash(rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = "link " + target
		case d.IsDir():
			out[rel] = "dir"
		case d.Type().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = fmt.Sprintf("file %x", sha256.Sum256(b))
		default:
			out[rel] = "other " + d.Type().String()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("cannot read the user's .git: %v", err)
	}
	return out
}

func diffKeys(a, b map[string]string) []string {
	var d []string
	for k, v := range a {
		if b[k] != v {
			d = append(d, "changed or removed: "+k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			d = append(d, "added: "+k)
		}
	}
	sort.Strings(d)
	return d
}
