# devmonitor: rules for working in this repo

- **Usage:** read `skills/devmonitor/SKILL.md` first. It is the reference for setup,
  troubleshooting and the file contract.
- **Standard library only.** No dependencies. `devmonitor hook` runs on every Claude
  Code event and must start in about 40 ms.
- **Hooks never fail.** `cmd_hook` always exits 0, prints nothing and logs to
  `hook.log`.
- **No secrets in output.** Tool summaries come only from `events.tool_detail`, and
  `test_tool_calls_are_secret_safe` must stay green.
- **Hooks stay per project.** Never install them into `~/.claude/settings.json` unless
  the user asks for it explicitly.
- **The file contract is frozen.** The dashboard (opngw-dashboard, /tasks and /agents)
  reads it. Before you rename, remove or change a field, message the dashboard session
  first. A new optional field is fine; tell them about it.
- **One gate.** `scripts/check.sh` must print `check: ok` before every commit.
- **Docs in the same commit.** Update README.md and SKILL.md together with any change to
  behaviour.
- **Language.** Everything in the repo is in English.
- **Commits.** Commit and push every green step on `main` (pull --rebase first).
- **Restart the engine** after code changes: `systemctl --user restart devmonitor`.
  Hooks load the new code on their own with the next event.
