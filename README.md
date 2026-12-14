# Undoline

A deterministic flight recorder with undo for AI coding agents.

Undoline records what an agent does to a workspace — every tool call and the file changes around it —
and lets you inspect the timeline and restore the workspace to any recorded point. The command is `undl`.

**Status: stage 3 (early, not released).** Recording and undo work for Claude Code, OpenAI Codex CLI,
Google Gemini CLI and GitHub Copilot through their own hooks, for any other agent through `undl run`, and any
MCP client can inspect and restore through `undl mcp`. Runs on Linux, macOS and Windows (tested on all
three in CI). Expect changes.

## Works with any agent

Undoline is agent-agnostic: one recording and restore core, with a thin adapter per agent.

| Level | How | Agents |
|---|---|---|
| Native hooks | every tool call, with a snapshot before each change | **Claude Code, OpenAI Codex CLI, Google Gemini CLI, GitHub Copilot** (CLI, and VS Code on the Copilot harness); planned: Cursor, Windsurf, Cline, OpenCode |
| MCP | the agent calls `undl_checkpoint` / `undl_restore` itself | **any MCP client** (`undl mcp`) |
| Universal | `undl run -- <agent command>` snapshots the workspace while the agent runs | **any agent**, even without hooks |

Undo works the same everywhere, because restores come from Undoline's own shadow repository, not from the agent.

## Quick start

```sh
go install github.com/shaman-ai-labs/undoline/cmd/undl@latest

cd my-project
undl install claude-code      # or: codex, gemini, copilot
# … work with your agent as usual …

undl timeline                 # what happened, step by step
undl diff 12                  # what step 12 changed
undl restore 12               # preview: put the project back to how it was before step 12
undl restore 12 --yes         # do it (the current state is saved first, so this is undoable too)
```

Any other agent:

```sh
undl run -- aider             # or codex, gemini, your own script …
```

| Command | What it does |
|---|---|
| `undl init [DIR]` | start recording a folder and take the first snapshot |
| `undl install AGENT` / `undl uninstall AGENT` | add or remove Undoline's hooks for `claude-code`, `codex`, `gemini` or `copilot` in this project only (global settings are never touched; other hooks in the same file are kept) |
| `undl run [--interval 2s] -- CMD…` | run any agent and snapshot the folder while it works; passes the exit code through |
| `undl timeline [--all] [-n 30] [--json]` | list steps (`--all` includes read-only tool calls) |
| `undl diff STEP [--stat]` | show the changes of one step |
| `undl restore STEP [--after] [--yes]` | restore the state before (or after) a step; without `--yes` only shows the plan |
| `undl checkpoint [-m MSG]` | take a manual snapshot |
| `undl status` | show what is recorded and what is not covered |
| `undl mcp [-C DIR]` | MCP server on stdio for agents (see below) |

## Agents

| Agent | `undl install …` | Hook file in the project | One-time step |
|---|---|---|---|
| Claude Code | `claude-code` | `.claude/settings.local.json` (not committed) | restart Claude Code |
| OpenAI Codex CLI | `codex` | `.codex/hooks.json` | trust the hooks with `/hooks` in Codex |
| Google Gemini CLI | `gemini` | `.gemini/settings.json` (`hooks` section) | accept the new hooks when Gemini CLI asks |
| GitHub Copilot | `copilot` | `.github/hooks/undoline.json` | restart Copilot CLI or reload VS Code in a trusted repository |

Notes:

- Copilot also runs hooks from `.claude/settings*.json`. Undoline labels those events `copilot` and skips them
  when Copilot's own Undoline hooks are installed, so nothing is recorded twice.
- Codex, Gemini CLI and Copilot do not send an id per tool call (or not always); Undoline pairs the before and
  after events by session, tool and arguments.
- Gemini CLI runs hooks with a cleaned environment, so the installed command carries `--data-dir` when
  `UNDL_DATA_DIR` is set, and `undl` finds `git` even without `PATH`.
- Hook files are never snapshotted, so undoing a step can never switch recording off. A side effect: changes an
  agent makes to those files (including the rest of `.gemini/settings.json`) are not undone.
- Codex hooks do not cover hosted tools such as web search; they cannot change files anyway.

## MCP server

`undl mcp` lets an agent look at its own history and undo its own mistakes. It speaks MCP over stdio, both the
current protocol (2026-07-28, per-request metadata) and earlier handshake-based revisions (2024-11-05 to 2025-11-25).

| Tool | What it does | Changes files |
|---|---|---|
| `undl_status` | is this project recorded, how many steps, what is not covered | no |
| `undl_timeline` | recent steps with agent, summary and changed files | no |
| `undl_diff` | the changes of one step (or a per-file summary) | no |
| `undl_checkpoint` | snapshot now, for example before a risky change | no |
| `undl_restore` | put files back to before (or after) a step | yes, in two calls |

`undl_restore` never acts on the first call: it returns the plan and a confirmation code bound to the step and to
the project's current content. Only a second call with that code applies it, and only if nothing changed in
between (checked under the same lock as the restore itself). The restore is recorded as a step, so it can be
undone the same way.

The confirmation code protects against applying a stale plan. It is **not** an approval by a person: the agent
receives the code and can send it back. If you want to approve every restore yourself, do not auto-approve
`undl_restore` in your agent's MCP settings (it is marked destructive, so clients ask by default). An agent that
can run shell commands can also run `undl restore --yes`; every restore is recorded and can be undone either way.

Register the server with your agent (run it from the project folder, or pass `-C /path/to/project`):

| Agent | Configuration |
|---|---|
| Claude Code | `claude mcp add undoline -- undl mcp`, or `.mcp.json`: `{"mcpServers": {"undoline": {"command": "undl", "args": ["mcp"]}}}` |
| OpenAI Codex CLI | `~/.codex/config.toml`: `[mcp_servers.undoline]` with `command = "undl"` and `args = ["mcp"]` |
| Google Gemini CLI | `.gemini/settings.json`: `{"mcpServers": {"undoline": {"command": "undl", "args": ["mcp"]}}}` |
| VS Code (Copilot) | `.vscode/mcp.json`: `{"servers": {"undoline": {"type": "stdio", "command": "undl", "args": ["mcp"]}}}` |
| Any other MCP client | command `undl`, arguments `mcp` |

Hooks skip Undoline's own MCP tools, so nothing is recorded twice.

## Windows

- Install [Git for Windows](https://git-scm.com/download/win); Undoline uses it for snapshots.
- Agents on Windows run hook commands through PowerShell, cmd or Git Bash. Undoline writes the hook command
  without quotes (forward slashes, and the short 8.3 form for a path with spaces), which all three accept.
  If a path cannot be written that way, `undl install` stops and asks you to move `undl` to a simpler folder.
- The data directory is protected by Windows permissions (`%LOCALAPPDATA%` is private to your account).
- Windows has no executable bit, so a restore brings back file contents, not permissions.

## How it works

- Each project gets a private **shadow git repository** inside the data directory. Your project's own `.git` is
  never read or written, and your git configuration is ignored.
- Before every step that can change files, Undoline takes a full snapshot; after it, a snapshot of the files the
  step touched (or a full one for shell commands and unknown tools). Unchanged snapshots cost nothing.
- Edits made outside the agent (by you, or a tool without hooks) are picked up at the next prompt, at the end
  of a turn, or at the next step.
- A restore first saves the current state, then rewrites only the files that differ, so every restore can be undone.
  Before touching any file it checks that the whole restore can be carried out, and it refuses (changing
  nothing) when a file cannot be read, so that its current content could not be saved, or when a folder that
  holds untracked files is in the way. The restore is written to the timeline before files change; if it still
  fails partway (a full disk, for example), the timeline shows it as failed and `undl restore <step> --yes`
  puts the state before it back. Once a restore has started, Ctrl-C does not interrupt it.
- Snapshots keep the exact bytes of every file: the project's `.gitattributes` (line endings, filters) do not
  apply to them.
- Settings files of agents are changed only for Undoline's own entries. Everything outside the `hooks` section
  keeps its content, key order and formatting; inside it, your hooks keep their content but are re-indented. Undoline does not write through symbolic links. Before it first changes a settings
  file, it keeps a copy of the original in its data directory.
- The hook only observes. It never prints a decision, always exits 0 and gives up on a snapshot after
  `UNDL_HOOK_TIMEOUT` (default 5s) and records that it skipped it, so it cannot block or stall the agent.
- Overhead measured on synthetic projects: about 20 ms per step for 1,000 files, about 70 ms for 10,000 files.

## What is not covered

- Files ignored by `.gitignore` or `.undlignore`, and by default `node_modules/`, `.venv/`, `venv/`,
  `__pycache__/`, `target/` and `dist/`: never snapshotted and never touched by a restore. A file you add to
  these lists later stops being snapshotted from the next snapshot on, and restores leave it alone.
  `.undlignore` itself is not snapshotted either.
- Nested git repositories (shown by `undl init` and `undl status`, and left alone by a restore even when they
  were created later).
- Anything outside the project folder: databases, network calls, other folders. Undoline undoes files, not the world.
- When free disk space drops below `UNDL_MIN_FREE_MB` (default 1024), snapshots are skipped and noted in the timeline.

## Privacy

Everything stays on your machine, in `UNDL_DATA_DIR` (mode 0700). Nothing is sent anywhere.
The event log keeps tool names, file paths and shell commands with likely secrets redacted; it does not keep
prompts or file contents (for tools Undoline does not know, it keeps the input's keys and short values, and only
the size of long ones). Snapshots, however, are full copies of your tracked files, so treat the data
directory like the project itself.

## Names

| What | Name |
|---|---|
| Command | `undl` |
| Data directory | `UNDL_DATA_DIR` (default `${XDG_DATA_HOME:-~/.local/share}/undoline`, mode 0700; on Windows `%LOCALAPPDATA%\undoline`) |
| Other environment variables | prefix `UNDL_` |
| Ignore file in a workspace | `.undlignore` |
| MCP server | `undoline` |
| MCP tools | prefix `undl_` (`undl_status`, `undl_timeline`, `undl_diff`, `undl_checkpoint`, `undl_restore`) |
| Go module | `github.com/shaman-ai-labs/undoline` |

## Repository rules

`.githooks/` holds guards that fail closed. Every check reports the place and a pattern number, never the matched text.

| Hook | Checks |
|---|---|
| `pre-commit` | staged changes and file names: secrets (gitleaks) and your forbidden patterns; author and committer must be the allowed identity, with dates in UTC |
| `commit-msg` | the commit message: secrets and forbidden patterns |
| `pre-push` | every commit not yet on the remote (content, file names, message, identity, timezone) and the pushed ref names |

Enable them with:

```sh
git config core.hooksPath .githooks
git config guard.forbiddenPatternsFile /path/outside/repo/forbidden-patterns.txt
git config guard.allowedIdentity 'Your Name <you@users.noreply.github.com>'
```

Commit with `TZ=UTC`. See `examples/forbidden-patterns.example.txt` for the pattern format, and run
`sh .githooks/test-guard.sh` to self-test the hooks in throwaway repositories (fictional data only).

Test data is synthetic only (`tools/genfixtures`).

## License

Apache License 2.0 — see [LICENSE](LICENSE).
