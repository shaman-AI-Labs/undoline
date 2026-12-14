// Package core records agent steps with before/after snapshots and restores workspaces.
// It is agent-agnostic: adapters translate each agent's hook events into Step values.
package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/shaman-ai-labs/undoline/internal/datadir"
	"github.com/shaman-ai-labs/undoline/internal/shadow"
	"github.com/shaman-ai-labs/undoline/internal/store"
)

// Core ties the data directory, the event store and the shadow repositories together.
type Core struct {
	Data    datadir.Dir
	Store   *store.Store
	MinFree uint64 // below this many free bytes, snapshots are skipped (events are still recorded)
}

// Step is one agent action, as reported by an adapter.
type Step struct {
	Agent     string
	Session   string
	Tool      string
	ToolUseID string
	Summary   string
	Input     string   // already redacted by the adapter
	Paths     []string // files the step touches; nil means "unknown: scan the whole workspace" (used after the step)
}

// ErrNotInitialized means the folder is not inside a workspace registered with `undl init`.
var ErrNotInitialized = errors.New("not inside an Undoline workspace (run `undl init` in the project folder)")

// MaxFiles caps the number of changed paths stored per event.
const MaxFiles = 50

// Open resolves and opens Undoline's data directory.
func Open() (*Core, error) {
	d, err := datadir.Resolve()
	if err != nil {
		return nil, err
	}
	if err := d.Ensure(); err != nil {
		return nil, err
	}
	s, err := store.Open(d.DBPath())
	if err != nil {
		return nil, err
	}
	minFree := uint64(1024) << 20
	if v := os.Getenv("UNDL_MIN_FREE_MB"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			minFree = n << 20
		}
	}
	return &Core{Data: d, Store: s, MinFree: minFree}, nil
}

// Close releases the database.
func (c *Core) Close() error { return c.Store.Close() }

// Repo returns the shadow repository of a workspace.
func (c *Core) Repo(ws *store.Workspace) shadow.Repo {
	return shadow.Repo{GitDir: c.Data.ShadowGitDir(ws.ID), Work: ws.Root}
}

// InitResult reports what `undl init` did.
type InitResult struct {
	Workspace store.Workspace
	Nested    []string // nested git repositories, excluded from snapshots
	Snapshot  string
	Existing  bool
}

// Init registers a folder as a workspace and takes the first full snapshot.
func (c *Core) Init(ctx context.Context, dir string) (InitResult, error) {
	var res InitResult
	root, err := datadir.CanonicalPath(dir)
	if err != nil {
		return res, err
	}
	fi, err := os.Stat(root)
	if err != nil {
		return res, err
	}
	if !fi.IsDir() {
		return res, fmt.Errorf("%s is not a directory", root)
	}
	if outer, err := c.Store.FindWorkspace(ctx, root); err != nil {
		return res, err
	} else if outer != nil && outer.Root != root {
		return res, fmt.Errorf("%s is already covered by the workspace %s", root, outer.Root)
	}
	all, err := c.Store.Workspaces(ctx)
	if err != nil {
		return res, err
	}
	for _, w := range all {
		if w.Root != root && datadir.Within(root, w.Root) {
			// Two overlapping workspaces would both record (and restore) the inner one's files.
			return res, fmt.Errorf("%s contains the workspace %s; record either the inner folder or the outer one, not both", root, w.Root)
		}
	}
	ws := store.Workspace{ID: datadir.WorkspaceID(root), Root: root, Created: time.Now()}
	if err := os.MkdirAll(c.Data.WorkspaceDir(ws.ID), 0o700); err != nil {
		return res, err
	}
	unlock, err := c.lockRepo(ctx, &ws)
	if err != nil {
		return res, err
	}
	defer unlock()
	repo := c.Repo(&ws)
	res.Existing = repo.Exists()
	if res.Nested, err = repo.Init(ctx); err != nil {
		return res, err
	}
	if err := c.Store.AddWorkspace(ctx, ws); err != nil {
		return res, err
	}
	res.Workspace = ws
	head, err := repo.Head(ctx)
	if err != nil {
		return res, err
	}
	if head != "" {
		res.Snapshot = head
		return res, nil
	}
	snap, err := repo.Snapshot(ctx, nil, "undl: initial snapshot")
	if err != nil {
		return res, err
	}
	res.Snapshot = snap.Commit
	_, err = c.Store.Insert(ctx, store.Event{WorkspaceID: ws.ID, Agent: "undl", Kind: "checkpoint",
		Summary: "initial snapshot", Status: "ok", SnapAfter: snap.Commit})
	return res, err
}

// Workspace finds the registered workspace containing path.
func (c *Core) Workspace(ctx context.Context, path string) (*store.Workspace, error) {
	p, err := datadir.CanonicalPath(path)
	if err != nil {
		return nil, err
	}
	ws, err := c.Store.FindWorkspace(ctx, p)
	if err != nil {
		return nil, err
	}
	if ws == nil {
		return nil, ErrNotInitialized
	}
	return ws, nil
}

// dbCtx gives database writes their own short deadline, so an event is still recorded after a snapshot timed out.
func dbCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
}

// snapshot takes a snapshot unless the disk is nearly full; it returns a note when it skipped or failed.
func (c *Core) snapshot(ctx context.Context, repo shadow.Repo, paths []string, msg string) (string, string) {
	if free, err := c.Data.FreeBytes(); err == nil && free < c.MinFree {
		return "", "snapshot skipped: low disk space"
	}
	snap, err := repo.Snapshot(ctx, paths, msg)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return "", "snapshot skipped: timeout"
		}
		return "", "snapshot failed: " + err.Error()
	}
	return snap.Commit, ""
}

// lockRepo takes the workspace lock and, now that no other Undoline process can be using the shadow
// repository, clears what a killed git left behind.
func (c *Core) lockRepo(ctx context.Context, ws *store.Workspace) (func(), error) {
	unlock, err := shadow.Lock(ctx, c.Data.LockPath(ws.ID))
	if err != nil {
		return nil, err
	}
	if repo := c.Repo(ws); repo.Exists() {
		if err := repo.Prepare(ctx); err != nil {
			unlock()
			return nil, err
		}
	}
	return unlock, nil
}

func (c *Core) lock(ctx context.Context, ws *store.Workspace) (func(), string) {
	unlock, err := c.lockRepo(ctx, ws)
	if err != nil {
		return nil, "snapshot skipped: " + err.Error()
	}
	return unlock, ""
}

// BeginStep snapshots the workspace before a mutating step and opens a pending event.
func (c *Core) BeginStep(ctx context.Context, ws *store.Workspace, st Step) (int64, error) {
	var snap, note string
	if unlock, n := c.lock(ctx, ws); unlock != nil {
		// Always a full scan before a step: a partial "before" state would miss files created since the
		// last full snapshot, and restoring to it would delete them.
		snap, note = c.snapshot(ctx, c.Repo(ws), nil, "undl: before "+st.Tool)
		unlock()
	} else {
		note = n
	}
	dctx, cancel := dbCtx(ctx)
	defer cancel()
	return c.Store.Insert(dctx, store.Event{WorkspaceID: ws.ID, Agent: st.Agent, Session: st.Session, Kind: "tool",
		Tool: st.Tool, ToolUseID: st.ToolUseID, Summary: st.Summary, Input: st.Input, Status: "pending",
		SnapBefore: snap, Note: note})
}

// EndStep snapshots the workspace after a mutating step and closes its event.
func (c *Core) EndStep(ctx context.Context, ws *store.Workspace, st Step, ok bool) error {
	status := "ok"
	if !ok {
		status = "failed"
	}
	var snap, note string
	unlock, n := c.lock(ctx, ws)
	if unlock != nil {
		snap, note = c.snapshot(ctx, c.Repo(ws), st.Paths, "undl: after "+st.Tool)
		unlock()
	} else {
		note = n
	}
	dctx, cancel := dbCtx(ctx)
	defer cancel()
	pending, err := c.Store.FindPending(dctx, ws.ID, st.ToolUseID)
	if err != nil {
		return err
	}
	before := ""
	if pending != nil {
		before = pending.SnapBefore
	}
	files := c.changedFiles(ctx, ws, before, snap)
	if pending == nil {
		// No "before" hook was seen (for example, Undoline was installed mid-step).
		_, err := c.Store.Insert(dctx, store.Event{WorkspaceID: ws.ID, Agent: st.Agent, Session: st.Session, Kind: "tool",
			Tool: st.Tool, ToolUseID: st.ToolUseID, Summary: st.Summary, Input: st.Input, Status: status,
			SnapAfter: snap, Files: files, Note: joinNotes("no snapshot before this step", note)})
		return err
	}
	return c.Store.Complete(dctx, pending.ID, status, snap, files, note)
}

// RecordReadOnly logs a step that cannot change files (no snapshot).
func (c *Core) RecordReadOnly(ctx context.Context, ws *store.Workspace, st Step, ok bool) error {
	status := "ok"
	if !ok {
		status = "failed"
	}
	dctx, cancel := dbCtx(ctx)
	defer cancel()
	_, err := c.Store.Insert(dctx, store.Event{WorkspaceID: ws.ID, Agent: st.Agent, Session: st.Session, Kind: "tool",
		Tool: st.Tool, ToolUseID: st.ToolUseID, Summary: st.Summary, Input: st.Input, Status: status})
	return err
}

// Checkpoint takes a full snapshot. With onlyIfChanged, nothing is recorded when the workspace is unchanged
// since the last snapshot; this is how edits made outside the agent (by a person or another tool) are caught.
func (c *Core) Checkpoint(ctx context.Context, ws *store.Workspace, agent, session, kind, summary string, onlyIfChanged bool) (*store.Event, error) {
	unlock, note := c.lock(ctx, ws)
	var snap string
	prev, err := c.Store.LastSnapshot(ctx, ws.ID)
	if err != nil {
		if unlock != nil {
			unlock()
		}
		return nil, err
	}
	if unlock != nil {
		snap, note = c.snapshot(ctx, c.Repo(ws), nil, "undl: "+summary)
		unlock()
	}
	if onlyIfChanged && (snap == "" || snap == prev) && note == "" {
		return nil, nil
	}
	ev := store.Event{WorkspaceID: ws.ID, Agent: agent, Session: session, Kind: kind, Summary: summary, Status: "ok",
		SnapBefore: prev, SnapAfter: snap, Files: c.changedFiles(ctx, ws, prev, snap), Note: note}
	if snap == "" {
		ev.SnapBefore = ""
	}
	dctx, cancel := dbCtx(ctx)
	defer cancel()
	ev.ID, err = c.Store.Insert(dctx, ev)
	return &ev, err
}

func (c *Core) changedFiles(ctx context.Context, ws *store.Workspace, a, b string) []string {
	if b == "" || a == b {
		return nil
	}
	ch, err := c.Repo(ws).Changes(ctx, a, b)
	if err != nil {
		return nil
	}
	var out []string
	for i, x := range ch {
		if i == MaxFiles {
			out = append(out, fmt.Sprintf("… and %d more", len(ch)-MaxFiles))
			break
		}
		out = append(out, x.Status+" "+x.Path)
	}
	return out
}

// Target picks the snapshot a step refers to: the state before it, or (after=true) the state after it.
func Target(ev *store.Event, after bool) (string, error) {
	snap := ev.SnapBefore
	which := "before"
	if after || ev.SnapBefore == "" && ev.Kind == "checkpoint" {
		snap, which = ev.SnapAfter, "after"
	}
	if snap == "" {
		return "", fmt.Errorf("step %d has no snapshot %s it", ev.ID, which)
	}
	return snap, nil
}

// ErrChanged means the project changed between a restore's preview and the restore itself.
var ErrChanged = errors.New("the project changed since the preview; nothing was changed")

// PlanRestore lists what restoring to a step would change, without touching any file. It also returns the
// tree of the current state the plan was computed against, so a caller can tell whether the project changed
// between a preview and the restore. A restore that would not be safe is refused here already.
func (c *Core) PlanRestore(ctx context.Context, ws *store.Workspace, id int64, after bool) (string, shadow.RestorePlan, error) {
	ev, err := c.Store.Get(ctx, ws.ID, id)
	if err != nil {
		return "", shadow.RestorePlan{}, err
	}
	target, err := Target(ev, after)
	if err != nil {
		return "", shadow.RestorePlan{}, err
	}
	if err := c.enoughSpace(); err != nil {
		return "", shadow.RestorePlan{}, err
	}
	unlock, err := c.lockRepo(ctx, ws)
	if err != nil {
		return "", shadow.RestorePlan{}, err
	}
	defer unlock()
	repo := c.Repo(ws)
	plan, err := repo.Plan(ctx, target)
	if err != nil {
		return "", plan, err
	}
	tree, err := repo.TreeOf(ctx, plan.Safety.Commit)
	return tree, plan, err
}

func (c *Core) enoughSpace() error {
	if free, err := c.Data.FreeBytes(); err == nil && free < c.MinFree {
		return fmt.Errorf("%w: too little free disk space to save the current state first", shadow.ErrUnsafe)
	}
	return nil
}

// Restore returns the workspace to the state before (or after) a step and records the restore as a step,
// so it can be undone in turn.
func (c *Core) Restore(ctx context.Context, ws *store.Workspace, id int64, after bool) (shadow.RestoreResult, int64, error) {
	return c.RestoreAs(ctx, ws, id, after, "undl", "")
}

// RestoreAs is Restore with the requester recorded in the timeline (for example "mcp:<client>"). When
// expectTree is set, the restore goes ahead only if the project still has exactly that content (the tree
// PlanRestore returned for the preview); this is checked under the same lock as the restore itself.
//
// The restore is recorded as a step before any file is touched, holding the safety snapshot, so even a restore
// that fails partway can be undone by restoring the state before that step. Once files are being changed, the
// restore is not cancelled by ctx (a Ctrl-C must not leave the project half restored).
func (c *Core) RestoreAs(ctx context.Context, ws *store.Workspace, id int64, after bool, agent, expectTree string) (shadow.RestoreResult, int64, error) {
	var res shadow.RestoreResult
	ev, err := c.Store.Get(ctx, ws.ID, id)
	if err != nil {
		return res, 0, err
	}
	target, err := Target(ev, after)
	if err != nil {
		return res, 0, err
	}
	if err := c.enoughSpace(); err != nil {
		return res, 0, err
	}
	unlock, err := c.lockRepo(ctx, ws)
	if err != nil {
		return res, 0, err
	}
	defer unlock()
	repo := c.Repo(ws)
	plan, err := repo.Plan(ctx, target)
	if err != nil {
		return res, 0, err
	}
	if expectTree != "" {
		tree, err := repo.TreeOf(ctx, plan.Safety.Commit)
		if err != nil {
			return res, 0, err
		}
		if tree != expectTree {
			return res, 0, ErrChanged
		}
	}
	which := "before"
	if after {
		which = "after"
	}
	label := fmt.Sprintf("%s step %d", which, id)
	dctx, cancel := dbCtx(ctx)
	rid, err := c.Store.Insert(dctx, store.Event{WorkspaceID: ws.ID, Agent: agent, Kind: "restore", Summary: "restored to " + label,
		Status: "pending", SnapBefore: plan.Safety.Commit, Files: fileList(plan.Changes)})
	cancel()
	if err != nil {
		return res, 0, err
	}
	actx := context.WithoutCancel(ctx)
	res, err = repo.Apply(actx, plan, label)
	if err != nil {
		// Record what the project looks like now, so the timeline shows the partial restore.
		snap, _ := c.snapshot(actx, repo, nil, "undl: after failed restore")
		note := fmt.Sprintf("restore failed partway: %v; to undo it: undl restore %d --yes", err, rid)
		dctx, cancel := dbCtx(actx)
		defer cancel()
		failed := fmt.Errorf("restore failed partway (recorded as step %d; `undl restore %d --yes` puts back the state before it): %w", rid, rid, err)
		if cerr := c.Store.Complete(dctx, rid, "failed", snap, fileList(plan.Changes), note); cerr != nil {
			return res, rid, fmt.Errorf("%w (and the timeline could not be updated: %v)", failed, cerr)
		}
		return res, rid, failed
	}
	note := ""
	if !res.Exact {
		note = "restore was not exact (see `undl diff`)"
	}
	dctx, cancel = dbCtx(actx)
	defer cancel()
	return res, rid, c.Store.Complete(dctx, rid, "ok", res.After.Commit, fileList(res.Changes), note)
}

func fileList(ch []shadow.Change) []string {
	files := make([]string, 0, len(ch))
	for i, x := range ch {
		if i == MaxFiles {
			files = append(files, fmt.Sprintf("… and %d more", len(ch)-MaxFiles))
			break
		}
		files = append(files, x.Status+" "+x.Path)
	}
	return files
}

func joinNotes(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}
