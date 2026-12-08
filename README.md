# devmonitor

devmonitor streams Claude Code activity into the opngw dashboard
(`~/Projects/opngw-dashboard`). For every session the dashboard can show:

- the session itself and what it is doing right now;
- its subagents (nested ones under their parent);
- its todo items;
- its runs (one per prompt);
- its last tool calls;
- its token usage per model.

All of it lands as JSON files in the dashboard's `data/tasks.d/` and updates while you
work. The dashboard re-reads that folder every 15 s.

One static Go binary, standard library only. Building it needs the Go toolchain
(macOS: `brew install go`); `install.sh` finds or installs Go and builds it.

## How it works

```
Claude Code session (in a repo or worktree under ~/Projects)
  │ hook event, JSON on stdin, async   (per-project hooks in <repo>/.claude/settings.local.json)
  ▼
devmonitor hook ──▶ ~/.local/state/devmonitor/sessions/<id>.json   (session state, locked)
                └─▶ data/tasks.d/claude-<project>-<id8>.json        (rendered at once)

devmonitor run   (systemd user service, every 2 s)
  ├─ reads ~/.claude/sessions/<pid>.json    session names, live sessions without hooks, crashed sessions
  ├─ reads transcript JSONL incrementally    token usage per model, subagent models
  ├─ re-renders all sessions                 "seit N min kein Event", expiry, orphan cleanup
  └─ every 30 s: hook sync                    per-project hooks into new repos and all git worktrees
                                              (git only runs when a stat fingerprint changed)
```

- **The hook** runs on every Claude Code event, twice per tool call.
  - It is registered as `async`, so Claude Code never waits for it. Sessions pay no
    latency for devmonitor.
  - The command is `<binary> hook` (`~/.local/lib/devmonitor/devmonitor`). There is no
    shell wrapper and no interpreter start; the whole call takes a few milliseconds.
  - It never prints and always exits 0. Errors go to `~/.local/state/devmonitor/hook.log`,
    so a broken hook can never disturb a session.
  - Async hooks can reach the session lock out of order. Each hook carries the time its
    process started, and an older event never turns the session's phase back. A
    PostToolUse that overtakes its PreToolUse is settled when the start arrives, with
    the correct duration.
- **The engine** adds everything that needs a clock or reads more than one event.
  - It writes files only when their content changed, and its heartbeat at most every 10 s.
  - Transcripts are read from the last offset only.
  - The hook sync fingerprints the roots, the `.git/worktrees` folders and the settings
    files with stat calls. It only starts `git` when that fingerprint changes.
  - Old hook entries (older command, not async) are migrated automatically.
- **Other machines.** Sessions on other machines (Linux or macOS) reach the same
  dashboard: their engine keeps one WebSocket link to a receiver in this machine's
  engine (token in a 0600 file, private networks only, 4 MiB cap, each host writes only
  `remote-<host>--*` files); snapshots and messages share that link. See "Sessions from other machines" below.
- **Per-project hooks.** Hooks are installed per project, never globally. Each repo and
  each of its worktrees (Orca workspaces, agent worktrees) gets its own
  `.claude/settings.local.json`. That file is git-ignored and never committed. The engine
  keeps this in step when repos or worktrees are added.

## Requirements

- Linux with a systemd user session or macOS (launchd), needed for the engine service. You can also run
  `devmonitor run` in any terminal instead.
- Go (to build; `install.sh` finds or brew-installs it) and git.
- Claude Code with hooks support, plus the session registry `~/.claude/sessions/`.
- The dashboard at `~/Projects/opngw-dashboard`, or any folder that reads the same
  format (set `tasks_dir`).

## Install in one command

```bash
# a machine with its own dashboard (or the dashboard machine itself)
curl -fsSL https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/install.sh | bash
# the dashboard machine, receiving other machines
curl -fsSL https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/install.sh | bash -s -- --receive
# every other machine: `devmonitor remote invite` on the dashboard machine prints this line
curl -fsSL https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/install.sh | bash -s -- \
  --hub 192.168.1.24 --token <token> [--name macbook] [--projects ~/Code]
```

The script (Linux or macOS):
1. finds Go (on macOS it installs `go` with brew if needed);
2. clones or updates devmonitor (`~/Projects/devmonitor` if present, else
   `~/.local/share/devmonitor`), builds it with `scripts/build.sh` into
   `~/.local/lib/devmonitor/devmonitor` and links `devmonitor` into `~/.local/bin`
   (the config key `binary` records the path hooks call);
3. with `--hub`, stores the token (0600), sets the push URL and makes a test push;
4. installs the per-project hooks for every repo and worktree under `--projects`
   (default `~/Projects`), the skill, and the engine service (systemd or launchd).

Options: `--name`, `--projects` (repeatable), `--dir`, `--go PATH`, `--receive [PORT]`,
`--no-hooks`, `--no-service`, `--no-agents`. Run it again to update; it is idempotent.

## Update in one command

```bash
devmonitor update            # or: curl -fsSL https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/update.sh | bash
devmonitor update --check    # only report whether something is new
```

It refuses a checkout with local changes or on another branch, fast-forwards it, rebuilds
the binary with `scripts/build.sh`, and then the new binary runs `update --post`: shows the new commits, re-syncs the per-project hooks and agent
adapters, rewrites and restarts the engine service and waits until the engine is back.
On macOS the engine app is rebuilt only when the binary or Info.plist changed, so the
Local Network permission stays. `update.sh` also updates installs older than `devmonitor update`.

## Manual setup

```bash
cd ~/Projects/devmonitor
scripts/check.sh                                         # gate: must print "check: ok"
scripts/build.sh                                         # builds ~/.local/lib/devmonitor/devmonitor
ln -sf ~/.local/lib/devmonitor/devmonitor ~/.local/bin/devmonitor   # devmonitor on PATH
devmonitor install hooks --all-projects --dry-run        # preview
devmonitor install hooks --all-projects                  # every repo + worktree under ~/Projects
devmonitor install service --enable                      # engine as systemd user service
devmonitor install skill                                 # ~/.claude/skills/devmonitor -> skills/devmonitor
devmonitor status
```

To install hooks into single folders only, use `--project DIR` (repeatable).
`--global` (`~/.claude/settings.json`) and `--settings FILE` exist but are not the
intended setup.

Running sessions pick up the new settings at their next event. If one does not, run
`/hooks` in it or restart it.

## Commands

| Command | Purpose |
| --- | --- |
| `hook` | Handles one hook event (JSON on stdin), what Claude Code's hooks run (`<binary> hook`). For manual tests |
| `inbox` | The message listener the hooks run (`asyncRewake`): exits 2 with messages on stderr |
| `adapter <agent>` | What other agents' hooks run; maps their payloads onto neutral events |
| `version` | Prints the commit the binary was built from |
| `run [--once] [--interval S]` | Runs the engine loop |
| `remote token\|receive\|push URL\|invite\|configure\|off\|status` | Sessions from other machines: show the token, turn the receiver on, push to a receiver, print the install line for another machine, set binary/host/project roots, switch off, list hosts with their protocol |
| `msg send <name@host> <text>\|peers\|inbox` | Messages between sessions on any machine |
| `event` | Neutral events from other agents' adapters (JSON or JSON lines on stdin); never fails the caller |
| `update [--check] [--force]` | Pull the newest devmonitor and apply it: hooks, adapters, service, engine restart |
| `sync` | Installs per-project hooks into new repos and worktrees under `project_roots` (the engine also does this every 30 s) |
| `status [--json]` | Shows the engine heartbeat, the sessions with hooks and the live sessions without hooks |
| `task <owner> <title> <state> [note] [--estimate MIN]` | Writes a manual task report, same format as the dashboard's `pnpm task`. `--remove` drops one task, `--clear` drops all |
| `install hooks\|skill\|service\|agent [name]\|all` | Wires devmonitor into Claude Code (`agent`: other coding agents' adapters). Hooks need a target: `--project DIR`, `--all-projects [ROOT]`, `--global` or `--settings FILE`. `--dry-run` previews; for `service`, `--enable` also starts it |
| `uninstall hooks\|skill\|service\|all` | Removes it again. Other tools' hooks stay untouched |

## Sessions from other machines

```bash
# dashboard machine
devmonitor remote receive                 # receiver on :8791, token in ~/.config/devmonitor/token
systemctl --user restart devmonitor
devmonitor remote invite                  # prints the one-line install for the other machines
# each other machine: run that line (install.sh --hub <ip>:8791 --token …)
# dashboard machine
devmonitor remote status                  # hosts, their last push and protocol (v1 or v2)
```

A pushing machine (spoke) renders into `~/.local/state/devmonitor/tasks.d` and sends a
full snapshot when it changes, and at least every 60 s. The receiver (hub) writes
`remote-<host>--claude-*.json` and forces `host`; a host that stops pushing disappears
after 3 min. `devmonitor remote off` switches push and receive off.

Host link protocol v2 (details: [`internal/remote/PROTOCOL.md`](internal/remote/PROTOCOL.md)):
- One WebSocket per spoke at `/v2/link` on the hub. The hub checks the allow list and the
  Bearer token before it upgrades.
- Snapshots and messages go both ways on that link. A message stays on disk until the
  receiver acks it, and the receiver dedupes by id.
- The spoke reconnects with backoff and pings every 20 s; both sides drop the link after
  60 s of silence.
- The v1 HTTP endpoints stay on the hub for old Python spokes. A spoke falls back to v1
  when the hub has no `/v2/link`.
- The engine heartbeat (`engine.json`) has `"implementation": "go"`, `link`,
  `link_connected` and `push_error`.

## Other coding agents

devmonitor shows Codex, Pi, Hermes, Antigravity, Gemini CLI, OpenCode, Aider, Cursor
Agent, Amp, Qwen Code, Crush, Factory Droid and Kiro next to Claude Code:

- **Without setup:** the engine scans the processes every 10 s and shows each running
  agent as a session with `"source": "process"` (state `running`, phase `unknown`, its
  project from the working directory). Turn it off with `process_agents = false`.
- **With an adapter** (see [`adapters/README.md`](adapters/README.md)): Codex, Gemini CLI,
  Factory Droid, Kiro, Antigravity and Pi get per-project hook files and OpenCode 2 a
  plugin (`.opencode/plugins/devmonitor.js`), all git-excluded; Hermes a config snippet. `devmonitor install agent <agent> --project DIR` installs one;
  the engine's hook sync installs them for every agent found on the machine. The agent's
  own hooks call `<binary> adapter <agent>`, which maps them onto neutral events. Those
  sessions get the same runs, tool calls, usage, remote push and messages as Claude
  Code sessions. Once an adapter reports a process (by pid or project), the process-only
  entry disappears.

Every file carries `"agent"` (`claude`, `codex`, `pi`, …).

## Messages between sessions

Sessions talk to each other across machines, like cross-session messages on one host:

```bash
devmonitor msg peers                                   # opngw-ceo@NB-UNIX001, worker@mac, …
devmonitor msg send worker@mac "rebase onto main, then report"
devmonitor msg inbox                                   # read by hand (agents without hooks)
```

The per-project hooks include a listener (`<binary> inbox`, `asyncRewake`, on
SessionStart and Stop). It waits for the session's inbox and wakes the session with the
message; the next Stop starts it again. Other machines send over their link to the
dashboard machine (same token): `msg send` on a spoke queues the message in `mail/outbox`
and waits up to 10 s for the hub's answer, else prints "queued for <host>". `msg peers`
on a spoke reads a cache refreshed every 30 s. Message text never reaches the dashboard
files.

## What the dashboard gets

devmonitor writes one file per session: `data/tasks.d/claude-<project>-<id8>.json`.

- **`host`** is the machine the session runs on.
- **`owner`** is the session's `/rename` name, for example `devmonitor`, so other
  sessions find it.
- **The session task** comes first. Its title is the latest prompt, cleaned up: slash
  commands become `/cmd args`, messages from other sessions become
  `Nachricht von <name>: …`, and finished background tasks become
  `Hintergrundaufgabe <status>: <description>` (never their id or output path).
  - `running` while Claude works. The note is the current tool, e.g.
    `Bash: Run the test suite`, plus "seit N min kein Event" when it goes quiet.
  - `blocked` while a permission prompt is open or after a failed turn.
  - `done` when the turn has finished or the session has ended.
  - If Claude Code's registry has reported the session `idle` for more than 20 s while
    devmonitor still shows it working, the engine closes the turn. That happens when a
    Stop event never arrives, e.g. for turns started by a message or a task notification.
- **Agent tasks** (`Agent: <description>`) are `running` until the subagent stops, then
  `done` for 1 h; the session state drops them after 24 h. Claude Code's internal helper
  agents (a SubagentStop without Start or type) are not listed. They carry `model` and `parent_agent_id`.
- **Todo tasks** come from TodoWrite and TaskCreate/TaskUpdate: pending → queued,
  in_progress → running, completed → done.
- **`runs`** holds one run per prompt over the last 24 h, with outcome
  `running` / `waiting` / `success` / `failed`.
- **`tool_calls`** holds the last 10 calls, with status and duration.
- **`usage`** holds token sums per model, without prices.
- **Live sessions without hooks** still appear, with one task built from their registry
  status (`"source": "registry"`).
- **Expiry.** Ended sessions disappear after 15 min. Sessions without any event for 6 h
  disappear too. A session whose process exited without a SessionEnd event is marked
  ended.

The full field list (the file contract the dashboard relies on) is in
[`skills/devmonitor/SKILL.md`](skills/devmonitor/SKILL.md#file-contract-agreed-with-the-dashboard-session-opngw-dash).

## Privacy and secrets

**What devmonitor reads:**
- Hook payloads.
- The session registry, `~/.claude/sessions`.
- The transcript JSONL files. From these it uses only `message.usage` and
  `message.model` of assistant lines.

**What devmonitor writes:**
- `data/tasks.d/claude-*.json`.
- Its own state in `~/.local/state/devmonitor/`, including the settings backups in
  `backups/`.
- `.claude/settings.local.json` in project folders, and nothing else in any checkout.

**What devmonitor never writes:**
- tool arguments, results or error texts;
- commands, URLs or search queries;
- file contents.

Tool summaries are limited to:
- the Bash `description`;
- the file path for Read/Edit/Write;
- the pattern for Grep/Glob;
- the agent description;
- otherwise the tool name.

A test checks this.

**Deletion.** devmonitor only deletes `claude-*.json` files that carry
`"generator": "devmonitor"`. Other task files in the folder stay untouched.

## Configuration

The config file is `~/.config/devmonitor/config.toml`. Every key is optional:

```toml
tasks_dir = "~/Projects/opngw-dashboard/data/tasks.d"
state_dir = "~/.local/state/devmonitor"
interval = 2                     # engine tick, seconds
quiet_after_min = 10             # "seit N min kein Event" note on working sessions
stale_after_h = 6                # remove sessions without any event
keep_ended_min = 15              # keep ended sessions visible
keep_agents_min = 60             # keep finished subagents visible
prefix = "claude-"               # file prefix; only these files are ever deleted
claude_sessions_dir = "~/.claude/sessions"
registry_sessions = true         # also show live sessions without hooks
project_roots = ["~/Projects"]   # repos + all their worktrees get per-project hooks; [] = no sync
sync_interval = 30               # seconds between hook syncs
host = "NB-UNIX001"              # this machine's name (default: short hostname)
push_url = "http://192.168.1.24:8791"   # other machines: where to push (unset = off)
token_file = "~/.config/devmonitor/token"
receive_port = 8791              # dashboard machine: receiver port (0 = off)
receive_bind = "0.0.0.0"
receive_allow = ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8"]
remote_stale_after_min = 3       # remove a silent host's files
process_agents = true            # show other coding agents found by process scan
agent_adapters = ["codex", "pi"]  # adapters the sync installs (default: every agent installed here)
```

The environment variables `DEVMONITOR_TASKS_DIR`, `DEVMONITOR_STATE_DIR`,
`DEVMONITOR_CONFIG` and `DEVMONITOR_CLAUDE_SESSIONS` override the config file. The
engine needs a restart after config changes: `systemctl --user restart devmonitor`.

## Troubleshooting

- **A session is missing or shows "no hooks".** It was started outside `project_roots`.
  Check the folder in `devmonitor status`, and add its root to `project_roots` if needed.
- **The hook seems to do nothing.** Check
  `grep -c "devmonitor.* hook" <dir>/.claude/settings.local.json`; it should print 12 (and `grep -c "devmonitor.* inbox"` 2).
  Also check `~/.local/state/devmonitor/hook.log`.
- **The engine is down.** Check `systemctl --user status devmonitor` and
  `journalctl --user -u devmonitor -n 50`.

- **macOS: push fails with "No route to host" (errno 65) under launchd, but works from
  the Terminal.** Local Network privacy blocks background processes that are no app. The
  launchd service therefore runs the engine through `DevmonitorEngine.app`
  (`~/Library/Application Support/devmonitor/`, ad-hoc signed, with
  `NSLocalNetworkUsageDescription`). Its executable is a copy of the binary used only as a
  launcher: `devmonitor spawn <binary> run` starts the installed binary as its child, so the
  app stays the responsible process. Updates leave the signed app alone (it is rebuilt only
  when its launcher protocol changes), so the approval survives them. Allow "devmonitor" when macOS asks, or
  in System Settings > Privacy & Security > Local Network, then run
  `devmonitor install service --enable` again. The install reports a blocked push, and a
  blocked engine retries every 5 min instead of every 10 s. Needs `codesign` (command
  line tools: `xcode-select --install`).

## Language of the generated texts

The texts devmonitor writes for people (task titles and notes in tasks.d, run summaries,
waiting reasons, engine log lines) are German, as the dashboard's user reads them.
Machine values of the tasks.d contract (`state`, `phase`, `kind`, keys) stay English, as do
code, docs and the CLI.

## Roll back to the Python version

`scripts/rollback-python.sh [ref]` (default tag `python-final`) goes back in one command:
the Go binary removes its hooks, adapters and service, then the Python checkout in
`~/.local/share/devmonitor-python` installs its own and starts its engine.

## Uninstall

```bash
devmonitor uninstall hooks --all-projects   # or --project DIR
devmonitor uninstall service
devmonitor uninstall skill
rm ~/.local/bin/devmonitor ~/.local/lib/devmonitor/devmonitor
rm -rf ~/.local/state/devmonitor            # optional: state and usage offsets
```

## Development

- **Layout:** `cmd/devmonitor` is the command line (`update` included); the rest is in `internal/`:
  - `store`: locked, atomic JSON files.
  - `config`: defaults, `config.toml` and the environment.
  - `clock`: timestamps in the format the files use.
  - `pyval`: helpers for the Python-compatible value semantics of decoded JSON.
  - `events`: hook event → session state.
  - `render`: state → task file.
  - `registry`: Claude's session registry.
  - `usage`: transcript tokens.
  - `hook`: the fast entry point of `devmonitor hook`.
  - `agents`: the neutral event format for other agents.
  - `procs`: the process scan.
  - `adapters`: other agents' native hook payloads → neutral events (`devmonitor adapter`).
  - `install`: hooks, sync, skill, service (systemd or launchd).
  - `macos`: the signed engine app for Local Network privacy.
  - `engine`: the loop.
  - `mail`: messages between sessions (`devmonitor inbox` is the listener).
  - `link`: a minimal WebSocket on the standard library.
  - `remote`: spokes and hub between machines (`PROTOCOL.md`).
  - `install.sh` / `update.sh` / `scripts/build.sh`: install, update, build.
  - `bin/devmonitor*`: only shell launchers for old installs; they forward to the binary
    (building it when missing or stale).
- **Build:** `scripts/build.sh` writes `~/.local/lib/devmonitor/devmonitor` with
  `-X main.version=<commit>` and `-X main.repoDir=<checkout>`; run every `go build` and
  `go test` with `GOMAXPROCS=2 GOFLAGS=-p=2`.
- **Gate:** `scripts/check.sh` is the only one; it must print `check: ok`.
- **Docs:** update `skills/devmonitor/SKILL.md` and this README in the same commit as any
  change to behaviour.
- **File contract:** check changes with the dashboard maintainers first.
- **Branches:** changes land through feature branches with fast-forward merges. See
  `CLAUDE.md`.

## License

AGPL-3.0-only, see `LICENSE`.
