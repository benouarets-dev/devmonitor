# devmonitor: rules for working in this repo

- **Usage:** read `skills/devmonitor/SKILL.md` first. It is the reference for setup,
  troubleshooting and the file contract.
- **Standard library only.** No dependencies (go.mod has no require lines).
- **Go builds are throttled.** Run every `go build` and `go test` with
  `GOMAXPROCS=2 GOFLAGS=-p=2`.
- **Keep the hook path lean.** `devmonitor hook` runs async on every Claude Code event.
  `internal/hook`, `internal/events`, `internal/render`, `internal/store` and
  `internal/config` must stay small and fast: no heavy packages, no subprocesses.
- **Order the events.** Hooks run async, so events can arrive out of order. Keep the
  `event_ms` ordering rules in `events.ApplyEvent`.
- **Hooks never fail.** `devmonitor hook` always exits 0, prints nothing and logs to
  `hook.log`. The only exception is `devmonitor inbox`: it exits 2 on purpose, with
  messages on stderr, to wake the session (`asyncRewake`); on any error it exits 0.
- **No secrets in output.** Tool summaries come only from `events.ToolDetail`, and
  the secret-safety test for tool calls must stay green.
- **Write nothing else into checkouts.** The only file devmonitor writes into a project
  is the git-ignored `.claude/settings.local.json`. Backups and state go to the state dir;
  any other file there breaks gates.
- **Hooks stay per project.** Never install them into `~/.claude/settings.json` unless
  the user asks for it explicitly.
- **The file contract is frozen.** The dashboard (opngw-dashboard, /tasks and /agents)
  reads it. Before you rename, remove or change a field, message the dashboard session
  first. A new optional field is fine; tell them about it.
- **One gate.** `scripts/check.sh` is the gate and must print `check: ok` before every commit.
- **Docs in the same commit.** Update README.md and SKILL.md together with any change to
  behaviour.
- **Language.** Everything in the repo is in English.
- **Branches, never directly on `main`:**
  - Work on `<session>/<type>/<topic>`, where type is feat, fix, docs, chore, refactor or
    test, for example `devmonitor/fix/stuck-running`.
  - Use your own worktree:
    `git -C ~/Projects/devmonitor worktree add -b <branch> ~/.cache/<session>/wt/devmonitor origin/main`.
    Never use the shared checkout and never /tmp.
  - Commit each green step and push the branch right after.
  - Merge when green:
    1. `git fetch origin && git rebase origin/main`;
    2. `scripts/check.sh`;
    3. `git push origin <branch>:main` (fast-forward only, no merge commits, no PRs);
    4. delete the branch on origin and locally, and remove the worktree;
    5. `git -C ~/Projects/devmonitor pull --ff-only`.
  - Tell opngw-ceo the branch name before you start and the hashes after the merge.
  - No AI attribution in commits.
- **Restart the engine** after code changes: `systemctl --user restart devmonitor`.
  Hooks load the new code on their own with the next event.
