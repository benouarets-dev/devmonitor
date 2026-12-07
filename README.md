# devmonitor

Streams Claude Code activity into the opngw dashboard
(`~/Projects/opngw-dashboard`). Every session, subagent and todo item shows up as a
task in `data/tasks.d/` and updates while you work. The dashboard re-reads that folder
every 15 s.

Python 3.11+, standard library only, nothing to install.

```
Claude Code ──hook event (stdin JSON)──▶ devmonitor hook ──▶ ~/.local/state/devmonitor/sessions/<id>.json
                                                         └─▶ data/tasks.d/claude-<project>-<id8>.json
devmonitor run (every 2 s) ── quiet notes, expiry, cleanup ──▶ data/tasks.d/
```

## Quick start

```bash
bin/devmonitor install hooks --all-projects --dry-run   # preview
bin/devmonitor install hooks --all-projects             # <repo>/.claude/settings.local.json for every repo in ~/Projects
bin/devmonitor install hooks --project ~/Projects/opngw # or single folders (repeatable)
bin/devmonitor install service --enable     # engine as systemd user service; keeps hooks in new repos/worktrees
ln -s "$PWD/bin/devmonitor" ~/.local/bin/   # devmonitor on PATH
bin/devmonitor install skill                # ~/.claude/skills/devmonitor -> skills/devmonitor
bin/devmonitor status
```

## Commands

| Command | Purpose |
| --- | --- |
| `hook` | Handles one hook event. Never prints, always exits 0, logs errors to `~/.local/state/devmonitor/hook.log` |
| `run [--once] [--interval S]` | Runs the engine loop |
| `sync` | Installs per-project hooks into new repos and worktrees under `project_roots` (the engine does this every 30 s) |
| `status [--json]` | Shows the engine heartbeat and all sessions |
| `task <owner> <title> <state> [note]` | Writes a manual task report (same format as the dashboard's `pnpm task`) |
| `install` / `uninstall hooks\|skill\|service\|all` | Wires devmonitor into Claude Code, or removes it. Hooks need a target: `--project DIR`, `--all-projects [ROOT]`, `--global` or `--settings FILE` |

## Mapping

- **Session task.** The title is the latest prompt.
  - `running` while Claude works. The note is the current tool, e.g. `Bash: cargo test`, plus "no event for N min" when it goes quiet.
  - `blocked` on a permission prompt or a failed turn.
  - `done` when the turn has finished or the session has ended.
- **Subagents.** Each one appears as `Agent: <description>`, running until SubagentStop. It stays visible for 1 h after it finishes.
- **TodoWrite and TaskCreate/TaskUpdate items.** pending → queued, in_progress → running, completed → done.
- **Expiry.** Ended sessions disappear after 15 min. Sessions without an event for 6 h disappear too.
- **Cleanup.** devmonitor only deletes `claude-*` files that it generated itself.
- **Session names.** They come from Claude Code's registry, `~/.claude/sessions/<pid>.json`.
  Live sessions without hooks still appear, with a single task built from their registry status.
  A session whose process has gone without a SessionEnd event is shown as ended.
- **Runs, tool calls and usage.** Each file also carries `runs` (one per prompt),
  `tool_calls` (the last 10) and `usage` (tokens per model, read incrementally from the
  transcripts).
- **No secrets.** Tool summaries never include commands, URLs, queries, file contents or
  results.
- **File contract.** The fields are listed in `skills/devmonitor/SKILL.md`.

## Configuration

The config file is `~/.config/devmonitor/config.toml`. Every key is optional:

```toml
tasks_dir = "~/Projects/opngw-dashboard/data/tasks.d"
interval = 2
quiet_after_min = 10
stale_after_h = 6
keep_ended_min = 15
keep_agents_min = 60
prefix = "claude-"
claude_sessions_dir = "~/.claude/sessions"
registry_sessions = true   # also show live sessions without hooks
project_roots = ["~/Projects"]   # repos + all their worktrees get per-project hooks
sync_interval = 30
```

The environment variables `DEVMONITOR_TASKS_DIR`, `DEVMONITOR_STATE_DIR`, `DEVMONITOR_CONFIG` and
`DEVMONITOR_CLAUDE_SESSIONS` override the config file.

## Development

`scripts/check.sh` is the only gate. Update `skills/devmonitor/SKILL.md` in the same
commit as any behaviour change.

## License

AGPL-3.0-only, see `LICENSE`.
