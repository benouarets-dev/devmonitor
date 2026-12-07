"""Adapters for other coding agents: native hook payload -> neutral events.

`bin/devmonitor-adapter <agent>` is the command the agents' own hook systems run.
It converts the payload (stdin, or the last argv argument for Codex `notify`) into
the neutral format of devmonitor.agents and applies it. It never fails the agent:
errors go to hook.log, exit code 0. On Stop it hands waiting devmonitor messages to
agents whose Stop hook can continue the turn (Codex, Factory Droid).

Install targets per project (git-excluded, never a tracked file):
  codex        .codex/hooks.json                (trust once via /hooks in Codex)
  gemini       .gemini/settings.json            (hooks key; skipped if tracked)
  droid        .factory/settings.local.json
  kiro         .kiro/hooks/devmonitor.json
  antigravity  .agents/hooks.json
  pi           .pi/extensions/devmonitor.ts     (trust the project once in Pi)
Hermes has only a global config: `devmonitor install agent hermes` prints the snippet.
"""

from __future__ import annotations

import json
import os
import shlex
import subprocess
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
ADAPTER_ENTRY = REPO / "bin" / "devmonitor-adapter"
MARKER = "devmonitor-adapter"

# Native hook event -> neutral event, for Claude-shaped payloads.
CLAUDE_SHAPED = {
    "codex": {"SessionStart": "session_start", "UserPromptSubmit": "prompt", "PreToolUse": "tool_start",
              "PostToolUse": "tool_end", "PermissionRequest": "waiting", "Stop": "turn_end",
              "Interrupt": "turn_end", "SessionEnd": "session_end", "SubagentStart": "subagent_start",
              "SubagentStop": "subagent_end"},
    "droid": {"SessionStart": "session_start", "UserPromptSubmit": "prompt", "PreToolUse": "tool_start",
              "PostToolUse": "tool_end", "Stop": "turn_end", "SessionEnd": "session_end",
              "SubagentStop": "subagent_end"},
    "kiro": {"SessionStart": "session_start", "UserPromptSubmit": "prompt", "PreToolUse": "tool_start",
             "PostToolUse": "tool_end", "PermissionRequest": "waiting", "Stop": "turn_end",
             "SessionEnd": "session_end", "SubagentStop": "subagent_end"},
    "gemini": {"SessionStart": "session_start", "BeforeAgent": "prompt", "BeforeTool": "tool_start",
               "AfterTool": "tool_end", "AfterAgent": "turn_end", "SessionEnd": "session_end"},
}
ANTIGRAVITY = {"SessionStart": "session_start", "PreInvocation": "prompt", "PreToolUse": "tool_start",
               "PostToolUse": "tool_end", "Stop": "turn_end"}
HERMES = {"on_session_start": "session_start", "pre_llm_call": "prompt", "pre_tool_call": "tool_start",
          "post_tool_call": "tool_end", "pre_approval_request": "waiting", "on_session_end": "turn_end",
          "on_session_finalize": "session_end", "subagent_start": "subagent_start",
          "subagent_stop": "subagent_end"}
# Agents whose Stop hook can continue the turn with a reason: devmonitor messages go there.
STOP_DELIVERY = {"codex", "droid"}
ADAPTERS = ("codex", "gemini", "droid", "kiro", "antigravity", "pi", "hermes")


def _s(value) -> str | None:
    return value if isinstance(value, str) and value else None


def convert(agent: str, p: dict) -> list[dict]:
    """Neutral events for one native payload (empty when nothing maps)."""
    if agent in CLAUDE_SHAPED:
        kind = CLAUDE_SHAPED[agent].get(str(p.get("hook_event_name")))
        if agent == "gemini" and p.get("hook_event_name") == "Notification" \
                and p.get("notification_type") == "ToolPermission":
            kind = "waiting"
        if not kind or not _s(p.get("session_id")):
            return []
        ev = {"agent": agent, "session_id": p["session_id"], "event": kind, "cwd": _s(p.get("cwd"))}
        if kind == "prompt":
            ev["prompt"] = _s(p.get("prompt"))
        if kind.startswith("tool_") or kind == "waiting":
            ev["tool"] = _s(p.get("tool_name")) or "tool"
            ev["tool_use_id"] = _s(p.get("tool_use_id")) or (f"{ev['tool']}-{p.get('turn_id') or ''}"
                                                             if agent == "gemini" else None)
            inp = p.get("tool_input") if isinstance(p.get("tool_input"), dict) else {}
            if _s(inp.get("description")):
                ev["description"] = inp["description"]  # written by the model, like Bash's
            resp = p.get("tool_response")
            if kind == "tool_end" and isinstance(resp, dict) and resp.get("error"):
                ev["event"] = "tool_error"
        if kind.startswith("subagent_"):
            ev["subagent_id"] = _s(p.get("agent_id"))
            ev["subagent_type"] = _s(p.get("agent_type"))
        if _s(p.get("model")):
            ev["model"] = p["model"]
        if agent == "codex" and kind in ("turn_end", "tool_end", "session_end") and _s(p.get("transcript_path")):
            usage = codex_usage(Path(p["transcript_path"]), _s(p.get("model")))
            if usage:
                ev["usage"] = usage
        return [ev]
    if agent == "codex-notify":  # legacy notify: one call per finished turn
        if p.get("type") != "agent-turn-complete" or not _s(p.get("thread-id")):
            return []
        return [{"agent": "codex", "session_id": p["thread-id"], "event": "turn_end", "cwd": _s(p.get("cwd"))}]
    if agent == "antigravity":
        kind = ANTIGRAVITY.get(str(p.get("hookEventName")))
        if not kind or not _s(p.get("conversationId")):
            return []
        ev = {"agent": agent, "session_id": p["conversationId"], "event": kind,
              "cwd": _s(p.get("cwd")) or next(iter(p.get("workspacePaths") or []), None),
              "model": _s(p.get("modelName"))}
        if kind == "prompt":
            ev["prompt"] = _s(p.get("lastUserInput"))
        call = p.get("toolCall") if isinstance(p.get("toolCall"), dict) else {}
        if kind.startswith("tool_"):
            ev["tool"] = _s(call.get("name")) or "tool"
            ev["tool_use_id"] = _s(call.get("id"))
            if kind == "tool_end" and p.get("error"):
                ev["event"] = "tool_error"
        return [ev]
    if agent == "hermes":
        kind = HERMES.get(str(p.get("hook_event_name")))
        extra = p.get("extra") if isinstance(p.get("extra"), dict) else {}
        sid = _s(p.get("session_id")) or _s(extra.get("session_id"))
        if not kind or not sid:
            return []
        ev = {"agent": agent, "session_id": sid, "event": kind, "cwd": _s(p.get("cwd")),
              "model": _s(extra.get("model"))}
        if kind == "prompt":
            ev["prompt"] = _s(extra.get("user_message"))
        if kind.startswith("tool_"):
            ev["tool"] = _s(p.get("tool_name")) or _s(extra.get("tool_name")) or "tool"
        if kind == "waiting":
            ev["tool"] = "approval"
        return [ev]
    return []


def codex_usage(path: Path, model: str | None = None) -> dict | None:
    """Session token totals from the tail of a Codex rollout file."""
    try:
        with open(path, "rb") as fh:
            fh.seek(0, os.SEEK_END)
            size = fh.tell()
            fh.seek(max(0, size - 512 * 1024))
            lines = fh.read().splitlines()
    except OSError:
        return None
    for raw in reversed(lines):
        if b"token" not in raw and b"turn_context" not in raw:
            continue
        try:
            line = json.loads(raw)
        except ValueError:
            continue
        payload = line.get("payload") if isinstance(line, dict) else None
        if not isinstance(payload, dict):
            continue
        total = None
        if line.get("type") == "token_usage_record":
            total = payload.get("thread_token_usage")
            model = _s(payload.get("model")) or model
        elif line.get("type") == "event_msg" and payload.get("type") == "token_count":
            total = (payload.get("info") or {}).get("total_token_usage")
        elif line.get("type") == "turn_context" and not model:
            model = _s(payload.get("model"))
            continue
        if isinstance(total, dict):
            cached = int(total.get("cached_input_tokens") or 0)
            return {"model": model or "codex",
                    "input_tokens": max(0, int(total.get("input_tokens") or 0) - cached),
                    "output_tokens": int(total.get("output_tokens") or 0),
                    "cache_read_tokens": cached,
                    "cache_creation_tokens": int(total.get("cache_write_input_tokens") or 0)}
    return None


def agent_pid(agent: str) -> int | None:
    """The agent process this hook runs under (nearest ancestor matching its signature)."""
    from devmonitor import procs
    from devmonitor.mail import _parent

    want = "codex" if agent == "codex-notify" else agent
    pid = os.getppid()
    for _ in range(12):
        if pid <= 1:
            return None
        try:
            with open(f"/proc/{pid}/cmdline", "rb") as fh:
                argv = [a.decode(errors="replace") for a in fh.read().split(b"\0") if a]
        except OSError:
            try:
                argv = shlex.split(subprocess.run(["ps", "-o", "args=", "-p", str(pid)], capture_output=True,
                                                  text=True, timeout=5).stdout.strip())
            except (OSError, ValueError, subprocess.SubprocessError):
                return None
        if procs.classify(argv) == want:
            return pid
        pid = _parent(pid)
    return None


def run(cfg, agent: str, raw: str) -> str | None:
    """Applies one native payload. Returns stdout for the agent (message delivery) or None."""
    from devmonitor import agents

    payload = json.loads(raw) if raw.strip() else {}
    out = None
    for ev in convert(agent, payload if isinstance(payload, dict) else {}):
        ev = {k: v for k, v in ev.items() if v is not None}
        if ev["event"] in ("session_start", "prompt"):
            pid = agent_pid(agent)
            if pid:
                ev["pid"] = pid
        key = agents.handle(cfg, ev)
        if ev["event"] == "turn_end" and ev["agent"] in STOP_DELIVERY and not payload.get("stop_hook_active"):
            from devmonitor import mail

            msgs = mail.read_inbox(cfg, key)
            if msgs:
                out = json.dumps({"decision": "block", "reason": mail.format_messages(msgs)})
    return out


# ---------------------------------------------------------------- install

def command(agent: str) -> str:
    from devmonitor.install import python_cmd

    return f"{python_cmd()} -S {shlex.quote(str(ADAPTER_ENTRY))} {agent}"


def _claude_style(agent: str, events: list[str], timeout, async_ok: bool) -> dict:
    hooks = {}
    for e in events:
        h = {"type": "command", "command": command(agent), "timeout": timeout}
        if async_ok and e != "Stop":
            h["async"] = True
        hooks[e] = [{"hooks": [h]}]
    return hooks


def _strip(groups: list) -> list:
    return [g for g in groups if MARKER not in json.dumps(g)]


def _merge_hooks_key(data: dict, ours: dict) -> dict:
    hooks = data.setdefault("hooks", {})
    for event in list(hooks):
        if isinstance(hooks[event], list):
            hooks[event] = _strip(hooks[event])
            if not hooks[event]:
                del hooks[event]
    for event, groups in ours.items():
        hooks.setdefault(event, []).extend(groups)
    return data


def target(agent: str) -> str:
    return {"codex": ".codex/hooks.json", "gemini": ".gemini/settings.json",
            "droid": ".factory/settings.local.json", "kiro": ".kiro/hooks/devmonitor.json",
            "antigravity": ".agents/hooks.json", "pi": ".pi/extensions/devmonitor.ts"}[agent]


def render_target(agent: str, current: str | None) -> str:
    """The new content of the agent's project file (merged with what is there)."""
    if agent == "pi":
        src = (REPO / "adapters" / "pi" / "devmonitor.ts").read_text()
        return src.replace("__DEVMONITOR__", str(REPO / "bin" / "devmonitor"))
    if agent == "kiro":
        trig = ("SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PermissionRequest", "Stop",
                "SessionEnd")
        return json.dumps({"version": "v1", "hooks": [
            {"name": f"devmonitor {t}", "trigger": t, "action": {"type": "command", "command": command(agent)},
             "timeout": 10} for t in trig]}, indent=2) + "\n"
    data = json.loads(current) if current and current.strip() else {}
    if not isinstance(data, dict):
        raise ValueError("not a JSON object")
    if agent == "codex":
        ours = _claude_style(agent, list(CLAUDE_SHAPED["codex"]), 10, True)
    elif agent == "droid":
        ours = _claude_style(agent, list(CLAUDE_SHAPED["droid"]), 10, False)
    elif agent == "gemini":
        ours = _claude_style(agent, list(CLAUDE_SHAPED["gemini"]) + ["Notification"], 10000, False)
    elif agent == "antigravity":
        data = {k: v for k, v in data.items() if MARKER not in json.dumps(v)}
        group: dict = {"enabled": True}
        for e in ANTIGRAVITY:
            h = {"type": "command", "command": command(agent), "timeout": 10}
            group[e] = [{"matcher": ".*", "hooks": [h]}] if "Tool" in e else [h]
        data["devmonitor"] = group
        return json.dumps(data, indent=2) + "\n"
    else:
        raise ValueError(f"no project install for {agent}")
    return json.dumps(_merge_hooks_key(data, ours), indent=2) + "\n"


def _tracked(project: Path, rel: str) -> bool:
    return subprocess.run(["git", "-C", str(project), "ls-files", "--error-unmatch", rel],
                          capture_output=True).returncode == 0


def install(project: Path, agent: str, dry_run: bool = False) -> str | None:
    """Installs one agent adapter into a project. Returns a note, or None if current."""
    from devmonitor.install import ensure_ignored

    rel = target(agent)
    path = project / rel
    if (project / ".git").exists() and _tracked(project, rel):
        return f"skipped {path}: tracked by git (add the devmonitor hooks by hand)"
    current = path.read_text() if path.exists() else None
    try:
        new = render_target(agent, current)
    except ValueError as exc:
        return f"skipped {path}: {exc}"
    if new == current:
        return None
    if dry_run:
        return f"would write {path}"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(new)
    ensure_ignored(project, rel)
    return f"{agent} adapter: {path}"


def uninstall(project: Path, agent: str) -> str | None:
    path = project / target(agent)
    if not path.exists() or MARKER not in path.read_text() and agent != "pi":
        return None
    if agent in ("kiro", "pi"):
        path.unlink()
        return f"removed {path}"
    data = json.loads(path.read_text())
    if agent == "antigravity":
        data.pop("devmonitor", None)
    else:
        _merge_hooks_key(data, {})
        if not data.get("hooks"):
            data.pop("hooks", None)
    if data:
        path.write_text(json.dumps(data, indent=2) + "\n")
    else:
        path.unlink()
    return f"removed devmonitor from {path}"


def installed_agents(home: Path | None = None) -> list[str]:
    """Agents whose home folder exists on this machine (auto-sync installs their adapters)."""
    home = home or Path.home()
    checks = {"codex": [".codex"], "gemini": [".gemini/settings.json", ".gemini/tmp"],
              "droid": [".factory"], "kiro": [".kiro"],
              "antigravity": [".gemini/antigravity", ".gemini/antigravity-cli", ".gemini/antigravity-ide"],
              "pi": [".pi/agent"]}
    return [a for a, paths in checks.items() if any((home / p).exists() for p in paths)]


HERMES_SNIPPET = """# ~/.hermes/config.yaml (merge into an existing hooks: block)
hooks:
{events}
# then approve once in Hermes, or pre-approve in ~/.hermes/shell-hooks-allowlist.json
"""


def hermes_snippet() -> str:
    lines = []
    for event in HERMES:
        lines.append(f"  {event}:\n    - command: \"{command('hermes')}\"\n      timeout: 10")
    return HERMES_SNIPPET.format(events="\n".join(lines))
