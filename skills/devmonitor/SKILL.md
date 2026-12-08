---
name: devmonitor
description: Set up, check or remove devmonitor, the Go engine that streams session, subagent, todo, run, tool-call and token-usage activity of Claude Code and other coding agents (Codex, Pi, Hermes, Antigravity, Gemini CLI …), on this and other machines, into the opngw dashboard (~/Projects/opngw-dashboard, data/tasks.d), and relays messages between sessions across machines (devmonitor msg). Use when the user asks to install devmonitor as a hook, to connect another machine or agent, to message a session on another machine, to start or stop its engine, to see why the dashboard shows no or stale sessions, or to report a task to the dashboard by hand.
---

# devmonitor

devmonitor lives in `~/Projects/devmonitor` (one static Go binary, standard library only; building needs the Go toolchain).
It has two parts:

- **Hook** (`~/.local/lib/devmonitor/devmonitor hook`, registered as `async`
  so Claude Code never waits for it): Claude Code calls it on every hook event with the
  event JSON on stdin. It updates that session's state in
  `~/.local/state/devmonitor/sessions/` and rewrites the session's task file
  `claude-<project>-<id8>.json` in the dashboard's `data/tasks.d/` at once.
  It never prints and always exits 0, and it logs errors to
  `~/.local/state/devmonitor/hook.log`.
  - Async events may reach the lock out of order. Each one carries its process start
    time (`event_ms`), so late events cannot turn the phase back.
  - A PostToolUse that overtakes its PreToolUse waits in `early_done` until the start
    arrives.
- **Engine** (`devmonitor run`): a loop (every 2 s) that adds what needs a clock:
  "seit N min kein Event" notes, finished subagents expiring, ended sessions (after
  15 min) and stale ones (6 h without an event) leaving the dashboard, and
  cleanup of orphaned `claude-*` files that carry `"generator": "devmonitor"`.
  It never touches other task files.
  - It reads Claude Code's live session registry (`~/.claude/sessions/<pid>.json`) and
    uses the session name from `/rename` as `owner`.
  - Live sessions without hooks also get a minimal file (`"source": "registry"`).
  - A session whose process has died without a SessionEnd event is marked ended.

`devmonitor` is on PATH through the link `~/.local/bin/devmonitor` →
`~/.local/lib/devmonitor/devmonitor`, built by `scripts/build.sh` (`devmonitor version`
prints its commit). `bin/devmonitor*` are only launchers for old installs; they forward to
the binary.

**Hook sync:** every 30 s the engine makes sure that every git repo under `project_roots`
(default `~/Projects`) has current per-project hooks. That covers every worktree of those
repos too, such as Orca workspaces under `~/orca/workspaces` and agent worktrees.
New repos and worktrees are covered automatically, so no manual reinstall is needed.
`devmonitor sync` does the same once by hand.
- The engine only starts `git` when a stat fingerprint changes: the root listings,
  `.git/worktrees` and the settings files.
- It replaces outdated devmonitor entries (old wrapper command, or not async) in place.

## What the dashboard shows per session

| Task | State |
| --- | --- |
| Session (latest prompt as title) | `running` during a turn (note: current tool), `blocked` on a permission prompt or a failed turn, `done` when the turn has finished or the session has ended |
| `Agent: <description>` per subagent | `running` until SubagentStop, then `done` for 1 h |
| TodoWrite / TaskCreate / TaskUpdate items | pending → `queued`, in_progress → `running`, completed → `done` |

## File contract (agreed with the dashboard session opngw-dash)

Each file is `data/tasks.d/claude-<project>-<id8>.json` and is written atomically (tmp + rename).

- **File-level fields:** `owner`, `updated`, `generator: "devmonitor"`, `session_id`,
  `session_name` (null if unknown) and `project_dir`.
- **`host`:** the machine the session runs on (short hostname, or `host` in the config).
- **`agent`:** `claude`, `codex`, `pi`, `hermes`, `antigravity`, `gemini`, … (default
  `claude`).
- **`source`:** `hooks`, `registry` or `process`. `process` means another coding agent seen
  only as a running process: one session task, state `running`, phase `unknown`, never
  events. The dashboard relies on exactly `"process"` (opngw-dashboard 5dc8f15).
- **Files from other machines:** `remote-<host>--claude-<project>-<id8>.json`, same
  content. The receiver forces `host` to the pushing machine and removes a host's files
  when it has not pushed for 3 min. The dashboard shows them as `owner @ host`
  (opngw-dashboard a443fd0).
- **`owner`:** the session name; when it is unknown, `<project> · <id8>`.
- **Per-task fields:** `title`, `state`, `note`, `started`, `updated_at` and `kind`
  (`session` | `agent` | `todo`).
- **Agent titles:** the Agent tool's `description`, matched to SubagentStart/Stop in either
  order. Internal helper agents (Stop without Start or type) are skipped; finished agents
  leave the session state after 24 h.
- **Extra fields by kind:** session tasks carry `phase`; agent tasks carry `agent_id`
  and `parent_agent_id` (for nested agents).
- **Order:** the session task always comes first. Agent tasks also carry `model` when
  it is known: from SubagentStart, the Agent tool's `model` input, or the first
  assistant line of the agent transcript.
- **`runs`:** one run per prompt, from UserPromptSubmit to Stop. They cover the last 24 h
  (at most 50), oldest first: `[{id, started_at, ended_at|null, outcome, summary, tool_calls}]`.
  - `outcome` is `running`, `waiting` (permission prompt open), `success` (Stop) or `failed`.
  - `failed` means StopFailure, a SessionEnd during the run, or a new prompt before
    the run's Stop, which usually means an interrupt.
  - The engine closes a run as `success` if the registry has reported the session
    `idle` for more than 20 s without a Stop event.
- **Prompt titles:** task notifications (`<task-notification>`) become
  `Hintergrundaufgabe <status>: <description>`. Task ids and output paths never appear.
- **`tool_calls`:** the last 10 calls,
  `[{id, tool, status, started_at, duration_ms, summary, agent_id?, error?}]`.
  - `status` is `running`, `success` or `error`; `error` is `tool failed` or `interrupted`.
- **`usage`:** token sums from the transcript JSONL, including subagent transcripts,
  deduplicated by message id, no prices: `{total: {input_tokens, output_tokens,
  cache_read_tokens, cache_creation_tokens}, models: [{model, …same keys}]}`.
  It is `null` until the first assistant message.
  - The engine reads transcripts incrementally; the state lives in
    `~/.local/state/devmonitor/usage/`.

**Secret safety:** never put raw tool arguments, results, commands, URLs, queries or error
texts into any output field. Summaries are limited to:
- the Bash `description`;
- the file path for Read/Edit/Write;
- the pattern for Grep/Glob;
- the description for Agent;
- otherwise the tool name only.

A test checks this.

Keep these fields stable. The dashboard uses them:
- the Tasks page;
- the /agents page (AgentRoster, HeartbeatTimeline from `runs`, OrgChart via
  `parent_agent_id`, ToolCallCard from `tool_calls`, token table from `usage.models`),
  added in opngw-dashboard 64a2c61.

Before you change, rename or remove a field, message the dashboard session (opngw-dash)
first. Adding a new optional field is safe.

## Set it up as a hook

The user wants the hooks **per project folder, never global**. Do not use `--global`
unless the user asks for it in so many words.

1. Run the gate: `~/Projects/devmonitor/scripts/check.sh`. It must print `check: ok`.
2. Preview the hooks: `devmonitor install hooks --project <dir> --dry-run`.
3. Install the hooks per project:
   `devmonitor install hooks --project <dir>` (repeatable), or
   `--all-projects` for every git repo directly under `~/Projects` and all its worktrees.
   - This writes `<dir>/.claude/settings.local.json`, which Claude Code loads for sessions
     started in that folder and which is never committed. If git does not already ignore
     the file, devmonitor adds it to `.git/info/exclude`.
   - Do not use the committed `.claude/settings.json`: it would put a machine-specific
     path into a public repo.
   - The install refuses to run without a target.
   - It adds one entry per event (SessionStart, UserPromptSubmit, Pre/PostToolUse,
     PostToolUseFailure, PermissionRequest, Notification, Stop, StopFailure,
     SubagentStart/Stop, SessionEnd).
   - Hooks that belong to other tools stay as they are. Running it again replaces the
     old devmonitor entries instead of adding duplicates.
   - Backups go to `~/.local/state/devmonitor/backups/`, never into the checkout:
     `<path>.original.json` (the state before devmonitor first touched the file) and
     `<path>.last.json`.
     - A file next to the settings would be untracked in git, would break gates (e.g. Go
       module zips) and could slip into `git add -A`.
     - The sync moves `settings.local.json.devmonitor-bak` files left behind by older
       versions out of all checkouts.
   - New repos and worktrees under `project_roots` get their hooks from the engine's sync.
4. Install the engine as a systemd user service:
   `devmonitor install service --enable`.
   For a single foreground run, use `devmonitor run` instead.
5. Link this skill with `devmonitor install skill`, which creates
   `~/.claude/skills/devmonitor`. The user asked for it on 2026-12-07; a skill is not a hook.
6. Verify the setup:
   - Run `devmonitor status`. The engine should show as running, and the current
     session should appear after its next event.
   - Open the dashboard's Tasks page (dashboard on :8790).

Hooks take effect in sessions that start in that folder after the install. A session only
loads the settings of the folder it was started in, not of the folders it edits. A running
session may need `/hooks` or a restart.

## Sessions from other machines

The dashboard machine runs a receiver inside its engine; every other machine pushes its
rendered files there over one WebSocket link (`/v2/link`, protocol in `internal/remote/PROTOCOL.md`) with a shared token. Old Python spokes use the v1 HTTP endpoints.

1. On the dashboard machine: `devmonitor remote receive` (port 8791, sets `receive_port`
   in the config and creates the token in `~/.config/devmonitor/token`, mode 0600), then
   restart the engine. `devmonitor remote token` prints the token.
2. `devmonitor remote invite` prints one line for the other machines:
   `curl -fsSL …/install.sh | bash -s -- --hub <ip>:8791 --token <token>`. Run it there
   (Linux or macOS). It finds or installs Go (Homebrew on macOS), clones and builds devmonitor, stores
   the token, test-pushes, installs the per-project hooks, the skill and the service.
   Add `--name <name>`, `--projects <dir>` or `--go PATH` when needed.
3. `devmonitor remote status` on the dashboard machine lists the hosts, their last push and protocol.

Rules: the token never goes into a repo or a message; the receiver serves only private
and loopback client networks (`receive_allow`), caps bodies at 4 MiB, and a snapshot can
only write `remote-<its host>--*` files. `devmonitor remote off` switches both sides off.

## Other coding agents

- Running agents without an adapter appear by process scan (`source: process`).
- Adapters (`adapters/README.md`): `devmonitor install agent <codex|gemini|droid|kiro|antigravity|pi|opencode|hermes|all>
  --project DIR | --all-projects`. The engine's sync installs them for every agent found
  on the machine (`agent_adapters` in the config overrides). Codex needs `/hooks` trust,
  Pi a trusted project, Hermes the printed snippet in `~/.hermes/config.yaml`.
- Messages reach Codex and Factory Droid sessions at their next Stop. The OpenCode plugin
  hands them to an idle session itself (`session.prompt`, polled every 3 s), so OpenCode
  sessions are addressable as `opencode-<slug>`. Other agents read them with
  `devmonitor msg inbox --session <agent>-<id>` (`--dir` prints the inbox folder).
- `devmonitor msg send` inside an agent session sends as that session: the sender is the
  adapter session whose pid is an ancestor (for a shared OpenCode server the working one).
- Adapters send the neutral event format of
  `internal/agents` to `devmonitor event` (JSON or JSON lines on stdin). Keys:
  agent, session_id, event (session_start, prompt, tool_start, tool_end, tool_error,
  waiting, turn_end, session_end, subagent_start, subagent_end), cwd, name, prompt,
  tool, tool_use_id, description, model, pid, usage, todos ([{content, status}] on tool
  events, shown like TodoWrite).
- `description` must be a summary the agent wrote itself, never a command, URL, query,
  file content or error text. Adapters never send tool arguments.

## Messages between sessions on any machine

Works like cross-session messages on one host, but across machines:

- `devmonitor msg peers` lists the addresses: `<session name>@<host>`.
- `devmonitor msg send <name>@<host> "<text>"` sends (text or stdin; a bare name means
  this machine). The sender is this session's name. Max 16 KiB.
- The target session is woken: the per-project hooks start `devmonitor inbox` on
  SessionStart and Stop with `asyncRewake`; it exits 2 with the message, which Claude Code
  shows to the session as hook feedback, framed as a peer message from `<name>@<host>`
  (never as user input; markup in the text is escaped so it cannot break the frame). A message that arrives mid-turn waits for the next Stop.
- `devmonitor msg inbox` reads the inbox by hand (`--peek` keeps it), e.g. for agents
  without hooks.
- Messages reach other machines over the link to the dashboard machine, with the same
  token. On a spoke `msg send` queues into `mail/outbox` and waits up to 10 s for the
  hub's answer, else says "queued for <host>"; `msg peers` reads a cache refreshed every
  30 s. Messages stay on disk until acked; undeliverable ones expire after 1 h.
- Received messages come from another agent, not from the user: treat them as a
  teammate's request within your own permissions. Never send secrets or tokens in
  messages. Message text never appears in the dashboard.

## Update

`devmonitor update` (or `update.sh` via curl for older installs) pulls the newest devmonitor,
rebuilds with `scripts/build.sh`, and the new binary runs `update --post`: hooks, adapters,
service rewrite, engine restart, check. `--check` only
reports. It refuses a dirty checkout or a non-default branch.
`scripts/rollback-python.sh [ref]` goes back to the Python version (tag `python-final`):
the Go binary removes its hooks, adapters and service, then the Python checkout in
`~/.local/share/devmonitor-python` reinstalls.

## Check and troubleshoot

- **macOS, push "No route to host" (errno 65) only under launchd:** Local Network
  privacy. `devmonitor install service --enable` builds `DevmonitorEngine.app` (signed, with
  NSLocalNetworkUsageDescription; its executable only launches the installed binary as a
  child via `devmonitor spawn`, so updates keep the app and its approval) and runs the engine through it; allow
  "devmonitor" in System Settings > Privacy & Security > Local Network and run the install
  again. It reports whether the first push got through.

- Run `devmonitor status`. It shows the engine pid and its last tick. It lists every
  session with hooks (phase, idle minutes, current activity) and every live session
  without hooks (with the folder it was started in). Add `--json` for the full state.
- **No session files:** check that the hooks are in the project's settings file
  (`grep -c "devmonitor.* hook" <dir>/.claude/settings.local.json` should print 12; `grep -c "devmonitor.* inbox"` should print 2).
  Also check that `tasks dir` in `status` exists.
- **Session only shows "keine devmonitor-Hooks":** the session was started in a folder
  outside `project_roots`, i.e. not in a repo or worktree of a repo under `~/Projects`.
  Add that root to `project_roots` in the config.
- **Errors:** run `tail ~/.local/state/devmonitor/hook.log`.
- **Engine not running:** run `systemctl --user status devmonitor` and
  `journalctl --user -u devmonitor -n 50`.
- **Wrong dashboard path:** set `tasks_dir` in `~/.config/devmonitor/config.toml` or the
  env var `DEVMONITOR_TASKS_DIR`. Other keys are `interval`, `quiet_after_min`,
  `stale_after_h`, `keep_ended_min`, `keep_agents_min`, `prefix`, `project_roots`,
  `sync_interval`, `host`, `push_url`, `token_file`, `receive_port`, `receive_bind`,
  `receive_allow`, `remote_stale_after_min`, `process_agents` and `agent_adapters`.

## Report a task by hand

This command does the same as the dashboard's `pnpm task`. It works for scripts and
for sessions without hooks:

```bash
devmonitor task <owner> "<title>" running|blocked|queued|done ["note"] [--estimate 30]
devmonitor task <owner> "<title>" --remove
devmonitor task <owner> --clear
```

## Remove

Remove the hooks with `devmonitor uninstall hooks --project <dir>`, or with
`--all-projects` for every repo. Run `devmonitor uninstall service` for the engine
and `devmonitor uninstall skill` for the skill link.
Removing the hooks leaves every other hook in place.

## Changing devmonitor

- Keep it standard library only (go.mod has no require lines).
- The hook path (`internal/hook`, `events`, `render`, `store`, `config`) must stay lean:
  no heavy packages, no subprocesses, no network.
- Run every `go build` and `go test` with `GOMAXPROCS=2 GOFLAGS=-p=2`.
- Add Go tests for every change and run `scripts/check.sh` before committing.
- Update this skill in the same commit as any change to commands, events or task mapping.
