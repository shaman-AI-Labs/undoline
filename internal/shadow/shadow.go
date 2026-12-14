// Package shadow keeps snapshots of a workspace in a private git repository outside the workspace.
//
// The workspace's own .git (if any) is never read or written: every command runs with an explicit
// --git-dir pointing into Undoline's data directory and with the user's git configuration disabled.
package shadow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/shaman-ai-labs/undoline/internal/datadir"
)

// Ref is the branch that chains a workspace's snapshots.
const Ref = "refs/heads/undl"

// DefaultExcludes are never snapshotted: dependency and build folders that are large and reproducible.
// Agent hook settings are excluded too, so that undoing a step can never switch recording off.
var DefaultExcludes = []string{"node_modules/", ".venv/", "venv/", "__pycache__/", "target/", "dist/", ".undoline/",
	"/.claude/settings.local.json", "/.codex/hooks.json", "/.gemini/settings.json", "/.github/hooks/undoline.json",
	"*.undl-backup-*", "*.undl-tmp"}

// gitBin finds git even when an agent runs hooks with an empty or cleaned environment (no PATH).
var gitBin = func() string {
	if p, err := exec.LookPath("git"); err == nil {
		return p
	}
	for _, p := range []string{"/usr/bin/git", "/usr/local/bin/git", "/opt/homebrew/bin/git", "/bin/git",
		`C:\Program Files\Git\cmd\git.exe`, `C:\Program Files\Git\bin\git.exe`} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return "git"
}()

// Repo is the shadow repository of one workspace.
type Repo struct {
	GitDir string // inside Undoline's data directory
	Work   string // the workspace root
}

// Snap is the result of a snapshot.
type Snap struct {
	Commit  string
	Changed bool // false when the tree equals the previous snapshot (no new commit was made)
}

// Change is one path that differs between two snapshots.
type Change struct {
	Status string // A, M, D, T
	Path   string
	Mode   string // mode in the newer snapshot ("" when deleted)
}

func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue // e.g. GIT_INDEX_FILE from a surrounding git hook must not leak into the shadow repo
		}
		env = append(env, kv)
	}
	if os.Getenv("PATH") == "" {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin:/opt/homebrew/bin")
	}
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1",
		"GIT_AUTHOR_NAME=undl", "GIT_AUTHOR_EMAIL=undl@localhost.invalid",
		"GIT_COMMITTER_NAME=undl", "GIT_COMMITTER_EMAIL=undl@localhost.invalid", "LC_ALL=C")
}

func (r Repo) git(ctx context.Context, stdin []byte, args ...string) (string, error) {
	full := append([]string{"--git-dir=" + r.GitDir, "--work-tree=" + r.Work}, args...)
	c := exec.CommandContext(ctx, gitBin, full...)
	c.Dir = r.Work
	c.Env = cleanEnv()
	c.WaitDelay = time.Second
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	if ctx.Err() != nil {
		// A killed git can leave its lock behind; the caller holds Undoline's workspace lock, so it is ours.
		os.Remove(filepath.Join(r.GitDir, "index.lock"))
		return "", fmt.Errorf("git %s: %w", args[0], ctx.Err())
	}
	if err != nil {
		return out.String(), fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// Exists reports whether the shadow repository has been created.
func (r Repo) Exists() bool {
	_, err := os.Stat(filepath.Join(r.GitDir, "HEAD"))
	return err == nil
}

// Init creates the shadow repository (idempotent) and returns nested git repositories that are not covered.
func (r Repo) Init(ctx context.Context) ([]string, error) {
	if err := os.MkdirAll(filepath.Dir(r.GitDir), 0o700); err != nil {
		return nil, err
	}
	if !r.Exists() {
		c := exec.CommandContext(ctx, gitBin, "init", "-q", "--bare", r.GitDir)
		c.Env = cleanEnv()
		if out, err := c.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("git init: %v: %s", err, out)
		}
	}
	for _, kv := range [][2]string{
		{"core.bare", "false"}, {"feature.manyFiles", "true"}, {"core.untrackedCache", "true"}, {"core.fsmonitor", "false"},
		{"gc.auto", "0"}, {"maintenance.auto", "false"}, {"core.autocrlf", "false"}, {"core.safecrlf", "false"},
		{"commit.gpgSign", "false"}, {"core.hooksPath", os.DevNull}, {"core.excludesFile", filepath.Join(r.Work, ".undlignore")},
		{"core.quotePath", "false"}, {"core.longpaths", "true"}, // longpaths: Windows paths over 260 characters
	} {
		if _, err := r.git(ctx, nil, "config", kv[0], kv[1]); err != nil {
			return nil, err
		}
	}
	if _, err := r.git(ctx, nil, "symbolic-ref", "HEAD", Ref); err != nil {
		return nil, err
	}
	nested := r.findNestedRepos()
	excl := append([]string{"# written by undl: defaults, then nested git repositories (not covered by undo)"}, DefaultExcludes...)
	for _, n := range nested {
		excl = append(excl, "/"+n+"/")
	}
	if err := os.MkdirAll(filepath.Join(r.GitDir, "info"), 0o700); err != nil {
		return nil, err
	}
	return nested, os.WriteFile(filepath.Join(r.GitDir, "info", "exclude"), []byte(strings.Join(excl, "\n")+"\n"), 0o600)
}

func (r Repo) findNestedRepos() []string {
	skip := map[string]bool{}
	for _, d := range DefaultExcludes {
		if strings.HasSuffix(d, "/") {
			skip[strings.Trim(d, "/")] = true
		}
	}
	var nested []string
	filepath.WalkDir(r.Work, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || p == r.Work {
			return nil
		}
		if d.Name() == ".git" || skip[d.Name()] {
			return filepath.SkipDir
		}
		if _, e := os.Lstat(filepath.Join(p, ".git")); e == nil {
			rel, _ := filepath.Rel(r.Work, p)
			nested = append(nested, filepath.ToSlash(rel))
			return filepath.SkipDir
		}
		return nil
	})
	sort.Strings(nested)
	return nested
}

// Head returns the latest snapshot commit, or "" before the first snapshot.
func (r Repo) Head(ctx context.Context) (string, error) {
	out, err := r.git(ctx, nil, "rev-parse", "-q", "--verify", Ref+"^{commit}")
	if err != nil {
		if out == "" && strings.Contains(err.Error(), "exit status 1") {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Snapshot records the workspace. With paths == nil every file is scanned; otherwise only the given
// paths (absolute or relative to the workspace) are refreshed, which is much faster for single-file edits.
func (r Repo) Snapshot(ctx context.Context, paths []string, msg string) (Snap, error) {
	if paths == nil {
		if _, err := r.git(ctx, nil, "add", "-A", "--ignore-errors", "--", "."); err != nil {
			// --ignore-errors still exits non-zero when a file is unreadable; the rest is staged.
			if ctx.Err() != nil || !strings.Contains(err.Error(), "exit status") {
				return Snap{}, err
			}
		}
	} else if err := r.refreshPaths(ctx, paths); err != nil {
		return Snap{}, err
	}
	tree, err := r.git(ctx, nil, "write-tree")
	if err != nil {
		return Snap{}, err
	}
	tree = strings.TrimSpace(tree)
	head, err := r.Head(ctx)
	if err != nil {
		return Snap{}, err
	}
	if head != "" {
		ht, err := r.git(ctx, nil, "rev-parse", head+"^{tree}")
		if err != nil {
			return Snap{}, err
		}
		if strings.TrimSpace(ht) == tree {
			return Snap{Commit: head}, nil
		}
	}
	args := []string{"commit-tree", tree, "-m", msg}
	if head != "" {
		args = append(args, "-p", head)
	}
	commit, err := r.git(ctx, nil, args...)
	if err != nil {
		return Snap{}, err
	}
	commit = strings.TrimSpace(commit)
	upd := []string{"update-ref", Ref, commit}
	if head != "" {
		upd = append(upd, head)
	}
	if _, err := r.git(ctx, nil, upd...); err != nil {
		return Snap{}, err
	}
	return Snap{Commit: commit, Changed: true}, nil
}

// refreshPaths updates the index for a few paths: present files are added, missing ones removed,
// and untracked files that the ignore rules exclude are skipped.
func (r Repo) refreshPaths(ctx context.Context, paths []string) error {
	var rel []string
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			p = filepath.Join(r.Work, p)
		}
		p = filepath.Clean(p)
		if canon, err := datadir.CanonicalPath(p); err == nil {
			p = canon // the caller may reach the project through a symlink (on macOS, /var is /private/var)
		}
		rp, err := filepath.Rel(r.Work, p)
		if err != nil || rp == "." || !datadir.Within(r.Work, p) {
			continue // outside the workspace (a name like "..notes" is inside and is kept)
		}
		if fi, err := os.Lstat(p); err == nil && fi.IsDir() {
			return r.fullAdd(ctx) // a directory: fall back to a full scan
		}
		rel = append(rel, filepath.ToSlash(rp))
	}
	if len(rel) == 0 {
		return nil
	}
	ignored := map[string]bool{}
	out, err := r.git(ctx, []byte(strings.Join(rel, "\x00")+"\x00"), "check-ignore", "--stdin", "-z")
	if err != nil && out == "" && !strings.Contains(err.Error(), "exit status 1") {
		return err
	}
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			ignored[p] = true
		}
	}
	var keep []string
	for _, p := range rel {
		if !ignored[p] && !strings.HasPrefix(p, ".git/") && p != ".git" {
			keep = append(keep, p)
		}
	}
	if len(keep) == 0 {
		return nil
	}
	_, err = r.git(ctx, []byte(strings.Join(keep, "\x00")+"\x00"), "update-index", "--add", "--remove", "-z", "--stdin")
	return err
}

func (r Repo) fullAdd(ctx context.Context) error {
	_, err := r.git(ctx, nil, "add", "-A", "--ignore-errors", "--", ".")
	if err != nil && ctx.Err() == nil && strings.Contains(err.Error(), "exit status") {
		return nil
	}
	return err
}

// Changes lists the paths that differ from snapshot a to snapshot b (a may be "" for "nothing").
func (r Repo) Changes(ctx context.Context, a, b string) ([]Change, error) {
	if a == "" {
		empty, err := r.emptyTree(ctx)
		if err != nil {
			return nil, err
		}
		a = empty
	}
	out, err := r.git(ctx, nil, "diff-tree", "-r", "--no-renames", "--raw", "-z", a, b)
	if err != nil {
		return nil, err
	}
	var ch []Change
	parts := strings.Split(out, "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(parts[i], ":"))
		if len(meta) < 5 {
			continue
		}
		c := Change{Status: meta[4][:1], Path: parts[i+1]}
		if c.Status != "D" {
			c.Mode = meta[1]
		}
		ch = append(ch, c)
	}
	return ch, nil
}

// Diff returns a unified diff (or a --stat summary) between two snapshots.
func (r Repo) Diff(ctx context.Context, a, b string, stat bool) (string, error) {
	args := []string{"diff", "--no-color", "--no-ext-diff", "--no-renames"}
	if stat {
		args = append(args, "--stat")
	}
	if a == "" {
		empty, err := r.emptyTree(ctx)
		if err != nil {
			return "", err
		}
		a = empty
	}
	return r.git(ctx, nil, append(args, a, b)...)
}

func (r Repo) emptyTree(ctx context.Context) (string, error) {
	out, err := r.git(ctx, []byte{}, "mktree")
	return strings.TrimSpace(out), err
}

// TreeOf returns the tree id of a snapshot.
func (r Repo) TreeOf(ctx context.Context, commit string) (string, error) {
	out, err := r.git(ctx, nil, "rev-parse", commit+"^{tree}")
	return strings.TrimSpace(out), err
}

// RestoreResult describes a restore.
type RestoreResult struct {
	Safety  Snap     // the state just before the restore (restore it to undo the restore)
	After   Snap     // the state after the restore
	Changes []Change // what was changed, relative to the safety snapshot
	Exact   bool     // the workspace now matches the target snapshot exactly
	Skipped []string // nested repositories (gitlinks) that were left alone
}

// Plan takes a safety snapshot and lists what a restore to target would change, without touching files.
func (r Repo) Plan(ctx context.Context, target string) (Snap, []Change, error) {
	safety, err := r.Snapshot(ctx, nil, "undl: state before restore")
	if err != nil {
		return Snap{}, nil, err
	}
	ch, err := r.Changes(ctx, safety.Commit, target)
	return safety, ch, err
}

// Restore makes the workspace match the target snapshot. Files Undoline does not track (ignored files)
// are never touched. A safety snapshot is taken first, so every restore can itself be undone.
func (r Repo) Restore(ctx context.Context, target, label string) (RestoreResult, error) {
	var res RestoreResult
	safety, changes, err := r.Plan(ctx, target)
	if err != nil {
		return res, err
	}
	res.Safety, res.Changes = safety, changes
	var checkout []string
	var dirs []string
	for _, c := range changes {
		if c.Mode == "160000" {
			res.Skipped = append(res.Skipped, c.Path)
			continue
		}
		abs := filepath.Join(r.Work, filepath.FromSlash(c.Path))
		switch c.Status {
		case "D":
			if err := os.Remove(abs); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return res, fmt.Errorf("remove %s: %w", c.Path, err)
			}
			dirs = append(dirs, filepath.Dir(abs))
		case "T":
			os.Remove(abs)
			checkout = append(checkout, c.Path)
		default:
			checkout = append(checkout, c.Path)
		}
	}
	pruneEmptyDirs(r.Work, dirs)
	if len(checkout) > 0 {
		// A path that is a directory now but a file in the target must be cleared first.
		for _, p := range checkout {
			abs := filepath.Join(r.Work, filepath.FromSlash(p))
			if fi, err := os.Lstat(abs); err == nil && fi.IsDir() {
				if err := os.Remove(abs); err != nil {
					return res, fmt.Errorf("%s is a non-empty directory in the way of a restored file", p)
				}
			}
		}
		if _, err := r.git(ctx, []byte(strings.Join(checkout, "\x00")+"\x00"), "checkout", target,
			"--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return res, err
		}
	}
	after, err := r.Snapshot(ctx, nil, "undl: restored to "+label)
	if err != nil {
		return res, err
	}
	res.After = after
	at, err1 := r.TreeOf(ctx, after.Commit)
	tt, err2 := r.TreeOf(ctx, target)
	res.Exact = err1 == nil && err2 == nil && at == tt
	return res, nil
}

func pruneEmptyDirs(root string, dirs []string) {
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		for d != root && strings.HasPrefix(d, root+string(filepath.Separator)) {
			if os.Remove(d) != nil { // fails when not empty: stop climbing
				break
			}
			d = filepath.Dir(d)
		}
	}
}

// Lock takes the workspace's exclusive lock, waiting until ctx expires. The lock is held by the operating
// system on an open file, so it is released even if the process dies.
func Lock(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		ok, err := tryLock(f)
		if ok {
			return func() { unlockFile(f); f.Close() }, nil
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("workspace is busy: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}
