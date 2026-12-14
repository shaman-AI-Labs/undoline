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
	"path"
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
	"/.undlignore", "*.undl-backup*", "*.undl-tmp*"}

// attributes switch off every git content conversion (line endings, ident, filters, encodings), so a
// snapshot keeps the exact bytes of each file and a restore writes them back unchanged. $GIT_DIR/info/attributes
// takes precedence over the project's own .gitattributes.
const attributes = "* -text -ident -filter -working-tree-encoding\n"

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
	// Unreadable lists paths whose current content could not be read (permissions, a nested repository
	// without commits); a folder ends with "/". The snapshot holds their last readable content, if any.
	Unreadable []string
}

// Change is one path that differs between two snapshots.
type Change struct {
	Status  string // A, M, D, T
	Path    string
	Mode    string // mode in the newer snapshot ("" when deleted)
	OldMode string // mode in the older snapshot ("" when added)
}

// GitError is a failed git command, with what git wrote to stderr.
type GitError struct {
	Args   []string
	Err    error
	Stderr string
}

func (e *GitError) Error() string {
	return fmt.Sprintf("git %s: %v: %s", e.Args[0], e.Err, strings.TrimSpace(e.Stderr))
}

func (e *GitError) Unwrap() error { return e.Err }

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
	return r.gitEnv(ctx, stdin, nil, args...)
}

func (r Repo) gitEnv(ctx context.Context, stdin []byte, env []string, args ...string) (string, error) {
	full := append([]string{"--git-dir=" + r.GitDir, "--work-tree=" + r.Work}, args...)
	c := exec.CommandContext(ctx, gitBin, full...)
	c.Dir = r.Work
	c.Env = append(cleanEnv(), env...) // for duplicate keys the last value wins
	c.WaitDelay = time.Second
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	if ctx.Err() != nil {
		// A lock file a killed git leaves behind is removed by Prepare, under the workspace lock.
		return "", fmt.Errorf("git %s: %w", args[0], ctx.Err())
	}
	if err != nil {
		return out.String(), &GitError{Args: args, Err: err, Stderr: errb.String()}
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
		{"core.bare", "false"}, {"feature.manyFiles", "true"}, {"core.untrackedCache", "true"},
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
	if err := os.WriteFile(filepath.Join(r.GitDir, "info", "exclude"), []byte(strings.Join(excl, "\n")+"\n"), 0o600); err != nil {
		return nil, err
	}
	return nested, r.Prepare(ctx)
}

// Prepare must be called with the workspace lock held, before using the repository. It removes lock files a
// killed git left behind (only Undoline writes to the shadow repository, and only under the workspace lock,
// so any lock file found now is stale) and brings settings of repositories made by older versions up to date.
func (r Repo) Prepare(ctx context.Context) error {
	for _, l := range []string{"index.lock", filepath.FromSlash(Ref) + ".lock", "HEAD.lock", "config.lock", "packed-refs.lock"} {
		os.Remove(filepath.Join(r.GitDir, l))
	}
	info := filepath.Join(r.GitDir, "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return err
	}
	attr := filepath.Join(info, "attributes")
	marker := filepath.Join(info, "undl-renormalize")
	if b, err := os.ReadFile(attr); err != nil || string(b) != attributes {
		if err := os.WriteFile(attr, []byte(attributes), 0o600); err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(r.GitDir, "index")); err == nil {
			// The index of an older shadow repository may hold content converted by the project's
			// .gitattributes; it is hashed again, byte for byte, before the next snapshot.
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				return err
			}
		}
	}
	if _, err := os.Stat(marker); err == nil {
		if _, err := r.git(ctx, nil, "add", "--renormalize", "--ignore-errors", "--", "."); err != nil && ctx.Err() != nil {
			return err // retried next time; any other failure leaves files to the next full snapshot
		}
		os.Remove(marker)
	}
	excl := filepath.Join(info, "exclude")
	b, err := os.ReadFile(excl)
	if err != nil {
		return nil // not initialized yet: Init writes it
	}
	have := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") {
		have[strings.TrimSpace(l)] = true
	}
	var missing []string
	for _, d := range DefaultExcludes {
		if !have[d] {
			missing = append(missing, d)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	text := strings.TrimRight(string(b), "\n") + "\n" + strings.Join(missing, "\n") + "\n"
	return os.WriteFile(excl, []byte(text), 0o600)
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
	var unreadable []string
	if paths == nil {
		var err error
		if unreadable, err = r.fullAdd(ctx); err != nil {
			return Snap{}, err
		}
	} else if err := r.refreshPaths(ctx, paths); err != nil {
		return Snap{}, err
	}
	snap, err := r.commit(ctx, msg)
	snap.Unreadable = unreadable
	return snap, err
}

func (r Repo) commit(ctx context.Context, msg string) (Snap, error) {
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
			_, err := r.fullAdd(ctx) // a directory: fall back to a full scan
			return err
		}
		rel = append(rel, filepath.ToSlash(rp))
	}
	if len(rel) == 0 {
		return nil
	}
	ignored, err := r.checkIgnore(ctx, rel, false)
	if err != nil {
		return err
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

// fullAdd stages the whole workspace. Paths that cannot be read are skipped and returned; any other git
// failure (a full disk, a corrupt repository) is an error.
func (r Repo) fullAdd(ctx context.Context) ([]string, error) {
	if err := r.untrackIgnored(ctx); err != nil {
		return nil, err
	}
	_, err := r.git(ctx, nil, "add", "-A", "--ignore-errors", "--", ".")
	if err == nil {
		return nil, nil
	}
	var ge *GitError
	if ctx.Err() != nil || !errors.As(err, &ge) {
		return nil, err
	}
	unreadable, ok := parseAddErrors(ge.Stderr)
	if !ok || len(unreadable) == 0 {
		return nil, err
	}
	return unreadable, nil
}

// untrackIgnored drops files from the index that the ignore rules exclude now, for example a file added to
// .undlignore after it was first snapshotted: from then on it is neither snapshotted nor restored.
func (r Repo) untrackIgnored(ctx context.Context) error {
	out, err := r.git(ctx, nil, "ls-files", "-z", "--cached", "--ignored", "--exclude-standard")
	if err != nil || out == "" {
		return err
	}
	_, err = r.git(ctx, []byte(out), "update-index", "--force-remove", "-z", "--stdin")
	return err
}

// parseAddErrors reads what `git add --ignore-errors` wrote (LC_ALL=C) and returns the paths it could not
// read. ok is false when it also reports a problem that is not about one unreadable path.
func parseAddErrors(stderr string) (paths []string, ok bool) {
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	quoted := func(line, prefix, open, close string) (string, bool) {
		if !strings.HasPrefix(line, prefix) {
			return "", false
		}
		rest := line[len(prefix):]
		if !strings.HasPrefix(rest, open) {
			return "", false
		}
		rest = rest[len(open):]
		i := strings.LastIndex(rest, close)
		if i < 0 {
			return "", false
		}
		return rest[:i], true
	}
	ok = true
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimRight(line, "\r")
		if p, found := quoted(line, "warning: could not open directory ", "'", "':"); found {
			add(strings.TrimSuffix(p, "/") + "/")
			continue
		}
		if p, found := quoted(line, "error: unable to index file ", "'", "'"); found {
			add(p)
			continue
		}
		if p, found := quoted(line, "error: open(", `"`, `"):`); found {
			add(p)
			continue
		}
		if p, found := quoted(line, "error: ", "'", "' does not have a commit checked out"); found {
			add(p)
			continue
		}
		switch {
		case line == "", strings.HasPrefix(line, "warning:"), strings.HasPrefix(line, "hint:"),
			line == "fatal: adding files failed":
		case strings.HasPrefix(line, "error:"), strings.HasPrefix(line, "fatal:"):
			ok = false
		default:
			// "<path>: Permission denied": a file inside a folder that cannot be listed or read.
			if i := strings.LastIndex(line, ": "); i > 0 {
				add(line[:i])
			} else {
				ok = false
			}
		}
	}
	return paths, ok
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
		if c.Status != "A" {
			c.OldMode = meta[0]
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

// Skip is a path a restore leaves alone, and why.
type Skip struct {
	Path   string
	Reason string // "nested repository" or "ignored"
}

// RestoreResult describes a restore.
type RestoreResult struct {
	Safety  Snap     // the state just before the restore (restore it to undo the restore)
	After   Snap     // the state after the restore
	Changes []Change // what was changed, relative to the safety snapshot
	Exact   bool     // the workspace now matches the target snapshot exactly
	Skipped []Skip   // paths that were left alone
}

// RestorePlan is what a restore to Target would change, worked out against Safety, a snapshot of the
// current state.
type RestorePlan struct {
	Target  string
	Safety  Snap
	Changes []Change
	Skipped []Skip
}

// ErrUnsafe marks a restore that was refused before any file was touched.
var ErrUnsafe = errors.New("nothing was changed")

// Plan takes a safety snapshot and works out what a restore to target would change, without touching any
// file. It refuses (with an error wrapping ErrUnsafe) a restore that could not be carried out completely, or
// that would overwrite content the safety snapshot could not save.
func (r Repo) Plan(ctx context.Context, target string) (RestorePlan, error) {
	plan := RestorePlan{Target: target}
	safety, err := r.Snapshot(ctx, nil, "undl: state before restore")
	if err != nil {
		return plan, err
	}
	plan.Safety = safety
	all, err := r.Changes(ctx, safety.Commit, target)
	if err != nil {
		return plan, err
	}
	paths := make([]string, len(all))
	for i, c := range all {
		paths[i] = c.Path
	}
	ignored, err := r.ignoredNow(ctx, paths)
	if err != nil {
		return plan, err
	}
	gitlinks := map[string]bool{}
	for _, c := range all {
		if c.Mode == "160000" || c.OldMode == "160000" {
			gitlinks[c.Path] = true
		}
	}
	inNested := r.nestedChecker(gitlinks)
	for _, c := range all {
		switch {
		case gitlinks[c.Path] || inNested(c.Path):
			plan.Skipped = append(plan.Skipped, Skip{c.Path, "nested repository"})
		case ignored[c.Path]:
			plan.Skipped = append(plan.Skipped, Skip{c.Path, "ignored"})
		default:
			plan.Changes = append(plan.Changes, c)
		}
	}
	return plan, r.check(plan)
}

// nestedChecker reports whether a path lies inside a nested git repository: under a gitlink, or under a
// folder that holds a .git now (also a repository without commits, which git cannot record as a gitlink).
func (r Repo) nestedChecker(gitlinks map[string]bool) func(string) bool {
	known := map[string]bool{}
	return func(p string) bool {
		for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
			nested, ok := known[dir]
			if !ok {
				_, err := os.Lstat(filepath.Join(r.Work, filepath.FromSlash(dir), ".git"))
				nested = gitlinks[dir] || err == nil
				known[dir] = nested
			}
			if nested {
				return true
			}
		}
		return false
	}
}

// ignoredNow returns which paths the ignore rules exclude now, whether or not they were snapshotted before.
func (r Repo) ignoredNow(ctx context.Context, paths []string) (map[string]bool, error) {
	return r.checkIgnore(ctx, paths, true)
}

// checkIgnore returns which of paths the ignore rules exclude. With noIndex, a path counts even when it is
// in the index; without it, tracked paths are never reported as ignored.
func (r Repo) checkIgnore(ctx context.Context, paths []string, noIndex bool) (map[string]bool, error) {
	ignored := map[string]bool{}
	if len(paths) == 0 {
		return ignored, nil
	}
	args := []string{"check-ignore", "--stdin", "-z"}
	if noIndex {
		args = append(args, "--no-index")
	}
	// check-ignore refuses literal pathspecs (exit 128), which every other command here uses. Without them, a
	// leading ":" would be read as pathspec magic; "./" in front of every path keeps names literal.
	in := make([]string, len(paths))
	for i, p := range paths {
		in[i] = "./" + p
	}
	out, err := r.gitEnv(ctx, []byte(strings.Join(in, "\x00")+"\x00"), []string{"GIT_LITERAL_PATHSPECS=0"}, args...)
	if err != nil {
		var ge *GitError
		var ee *exec.ExitError
		if !errors.As(err, &ge) || !errors.As(ge.Err, &ee) || ee.ExitCode() != 1 { // 1 = none is ignored
			return nil, err
		}
	}
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			ignored[strings.TrimPrefix(p, "./")] = true
		}
	}
	return ignored, nil
}

// check verifies, before any file is touched, that a plan can be applied completely and that everything it
// overwrites is saved in the safety snapshot.
func (r Repo) check(p RestorePlan) error {
	unsafe := func(format string, a ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrUnsafe}, a...)...)
	}
	for _, c := range p.Changes {
		for _, u := range p.Safety.Unreadable {
			if c.Path == u || strings.HasSuffix(u, "/") && strings.HasPrefix(c.Path, u) || strings.HasPrefix(u, c.Path+"/") {
				return unsafe("%s cannot be read, so its current content could not be saved and a restore could not be undone; "+
					"fix its permissions (or add it to .undlignore) and try again", strings.TrimSuffix(u, "/"))
			}
		}
	}
	deleted := map[string]bool{}
	for _, c := range p.Changes {
		if c.Status == "D" {
			deleted[c.Path] = true
		}
	}
	for _, c := range p.Changes {
		if c.Status == "D" {
			continue
		}
		// Every parent must be a real folder, or something the restore deletes first.
		for dir := path.Dir(c.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
			fi, err := os.Lstat(filepath.Join(r.Work, filepath.FromSlash(dir)))
			if err != nil || fi.IsDir() || deleted[dir] {
				continue
			}
			return unsafe("%s is in the way of %s; move it and try again", dir, c.Path)
		}
		abs := filepath.Join(r.Work, filepath.FromSlash(c.Path))
		fi, err := os.Lstat(abs)
		if err != nil || !fi.IsDir() {
			continue
		}
		// A folder where the target has a file: it may only hold files the restore deletes.
		var stray string
		filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				stray = p
				return filepath.SkipAll
			}
			if d.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(r.Work, p)
			if !deleted[filepath.ToSlash(rel)] {
				stray = p
				return filepath.SkipAll
			}
			return nil
		})
		if stray != "" {
			rel, _ := filepath.Rel(r.Work, stray)
			return unsafe("the folder %s is where a restored file goes, and it holds %s, which Undoline does not track; move it and try again",
				c.Path, filepath.ToSlash(rel))
		}
	}
	return nil
}

// Apply carries out a plan made by Plan, which must have been made under the same workspace lock.
func (r Repo) Apply(ctx context.Context, p RestorePlan, label string) (RestoreResult, error) {
	res := RestoreResult{Safety: p.Safety, Changes: p.Changes, Skipped: p.Skipped}
	var checkout, dirs []string
	for _, c := range p.Changes {
		abs := filepath.Join(r.Work, filepath.FromSlash(c.Path))
		switch c.Status {
		case "D":
			if err := os.Remove(abs); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return res, fmt.Errorf("remove %s: %w", c.Path, err)
			}
			dirs = append(dirs, filepath.Dir(abs))
		case "T":
			if err := os.Remove(abs); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return res, fmt.Errorf("replace %s: %w", c.Path, err)
			}
			checkout = append(checkout, c.Path)
		default:
			checkout = append(checkout, c.Path)
		}
	}
	pruneEmptyDirs(r.Work, dirs)
	if len(checkout) > 0 {
		for _, c := range checkout {
			abs := filepath.Join(r.Work, filepath.FromSlash(c))
			if fi, err := os.Lstat(abs); err == nil && fi.IsDir() {
				if err := removeEmptyTree(abs); err != nil {
					return res, fmt.Errorf("%s is a folder in the way of a restored file: %w", c, err)
				}
			}
		}
		if _, err := r.git(ctx, []byte(strings.Join(checkout, "\x00")+"\x00"), "checkout", p.Target,
			"--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return res, err
		}
	}
	after, err := r.Snapshot(ctx, nil, "undl: restored to "+label)
	if err != nil {
		return res, err
	}
	res.After = after
	res.Exact = r.matches(ctx, after.Commit, p.Target, p.Skipped)
	return res, nil
}

// matches reports whether two snapshots are equal apart from the paths a restore deliberately left alone.
func (r Repo) matches(ctx context.Context, a, b string, skipped []Skip) bool {
	diff, err := r.Changes(ctx, a, b)
	if err != nil {
		return false
	}
	left := map[string]bool{}
	for _, s := range skipped {
		left[s.Path] = true
	}
	for _, d := range diff {
		ok := false
		for p := d.Path; p != "." && p != "/" && !ok; p = path.Dir(p) {
			ok = left[p]
		}
		if !ok {
			return false
		}
	}
	return true
}

// removeEmptyTree removes a folder that holds only (empty) folders; it fails, removing nothing more, on a file.
func removeEmptyTree(dir string) error {
	var dirs []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return fmt.Errorf("it holds %s", p)
		}
		dirs = append(dirs, p)
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err != nil {
			return err
		}
	}
	return nil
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
