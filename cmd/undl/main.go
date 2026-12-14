// Command undl is Undoline: a flight recorder with undo for AI coding agents.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/shaman-ai-labs/undoline/internal/adapter"
	"github.com/shaman-ai-labs/undoline/internal/core"
	"github.com/shaman-ai-labs/undoline/internal/datadir"
	"github.com/shaman-ai-labs/undoline/internal/mcpserver"
	"github.com/shaman-ai-labs/undoline/internal/runner"
	"github.com/shaman-ai-labs/undoline/internal/shadow"
	"github.com/shaman-ai-labs/undoline/internal/store"
)

var version = "0.1.0-dev"

const usage = `undl — a flight recorder with undo for AI coding agents

Usage:
  undl init [DIR]                       start recording a project folder (takes the first snapshot)
  undl install AGENT [DIR]              record an agent in this project through its hooks
  undl uninstall AGENT [DIR]            remove Undoline's hooks for that agent
                                        AGENT: claude-code, codex, gemini, copilot
  undl run [--interval 2s] -- CMD...    record any agent: snapshot while CMD runs
  undl timeline [--all] [-n 30] [--json]  list recorded steps
  undl diff STEP [--stat]               show what a step changed
  undl restore STEP [--after] [--yes]   put the project back to how it was before (or after) a step
  undl checkpoint [-m MESSAGE]          take a manual snapshot
  undl mcp [-C DIR]                     run the MCP server on stdio (for agents: undl_status, undl_timeline,
                                        undl_diff, undl_checkpoint, undl_restore)
  undl status                           show what Undoline records here
  undl version

Commands that act on a project accept -C DIR (default: the current folder).
Data lives in $UNDL_DATA_DIR (default ~/.local/share/undoline), readable only by you.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	if cmd == "hook" {
		os.Exit(hookCmd(args)) // always 0: a recorder must never get in the agent's way
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var err error
	code := 0
	switch cmd {
	case "init":
		err = initCmd(ctx, args)
	case "install":
		err = installCmd(ctx, args, true)
	case "uninstall":
		err = installCmd(ctx, args, false)
	case "run":
		stop() // the agent handles Ctrl-C itself
		code, err = runCmd(context.Background(), args)
	case "timeline", "log":
		err = timelineCmd(ctx, args)
	case "diff", "show":
		err = diffCmd(ctx, args)
	case "restore":
		err = restoreCmd(ctx, args)
	case "checkpoint":
		err = checkpointCmd(ctx, args)
	case "status":
		err = statusCmd(ctx, args)
	case "mcp":
		// The client ends the session by closing stdin. Ctrl-C falls back to the default (end the process):
		// a restore is recorded before it touches files, so an interrupted one can still be undone.
		stop()
		err = mcpCmd(context.Background(), args)
	case "version", "--version", "-v":
		fmt.Println("undl", version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "undl: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "undl:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// flags parses a subcommand's flags; flags may come before or after positional arguments.
func flags(name string, args []string, define func(*flag.FlagSet)) (*flag.FlagSet, string, []string) {
	fs := flag.NewFlagSet("undl "+name, flag.ExitOnError)
	dir := fs.String("C", ".", "project folder")
	if define != nil {
		define(fs)
	}
	var pos []string
	for {
		fs.Parse(args)
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	return fs, *dir, pos
}

func open(ctx context.Context, dir string) (*core.Core, *store.Workspace, error) {
	c, err := core.Open()
	if err != nil {
		return nil, nil, err
	}
	ws, err := c.Workspace(ctx, dir)
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	return c, ws, nil
}

func initCmd(ctx context.Context, args []string) error {
	_, dir, pos := flags("init", args, nil)
	if len(pos) > 0 {
		dir = pos[0]
	}
	c, err := core.Open()
	if err != nil {
		return err
	}
	defer c.Close()
	start := time.Now()
	res, err := c.Init(ctx, dir)
	if err != nil {
		return err
	}
	if res.Existing {
		fmt.Printf("Already recording %s\n", res.Workspace.Root)
	} else {
		fmt.Printf("Recording %s (first snapshot in %s)\n", res.Workspace.Root, time.Since(start).Round(time.Millisecond))
	}
	for _, n := range res.Nested {
		fmt.Printf("  note: %s is a separate git repository and is not covered by undo\n", n)
	}
	fmt.Println("Next: `undl install claude-code` to record Claude Code, or `undl run -- <agent>` for any agent.")
	return nil
}

func installCmd(ctx context.Context, args []string, install bool) error {
	name := map[bool]string{true: "install", false: "uninstall"}[install]
	_, dir, pos := flags(name, args, nil)
	if len(pos) == 0 {
		return fmt.Errorf("usage: undl %s AGENT [DIR]; agents: %s (any other agent: `undl run -- <agent>`)", name, strings.Join(adapter.Names(), ", "))
	}
	a, ok := adapter.Get(pos[0])
	if !ok {
		return fmt.Errorf("no hook adapter for %q yet; agents: %s. Any other agent works with `undl run -- <agent>`", pos[0], strings.Join(adapter.Names(), ", "))
	}
	if len(pos) > 1 {
		dir = pos[1]
	}
	c, err := core.Open()
	if err != nil {
		return err
	}
	defer c.Close()
	if !install {
		root := dir
		if ws, err := c.Workspace(ctx, dir); err == nil {
			root = ws.Root
		}
		removed, err := a.Uninstall(root)
		if err != nil {
			return err
		}
		if removed {
			fmt.Printf("Removed Undoline's %s hooks.\n", a.Title())
		} else {
			fmt.Printf("No Undoline hooks for %s found.\n", a.Title())
		}
		return nil
	}
	res, err := c.Init(ctx, dir)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe = hookExecutable(exe)
	dataDir := ""
	if os.Getenv("UNDL_DATA_DIR") != "" {
		dataDir = c.Data.Root
	}
	hookCmd, err := adapter.HookCommand(exe, a.Name(), dataDir)
	if err != nil {
		return err
	}
	adapter.BackupDir = filepath.Join(c.Data.WorkspaceDir(res.Workspace.ID), "backups")
	inst, err := a.Install(res.Workspace.Root, hookCmd)
	if err != nil {
		return err
	}
	if ws, err := c.Workspace(ctx, res.Workspace.Root); err == nil {
		c.Checkpoint(ctx, ws, "undl", "", "checkpoint", a.Title()+" hooks installed", true)
	}
	fmt.Printf("%s is now recorded in %s\n", a.Title(), res.Workspace.Root)
	fmt.Printf("  hooks: %s (project only; global settings are untouched)\n", inst.File)
	if inst.Backup != "" {
		fmt.Printf("  copy of the file before Undoline first changed it: %s\n", inst.Backup)
	}
	for _, n := range inst.Notes {
		fmt.Printf("  %s\n", n)
	}
	return nil
}

// hookExecutable picks the path hooks call undl by. A package manager's stable path (for example
// /opt/homebrew/bin/undl) is preferred to the versioned file it links to, which disappears on upgrade.
func hookExecutable(exe string) string {
	if lp, err := exec.LookPath("undl"); err == nil {
		if abs, err := filepath.Abs(lp); err == nil {
			a, e1 := os.Stat(abs)
			b, e2 := os.Stat(exe)
			if e1 == nil && e2 == nil && os.SameFile(a, b) {
				return abs
			}
		}
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved
	}
	return exe
}

// maxHookInput is the largest hook payload read; an edit of a very large file carries the whole file.
const maxHookInput = 256 << 20

func hookCmd(args []string) (code int) {
	// A recorder must never get in the agent's way: even a crash ends with exit code 0 and no output.
	defer func() {
		if r := recover(); r != nil {
			logHookError(fmt.Errorf("panic in hook: %v", r))
			code = 0
		}
	}()
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "undl hook: missing agent")
		return 0
	}
	a, ok := adapter.Get(args[0])
	if !ok {
		fmt.Fprintln(os.Stderr, "undl hook: unknown agent")
		return 0
	}
	rest := args[1:]
	if len(rest) >= 2 && rest[0] == "--data-dir" {
		os.Setenv("UNDL_DATA_DIR", rest[1])
		rest = rest[2:]
	}
	timeout := 5 * time.Second
	if v, err := time.ParseDuration(os.Getenv("UNDL_HOOK_TIMEOUT")); err == nil && v > 0 {
		timeout = v
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var ev adapter.Event
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, maxHookInput))
	io.Copy(io.Discard, os.Stdin) // read to the end, so the agent never gets a broken pipe
	if err == nil && len(raw) == maxHookInput {
		err = fmt.Errorf("hook input larger than %d MB was not recorded", maxHookInput>>20)
	}
	if err == nil {
		if ev, err = a.Parse(raw, rest); err == nil && ev.Phase != adapter.Ignore {
			var c *core.Core
			if c, err = core.Open(); err == nil {
				err = adapter.Handle(ctx, c, ev)
				c.Close()
			}
		}
	}
	if err != nil {
		logHookError(fmt.Errorf("%s: %w", a.Name(), err))
	}
	fmt.Print(a.Reply(ev))
	return 0
}

func logHookError(err error) {
	d, e := datadir.Resolve()
	if e != nil || d.Ensure() != nil {
		return
	}
	f, e := os.OpenFile(d.LogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if e != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %v\n", time.Now().UTC().Format(time.RFC3339), err)
}

func runCmd(ctx context.Context, args []string) (int, error) {
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep == len(args)-1 {
		return 2, errors.New("usage: undl run [--interval 2s] [-C DIR] -- COMMAND [ARGS...]")
	}
	var interval time.Duration
	_, dir, _ := flags("run", args[:sep], func(fs *flag.FlagSet) { fs.DurationVar(&interval, "interval", 2*time.Second, "snapshot interval") })
	if interval < 200*time.Millisecond {
		interval = 200 * time.Millisecond
	}
	c, err := core.Open()
	if err != nil {
		return 1, err
	}
	defer c.Close()
	ws, err := c.Workspace(ctx, dir)
	if errors.Is(err, core.ErrNotInitialized) {
		res, ierr := c.Init(ctx, dir)
		if ierr != nil {
			return 1, ierr
		}
		fmt.Fprintf(os.Stderr, "undl: started recording %s\n", res.Workspace.Root)
		ws = &res.Workspace
	} else if err != nil {
		return 1, err
	}
	return runner.Run(ctx, c, ws, args[sep+1:], interval)
}

func timelineCmd(ctx context.Context, args []string) error {
	var all, asJSON bool
	var n int
	_, dir, _ := flags("timeline", args, func(fs *flag.FlagSet) {
		fs.BoolVar(&all, "all", false, "include read-only tool calls")
		fs.BoolVar(&asJSON, "json", false, "JSON output")
		fs.IntVar(&n, "n", 30, "number of steps")
	})
	c, ws, err := open(ctx, dir)
	if err != nil {
		return err
	}
	defer c.Close()
	evs, err := c.Store.Timeline(ctx, ws.ID, n, all)
	if err != nil {
		return err
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(evs)
	}
	if len(evs) == 0 {
		fmt.Println("No steps recorded yet.")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STEP\tTIME\tAGENT\tWHAT\tFILES\tSTATUS")
	today := time.Now().Format("2006-01-02")
	for _, e := range evs {
		ts := e.Time.Format("15:04:05")
		if e.Time.Format("2006-01-02") != today {
			ts = e.Time.Format("2006-01-02 15:04")
		}
		what := e.Summary
		if e.Kind != "tool" && !strings.HasPrefix(what, e.Kind) {
			what = "[" + e.Kind + "] " + what
		}
		status := e.Status
		if e.Note != "" {
			status += " (" + e.Note + ")"
		}
		files := ""
		if len(e.Files) > 0 {
			files = strconv.Itoa(len(e.Files))
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", e.ID, ts, printable(e.Agent), printable(truncate(what, 70)), files, printable(status))
	}
	return tw.Flush()
}

func stepArg(pos []string) (int64, error) {
	if len(pos) == 0 {
		return 0, errors.New("which step? (see `undl timeline`)")
	}
	return strconv.ParseInt(strings.TrimPrefix(pos[0], "#"), 10, 64)
}

func diffCmd(ctx context.Context, args []string) error {
	var stat bool
	_, dir, pos := flags("diff", args, func(fs *flag.FlagSet) { fs.BoolVar(&stat, "stat", false, "summary only") })
	id, err := stepArg(pos)
	if err != nil {
		return err
	}
	c, ws, err := open(ctx, dir)
	if err != nil {
		return err
	}
	defer c.Close()
	ev, err := c.Store.Get(ctx, ws.ID, id)
	if err != nil {
		return err
	}
	if ev.SnapAfter == "" {
		if ev.Status == "pending" {
			return fmt.Errorf("step %d is still running or did not finish", id)
		}
		return fmt.Errorf("step %d has no snapshot after it (%s)", id, ev.Note)
	}
	fmt.Printf("Step %d: %s — %s\n", ev.ID, printable(ev.Agent), printable(ev.Summary))
	out, err := c.Repo(ws).Diff(ctx, ev.SnapBefore, ev.SnapAfter, stat)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "" {
		fmt.Println("(no file changes)")
		return nil
	}
	fmt.Print(out)
	return nil
}

func restoreCmd(ctx context.Context, args []string) error {
	var yes, after bool
	_, dir, pos := flags("restore", args, func(fs *flag.FlagSet) {
		fs.BoolVar(&yes, "yes", false, "apply (without it, only show the plan)")
		fs.BoolVar(&after, "after", false, "restore the state after the step instead of before it")
	})
	id, err := stepArg(pos)
	if err != nil {
		return err
	}
	c, ws, err := open(ctx, dir)
	if err != nil {
		return err
	}
	defer c.Close()
	which := "before"
	if after {
		which = "after"
	}
	if !yes {
		_, plan, err := c.PlanRestore(ctx, ws, id, after)
		if err != nil {
			return err
		}
		if len(plan.Changes) == 0 {
			fmt.Printf("The project already matches the state %s step %d. Nothing to do.\n", which, id)
			printSkipped(plan.Skipped)
			return nil
		}
		fmt.Printf("Restoring to the state %s step %d would change %d file(s):\n", which, id, len(plan.Changes))
		printChanges(plan.Changes)
		printSkipped(plan.Skipped)
		fmt.Printf("\nFiles Undoline ignores (.gitignore, .undlignore) are not touched.\nRun `undl restore %d%s --yes` to apply. The current state is saved first, so this can be undone.\n",
			id, map[bool]string{true: " --after", false: ""}[after])
		return nil
	}
	res, rid, err := c.Restore(ctx, ws, id, after)
	if err != nil {
		return err
	}
	fmt.Printf("Restored the state %s step %d (%d file(s) changed).\n", which, id, len(res.Changes))
	printChanges(res.Changes)
	printSkipped(res.Skipped)
	if !res.Exact {
		fmt.Println("Warning: the project does not match the snapshot exactly; check `undl diff`.")
	}
	fmt.Printf("To undo this restore: undl restore %d --yes\n", rid)
	return nil
}

func printChanges(ch []shadow.Change) {
	words := map[string]string{"A": "recreate", "M": "revert", "D": "delete", "T": "replace"}
	for i, x := range ch {
		if i == 200 {
			fmt.Printf("  … and %d more\n", len(ch)-200)
			return
		}
		fmt.Printf("  %-8s %s\n", words[x.Status], printable(x.Path))
	}
}

func printSkipped(sk []shadow.Skip) {
	for i, x := range sk {
		if i == 50 {
			fmt.Printf("  … and %d more left alone\n", len(sk)-50)
			return
		}
		fmt.Printf("  left alone: %s (%s)\n", printable(x.Path), x.Reason)
	}
}

// printable escapes control characters (newlines, terminal escape sequences) in text an agent or a file name
// supplied, so it cannot forge timeline rows or change the terminal.
func printable(s string) string {
	if strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }) < 0 {
		return s
	}
	q := strconv.QuoteToGraphic(s)
	return q[1 : len(q)-1]
}

func checkpointCmd(ctx context.Context, args []string) error {
	var msg string
	_, dir, _ := flags("checkpoint", args, func(fs *flag.FlagSet) { fs.StringVar(&msg, "m", "manual checkpoint", "message") })
	c, ws, err := open(ctx, dir)
	if err != nil {
		return err
	}
	defer c.Close()
	ev, err := c.Checkpoint(ctx, ws, "user", "", "checkpoint", msg, false)
	if err != nil {
		return err
	}
	if ev.Note != "" {
		return errors.New(ev.Note)
	}
	fmt.Printf("Checkpoint saved as step %d (%d file(s) changed since the previous snapshot).\n", ev.ID, len(ev.Files))
	return nil
}

func statusCmd(ctx context.Context, args []string) error {
	_, dir, _ := flags("status", args, nil)
	c, ws, err := open(ctx, dir)
	if err != nil {
		return err
	}
	defer c.Close()
	n, err := c.Store.Count(ctx, ws.ID)
	if err != nil {
		return err
	}
	var size int64
	filepath.Walk(c.Data.ShadowGitDir(ws.ID), func(_ string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			size += fi.Size()
		}
		return nil
	})
	fmt.Printf("Project:     %s\n", ws.Root)
	fmt.Printf("Steps:       %d\n", n)
	fmt.Printf("Snapshots:   %.1f MB in %s\n", float64(size)/1e6, c.Data.WorkspaceDir(ws.ID))
	var agents []string
	for _, n := range adapter.Names() {
		if a, _ := adapter.Get(n); a.IsInstalled(ws.Root) {
			agents = append(agents, a.Title())
		}
	}
	if len(agents) == 0 {
		agents = []string{"none (`undl install AGENT`, or `undl run -- <agent>`)"}
	}
	fmt.Printf("Hooks:       %s\n", strings.Join(agents, ", "))
	if b, err := os.ReadFile(filepath.Join(c.Data.ShadowGitDir(ws.ID), "info", "exclude")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "/") {
				fmt.Printf("Not covered: %s (separate git repository)\n", strings.Trim(l, "/"))
			}
		}
	}
	return nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func mcpCmd(ctx context.Context, args []string) error {
	_, dir, _ := flags("mcp", args, nil)
	c, err := core.Open()
	if err != nil {
		return err
	}
	defer c.Close()
	srv := &mcpserver.Server{Core: c, Dir: dir, Version: version}
	return srv.Serve(ctx, os.Stdin, os.Stdout)
}
