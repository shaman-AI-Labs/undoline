package core_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/shaman-ai-labs/undoline/internal/core"
	"github.com/shaman-ai-labs/undoline/internal/shadow"
	"github.com/shaman-ai-labs/undoline/internal/store"
)

// fullStep records one step whose changes are made by change (a shell-like step: full snapshots).
func fullStep(t *testing.T, c *core.Core, ws *store.Workspace, id string, change func()) int64 {
	t.Helper()
	ctx := context.Background()
	st := core.Step{Agent: "t", Tool: "Bash", ToolUseID: id, Summary: "Bash: " + id}
	n, err := c.BeginStep(ctx, ws, st)
	if err != nil {
		t.Fatal(err)
	}
	change()
	if err := c.EndStep(ctx, ws, st, true); err != nil {
		t.Fatal(err)
	}
	return n
}

func initWS(t *testing.T, c *core.Core, root string) *store.Workspace {
	t.Helper()
	res, err := c.Init(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	return &res.Workspace
}

// userGit runs the user's own git in dir, isolated from the caller's git environment.
func userGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// gitEnv is the test process environment without GIT_* variables (a git hook running the tests sets
// GIT_DIR and GIT_INDEX_FILE, which would point the test's git at the developer's repository).
func gitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return append(env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t",
		"GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
}

func skipIfPermissionsIgnored(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read and write anything")
	}
}

func TestUnreadableFileBlocksRestore(t *testing.T) {
	skipIfPermissionsIgnored(t)
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "db.txt", "v1\n")
	ws := initWS(t, c, root)
	id := fullStep(t, c, ws, "s", func() { write(t, root, "db.txt", "v2\n") })
	write(t, root, "db.txt", "v3\n") // newer content that no snapshot holds
	p := filepath.Join(root, "db.txt")
	os.Chmod(p, 0o000)
	defer os.Chmod(p, 0o644)

	before, _ := c.Store.Count(ctx, ws.ID)
	_, _, err := c.Restore(ctx, ws, id, false)
	if !errors.Is(err, shadow.ErrUnsafe) || !strings.Contains(err.Error(), "db.txt") {
		t.Fatalf("restore over an unreadable file was not refused: %v", err)
	}
	os.Chmod(p, 0o644)
	if b, _ := os.ReadFile(p); string(b) != "v3\n" {
		t.Fatalf("unreadable file was overwritten: %q", b)
	}
	if after, _ := c.Store.Count(ctx, ws.ID); after != before {
		t.Fatal("a refused restore must not be recorded as a step")
	}
}

func TestFolderInTheWayIsRefusedBeforeAnyChange(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, ".gitignore", "*.log\n")
	write(t, root, "x", "a file\n")
	ws := initWS(t, c, root)
	id := fullStep(t, c, ws, "s", func() {
		os.Remove(filepath.Join(root, "x"))
		write(t, root, "x/a", "tracked\n")
		write(t, root, "x/run.log", "ignored, not saved by Undoline\n")
	})
	write(t, root, "human.txt", "written by hand, not recorded yet\n")
	_, _, err := c.Restore(ctx, ws, id, false)
	if !errors.Is(err, shadow.ErrUnsafe) || !strings.Contains(err.Error(), "run.log") {
		t.Fatalf("restore through a folder with untracked files was not refused: %v", err)
	}
	got := tree(t, root)
	if got["human.txt"] == "" || got["x/a"] == "" || got["x/run.log"] == "" {
		t.Fatalf("a refused restore changed files: %v", got)
	}
	// Without the ignored file in the way, the same restore works and is exact.
	os.Remove(filepath.Join(root, "x/run.log"))
	res, _, err := c.Restore(ctx, ws, id, false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Exact || tree(t, root)["x"] != "a file\n" {
		t.Fatalf("restore not exact: %+v %v", res, tree(t, root))
	}
}

func TestNestedRepositoryCreatedLaterIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "a.txt", "1\n")
	ws := initWS(t, c, root)
	id := fullStep(t, c, ws, "s", func() {
		write(t, root, "b-new.txt", "new\n")
		write(t, root, "lib/x.txt", "x\n")
		userGit(t, filepath.Join(root, "lib"), "init", "-q")
		userGit(t, filepath.Join(root, "lib"), "add", "-A")
		userGit(t, filepath.Join(root, "lib"), "commit", "-qm", "c")
		write(t, root, "empty/y.txt", "y\n")
		userGit(t, filepath.Join(root, "empty"), "init", "-q") // a repository without commits
	})
	res, _, err := c.Restore(ctx, ws, id, false)
	if err != nil {
		t.Fatal(err)
	}
	got := tree(t, root)
	if got["b-new.txt"] != "" || got["lib/x.txt"] != "x\n" || got["empty/y.txt"] != "y\n" {
		t.Fatalf("restore did not leave the nested repositories alone: %v", got)
	}
	found := false
	for _, s := range res.Skipped {
		found = found || s.Path == "lib" && s.Reason == "nested repository"
	}
	if !found {
		t.Fatalf("skipped = %+v", res.Skipped)
	}
}

func TestRestoreKeepsExactBytesDespiteGitattributes(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, ".gitattributes", "* text=auto\n*.dat eol=crlf\n")
	write(t, root, "win.txt", "a\r\nb\r\n")
	write(t, root, "data.dat", "x\ny\n")
	initial := tree(t, root)
	ws := initWS(t, c, root)
	id := fullStep(t, c, ws, "s", func() {
		write(t, root, "win.txt", "changed\n")
		write(t, root, "data.dat", "changed\n")
	})
	res, _, err := c.Restore(ctx, ws, id, false)
	if err != nil {
		t.Fatal(err)
	}
	same(t, tree(t, root), initial)
	if !res.Exact {
		t.Fatal("restore reported as not exact")
	}
}

func TestNewlyIgnoredFileIsNeitherRecordedNorRestored(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "a.txt", "1\n")
	write(t, root, "secret.env", "TOKEN=old\n")
	ws := initWS(t, c, root)
	write(t, root, ".undlignore", "secret.env\n")
	id := fullStep(t, c, ws, "s", func() {
		write(t, root, "a.txt", "2\n")
		write(t, root, "secret.env", "TOKEN=new\n")
	})
	head, _ := c.Repo(ws).Head(ctx)
	ch, _ := c.Repo(ws).Changes(ctx, "", head)
	for _, x := range ch {
		if x.Path == "secret.env" || x.Path == ".undlignore" {
			t.Fatalf("%s is still snapshotted", x.Path)
		}
	}
	res, _, err := c.Restore(ctx, ws, 1, false) // back to the initial snapshot
	if err != nil {
		t.Fatal(err)
	}
	if !res.Exact {
		t.Fatal("a restore that only left ignored files alone must count as exact")
	}
	got := tree(t, root)
	if got["a.txt"] != "1\n" || got["secret.env"] != "TOKEN=new\n" || got[".undlignore"] != "secret.env\n" {
		t.Fatalf("restore touched ignored files: %v", got)
	}
	_ = id
}

func TestStaleGitLocksAreCleared(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "a.txt", "1\n")
	ws := initWS(t, c, root)
	gitDir := c.Data.ShadowGitDir(ws.ID)
	os.WriteFile(filepath.Join(gitDir, "index.lock"), nil, 0o600)
	os.WriteFile(filepath.Join(gitDir, "refs", "heads", "undl.lock"), nil, 0o600)
	id := fullStep(t, c, ws, "s", func() { write(t, root, "a.txt", "2\n") })
	ev, _ := c.Store.Get(ctx, ws.ID, id)
	if ev.SnapBefore == "" || ev.SnapAfter == "" || ev.Note != "" {
		t.Fatalf("stale lock files stopped recording: %+v", ev)
	}
}

func TestFailedRestoreIsRecordedAndCanBeUndone(t *testing.T) {
	skipIfPermissionsIgnored(t)
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "dir/keep.txt", "k\n")
	write(t, root, "dir/gone.txt", "g\n")
	ws := initWS(t, c, root)
	id := fullStep(t, c, ws, "s", func() {
		os.Remove(filepath.Join(root, "dir/gone.txt"))
		write(t, root, "extra.txt", "e\n")
	})
	dir := filepath.Join(root, "dir")
	os.Chmod(dir, 0o555) // dir/gone.txt cannot be recreated
	defer os.Chmod(dir, 0o755)
	_, rid, err := c.Restore(ctx, ws, id, false)
	if err == nil || rid == 0 || !strings.Contains(err.Error(), "recorded as step") {
		t.Fatalf("failed restore: rid=%d err=%v", rid, err)
	}
	ev, _ := c.Store.Get(ctx, ws.ID, rid)
	if ev.Kind != "restore" || ev.Status != "failed" || ev.SnapBefore == "" {
		t.Fatalf("failed restore not recorded: %+v", ev)
	}
	os.Chmod(dir, 0o755)
	if _, _, err := c.Restore(ctx, ws, rid, false); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, root); got["extra.txt"] != "e\n" || got["dir/gone.txt"] != "" {
		t.Fatalf("undoing the failed restore did not bring the state back: %v", got)
	}
}

func TestInitRefusesFolderContainingAWorkspace(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "sub/a.txt", "1\n")
	if _, err := c.Init(ctx, filepath.Join(root, "sub")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Init(ctx, root); err == nil || !strings.Contains(err.Error(), "contains the workspace") {
		t.Fatalf("overlapping workspace accepted: %v", err)
	}
}

func TestRestoreRefusesChangedProject(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "a.txt", "1\n")
	ws := initWS(t, c, root)
	id := fullStep(t, c, ws, "s", func() { write(t, root, "a.txt", "2\n") })
	tree0, _, err := c.PlanRestore(ctx, ws, id, false)
	if err != nil {
		t.Fatal(err)
	}
	write(t, root, "a.txt", "3, saved after the preview\n")
	if _, _, err := c.RestoreAs(ctx, ws, id, false, "t", tree0); !errors.Is(err, core.ErrChanged) {
		t.Fatalf("restore went ahead on a changed project: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "3, saved after the preview\n" {
		t.Fatalf("file changed: %q", b)
	}
}

func TestEditOfIgnoredFileIsNotSnapshotted(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, ".gitignore", "*.env\n")
	write(t, root, "a.txt", "1\n")
	ws := initWS(t, c, root)
	st := core.Step{Agent: "t", Tool: "Edit", ToolUseID: "e", Paths: []string{filepath.Join(root, "local.env")}}
	if _, err := c.BeginStep(ctx, ws, st); err != nil {
		t.Fatal(err)
	}
	write(t, root, "local.env", "TOKEN=x\n")
	if err := c.EndStep(ctx, ws, st, true); err != nil {
		t.Fatal(err)
	}
	head, _ := c.Repo(ws).Head(ctx)
	ch, _ := c.Repo(ws).Changes(ctx, "", head)
	for _, x := range ch {
		if x.Path == "local.env" {
			t.Fatal("an ignored file edited by an agent was snapshotted")
		}
	}
}

func TestFolderThatBecameARepositoryIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, "sub/x", "v1\n")
	ws := initWS(t, c, root)
	id := fullStep(t, c, ws, "s", func() { write(t, root, "a.txt", "new\n") })
	// Later, sub becomes a repository of its own, with uncommitted work in it.
	userGit(t, filepath.Join(root, "sub"), "init", "-q")
	userGit(t, filepath.Join(root, "sub"), "add", "-A")
	userGit(t, filepath.Join(root, "sub"), "commit", "-qm", "c")
	write(t, root, "sub/x", "uncommitted work\n")
	fullStep(t, c, ws, "t", func() {})
	if _, _, err := c.Restore(ctx, ws, id, false); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, root); got["sub/x"] != "uncommitted work\n" || got["a.txt"] != "" {
		t.Fatalf("restore went into the nested repository: %v", got)
	}
}

func TestOlderShadowRepositoryIsRehashedExactly(t *testing.T) {
	ctx := context.Background()
	c, root := env(t)
	write(t, root, ".gitattributes", "* text=auto\n")
	write(t, root, "win.txt", "a\r\nb\r\n")
	ws := initWS(t, c, root)
	repo := c.Repo(ws)
	// Make it look like a repository from an older version: no attributes file, converted content.
	os.Remove(filepath.Join(c.Data.ShadowGitDir(ws.ID), "info", "attributes"))
	write(t, root, "win.txt", "c\r\nd\r\n")
	if _, err := repo.Snapshot(ctx, nil, "old version"); err != nil {
		t.Fatal(err)
	}
	id := fullStep(t, c, ws, "s", func() { write(t, root, "win.txt", "changed\n") })
	if _, _, err := c.Restore(ctx, ws, id, false); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, root)["win.txt"]; got != "c\r\nd\r\n" {
		t.Fatalf("restored bytes differ: %q", got)
	}
}

func TestFileNamesStartingWithAColon(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names cannot hold a colon")
	}
	ctx := context.Background()
	c, root := env(t)
	write(t, root, ".gitignore", "memory:\n")
	write(t, root, ":memory:", "v1\n")
	ws := initWS(t, c, root)
	st := core.Step{Agent: "t", Tool: "Edit", ToolUseID: "e", Paths: []string{filepath.Join(root, ":memory:")}}
	id, _ := c.BeginStep(ctx, ws, st)
	write(t, root, ":memory:", "v2\n")
	c.EndStep(ctx, ws, st, true)
	ev, _ := c.Store.Get(ctx, ws.ID, id)
	if strings.Join(ev.Files, ",") != "M :memory:" {
		t.Fatalf("files = %v", ev.Files)
	}
	if _, _, err := c.Restore(ctx, ws, id, false); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, root)[":memory:"]; got != "v1\n" {
		t.Fatalf(":memory: = %q", got)
	}
}
