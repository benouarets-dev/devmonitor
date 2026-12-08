# Adapters for other coding agents

Each adapter turns an agent's own hooks into devmonitor's neutral events
(`internal/agents`). The command is `<binary> adapter <agent>`; Pi uses the
extension `internal/adapters/pi/devmonitor.ts` (installed with the binary path filled in;
it calls `<binary> event`). Install per project with
`devmonitor install agent <agent> --project DIR` or `--all-projects`. The engine's hook
sync also installs them into every repo and worktree under `project_roots` for every
agent installed on the machine (its home folder exists), unless `agent_adapters` in the
config lists others. Project files are added to `.git/info/exclude`; a file that git
tracks is never touched.

| Agent | Project file | Events | Usage | Messages |
| --- | --- | --- | --- | --- |
| Codex CLI | `.codex/hooks.json` (trust once via `/hooks`) | SessionStart, UserPromptSubmit, Pre/PostToolUse, PermissionRequest, Stop, Interrupt, SessionEnd, Subagent* | rollout file (`token_count` / `token_usage_record`) | delivered at Stop (continues the turn) |
| Gemini CLI | `.gemini/settings.json` (`hooks` key, merged) | SessionStart, BeforeAgent, Before/AfterTool, AfterAgent, Notification (ToolPermission), SessionEnd | – | `devmonitor msg inbox` |
| Factory Droid | `.factory/settings.local.json` | SessionStart, UserPromptSubmit, Pre/PostToolUse, Stop, SubagentStop, SessionEnd | – | delivered at Stop |
| Kiro CLI | `.kiro/hooks/devmonitor.json` | SessionStart, UserPromptSubmit, Pre/PostToolUse, PermissionRequest, Stop, SessionEnd | – | `devmonitor msg inbox` |
| Antigravity | `.agents/hooks.json` (group `devmonitor`) | SessionStart, PreInvocation, Pre/PostToolUse, Stop | – | `devmonitor msg inbox` |
| Pi | `.pi/extensions/devmonitor.ts` (trust the project once) | session_start, before_agent_start, tool_execution_*, ui_prompt_start, agent_settled, session_shutdown | `message_end` usage | `devmonitor msg inbox` |
| OpenCode 2 | `.opencode/plugins/devmonitor.js` (loaded by the running server with the next session in the project) | session.created, prompt hook, session.tool.* (input.started, success, failed), session.execution.* (turn end), permission/question asked, session.deleted | `session.usage.updated` (input, output + reasoning, cache read/write) | handed to idle sessions via `session.prompt` (addresses `opencode-<slug>`) |
| Hermes | global only: `devmonitor install agent hermes` prints the `~/.hermes/config.yaml` snippet | on_session_start, pre_llm_call, pre/post_tool_call, pre_approval_request, on_session_end (per turn), on_session_finalize | – | `devmonitor msg inbox` |

Codex's legacy `notify` also works (turn ends only):
`notify = ["<binary>", "adapter", "codex-notify"]` in
`~/.codex/config.toml`.

Rules for adapters:
- Never send tool arguments, results, commands, URLs, queries, file contents or error
  texts. `description` is only a summary the model wrote itself.
- Never fail or block the agent: exit 0, log to `hook.log`.
- Messages handed to an agent are framed as peer messages, never as user input
  (`mail.FormatMessages`).

OpenCode 2.4.6 was tested live (events, usage, model, both message directions); its
todo items were not (the tested build had no todo tool). The others are untested against
live installs on the development machine: payload shapes follow the
agents' published docs and schemas (Codex `codex-rs/hooks/schema`, Gemini CLI
`docs/hooks/reference.md`, Antigravity `antigravity.google/docs/hooks`, Pi
`packages/coding-agent/docs/extensions.md`, Hermes `website/docs/user-guide/features/hooks.md`,
Factory `docs.factory.com/reference/hooks-reference`, Kiro `kiro.dev/docs/hooks`).
