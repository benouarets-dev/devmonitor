"""Other coding agents: one neutral event format, mapped onto the Claude pipeline.

Adapters (adapters/<agent>/) turn an agent's own hooks, plugins or notify calls
into this format and pipe it into `devmonitor event` (JSON object or JSON lines on
stdin). The same session state, rendering, runs, tool calls, messages and remote
push then apply to every agent.

Event (keys besides agent, session_id and event are optional):
  agent        "codex" | "pi" | "hermes" | "gemini" | … (safe name)
  session_id   the agent's own session/thread id
  event        session_start | prompt | tool_start | tool_end | tool_error | waiting |
               turn_end | session_end | subagent_start | subagent_end
  cwd, name (session name), prompt (first line becomes the title), model, pid
  tool         tool name;  tool_use_id  pairs start and end
  description  a short summary the agent itself wrote (like Bash's description).
               Never a command, URL, query, file content or error text.
  subagent_id, subagent_type (subagent_*)
  usage        cumulative session totals: {model?, input_tokens, output_tokens,
               cache_read_tokens, cache_creation_tokens}
"""

from __future__ import annotations

from devmonitor.store import safe_name

EVENTS = {
    "session_start": "SessionStart",
    "prompt": "UserPromptSubmit",
    "tool_start": "PreToolUse",
    "tool_end": "PostToolUse",
    "tool_error": "PostToolUseFailure",
    "waiting": "PermissionRequest",
    "turn_end": "Stop",
    "session_end": "SessionEnd",
    "subagent_start": "SubagentStart",
    "subagent_end": "SubagentStop",
}
USAGE_KEYS = ("input_tokens", "output_tokens", "cache_read_tokens", "cache_creation_tokens")


class EventError(ValueError):
    pass


def session_key(agent: str, session_id: str) -> str:
    return f"{agent}-{session_id}"


def to_hook_event(raw: object) -> tuple[str, dict, dict]:
    """(devmonitor session id, Claude-shaped hook event, extra session fields)."""
    if not isinstance(raw, dict):
        raise EventError("event must be an object")
    agent, sid, kind = raw.get("agent"), raw.get("session_id"), raw.get("event")
    if not isinstance(agent, str) or safe_name(agent) != agent or len(agent) > 32 or agent == "claude":
        raise EventError("invalid agent")
    if not isinstance(sid, str) or not sid or len(sid) > 200:
        raise EventError("invalid session_id")
    if kind not in EVENTS:
        raise EventError(f"unknown event {kind!r}")
    key = session_key(agent, sid)
    event: dict = {"session_id": key, "hook_event_name": EVENTS[kind]}
    for k in ("cwd", "prompt", "tool_use_id"):
        if isinstance(raw.get(k), str):
            event[k] = raw[k]
    if isinstance(raw.get("name"), str):
        event["session_name"] = raw["name"][:100]
    if kind.startswith("tool_"):
        event["tool_name"] = str(raw.get("tool") or "tool")[:60]
        desc = raw.get("description")
        event["tool_input"] = {"description": str(desc)[:200]} if isinstance(desc, str) and desc else {}
    if kind == "waiting":
        event["tool_name"] = str(raw.get("tool") or "")[:60]
    if kind.startswith("subagent_"):
        event["agent_id"] = str(raw.get("subagent_id") or "")[:100]
        event["agent_type"] = str(raw.get("subagent_type") or "subagent")[:60]
    extra: dict = {"agent": agent}
    if isinstance(raw.get("pid"), int):
        extra["pid"] = raw["pid"]
    if isinstance(raw.get("model"), str):
        extra["model"] = raw["model"][:100]
    usage = raw.get("usage")
    if isinstance(usage, dict):
        counts = {k: int(usage.get(k) or 0) for k in USAGE_KEYS}
        extra["agent_usage"] = {str(usage.get("model") or raw.get("model") or "unknown")[:100]: counts}
    return key, event, extra


def handle(cfg, raw: object, started_ms: int | None = None) -> str:
    """Applies one neutral event and renders the session. Returns the session id."""
    import time

    from devmonitor import store
    from devmonitor.events import apply_event
    from devmonitor.render import now_iso, output_path, render_session

    key, event, extra = to_hook_event(raw)
    now = now_iso()
    with store.edit_session(cfg, key) as session:
        apply_event(session, event, now, started_ms or int(time.time() * 1000))
        usage = extra.pop("agent_usage", None)
        if usage:
            session.setdefault("agent_usage", {}).update(usage)
        session.update(extra)
        snapshot = dict(session)
    store.write_json(output_path(cfg, snapshot), render_session(cfg, snapshot), only_if_changed=True)
    return key


def usage_summary(session: dict) -> dict | None:
    per_model = session.get("agent_usage") or {}
    models = [{"model": m, **{k: int(c.get(k) or 0) for k in USAGE_KEYS}}
              for m, c in sorted(per_model.items()) if isinstance(c, dict)]
    models = [m for m in models if any(m[k] for k in USAGE_KEYS)]
    if not models:
        return None
    total = {k: sum(m[k] for m in models) for k in USAGE_KEYS}
    return {"total": total, "models": models}
