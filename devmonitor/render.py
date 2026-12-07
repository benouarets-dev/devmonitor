"""Turns session state into the dashboard's task file format.

opngw-dashboard reads data/tasks.d/*.json:
  {"owner", "updated", "tasks": [{title, state, note?, estimate_min?, started?}]}
with state one of running | blocked | queued | done. Extra keys are ignored
by the dashboard; devmonitor marks its files with "generator": "devmonitor".
"""

from __future__ import annotations

from datetime import datetime, timezone
from pathlib import Path

from devmonitor import store
from devmonitor.config import Config
from devmonitor.store import safe_name

GENERATOR = "devmonitor"


def now_iso() -> str:
    return datetime.now(timezone.utc).astimezone().isoformat(timespec="seconds")


def parse_iso(value: str | None) -> datetime | None:
    if not value:
        return None
    try:
        return datetime.fromisoformat(value)
    except ValueError:
        return None


def age_seconds(value: str | None, now: datetime) -> float | None:
    t = parse_iso(value)
    return None if t is None else (now - t).total_seconds()


def minutes(seconds: float) -> str:
    m = int(seconds // 60)
    return f"{m} min" if m < 120 else f"{m // 60} h"


def output_name(cfg: Config, session: dict) -> str:
    project = safe_name(session.get("project") or "session")
    return f"{cfg.prefix}{project}-{safe_name(session['session_id'])[:8]}.json"


def output_path(cfg: Config, session: dict) -> Path:
    return cfg.tasks_dir / output_name(cfg, session)


def owner(session: dict) -> str:
    """The Claude session name when known (what other sessions address), else project · id8."""
    if session.get("name"):
        return str(session["name"])
    return f"{session.get('project') or 'session'} · {str(session['session_id'])[:8]}"


def session_task(cfg: Config, session: dict, now: datetime) -> dict:
    project = session.get("project") or "session"
    phase = session.get("phase") or "idle"
    from devmonitor.events import prompt_title

    # Cleaned again here so titles stored before a cleaner fix get repaired too.
    title = prompt_title(session.get("prompt")) or f"Claude session in {project}"
    task: dict = {"title": title, "kind": "session", "phase": phase, "updated_at": session.get("last_event")}
    quiet = age_seconds(session.get("last_event"), now) or 0

    if phase == "working":
        task["state"] = "running"
        note = session.get("activity") or "thinking"
        if quiet >= cfg.quiet_after:
            note += f" · no event for {minutes(quiet)}"
        task["note"] = note
        task["started"] = session.get("turn_started") or session.get("started")
    elif phase == "waiting":
        task["state"] = "blocked"
        task["note"] = session.get("waiting_reason") or "waiting for the user"
        task["started"] = session.get("turn_started") or session.get("started")
    elif phase == "ended":
        task["state"] = "done"
        task["note"] = "session ended" + (f" ({session['end_reason']})" if session.get("end_reason") else "")
    else:
        task["state"] = "done"
        task["note"] = "turn finished · waiting for the next prompt"
    tools = session.get("tools")
    if tools:
        task["note"] += f" · {tools} tool calls"
    return task


def agent_tasks(cfg: Config, session: dict, now: datetime) -> list[dict]:
    out = []
    for agent_id, a in (session.get("agents") or {}).items():
        if a.get("state") == "done":
            age = age_seconds(a.get("ended"), now)
            if age is not None and age > cfg.keep_agents:
                continue
        task = {
            "title": f"Agent: {a.get('title') or a.get('type') or 'subagent'}",
            "state": "running" if a.get("state") == "running" else "done",
            "kind": "agent",
            "agent_id": agent_id,
            "parent_agent_id": a.get("parent"),
            "model": a.get("model"),
            "updated_at": a.get("updated") or a.get("ended") or a.get("started"),
        }
        note = [x for x in (a.get("type"), a.get("activity")) if x]
        if note:
            task["note"] = " · ".join(note)
        if a.get("started"):
            task["started"] = a["started"]
        out.append(task)
    out.sort(key=lambda t: (t["state"] != "running", t.get("started") or ""))
    return out


def todo_tasks(session: dict) -> list[dict]:
    items = list(session.get("todos") or [])
    items += list((session.get("tasks") or {}).values())
    out = []
    for t in items:
        state = t.get("state") or "queued"
        task = {"title": t.get("title") or "(untitled)", "state": state, "kind": "todo", "updated_at": t.get("updated")}
        if state == "running" and t.get("label") and t["label"] != t["title"]:
            task["note"] = t["label"]
        if t.get("started"):
            task["started"] = t["started"]
        out.append(task)
    return out


RUN_WINDOW = 24 * 3600


def runs(session: dict, now: datetime) -> list[dict]:
    out = []
    for r in session.get("runs") or []:
        age = age_seconds(r.get("ended_at") or r.get("started_at"), now)
        if r.get("ended_at") and age is not None and age > RUN_WINDOW:
            continue
        out.append(dict(r))
    return out


def tool_calls(session: dict) -> list[dict]:
    return [{k: v for k, v in c.items() if k != "started_ms"} for c in session.get("tool_calls") or []]


def render_session(cfg: Config, session: dict, now: datetime | None = None) -> dict:
    now = now or datetime.now(timezone.utc).astimezone()
    tasks = [session_task(cfg, session, now)]
    tasks += agent_tasks(cfg, session, now)
    tasks += todo_tasks(session)
    return {
        "owner": owner(session),
        "updated": session.get("last_event"),
        "generator": GENERATOR,
        "host": cfg.host,
        "agent": session.get("agent") or "claude",
        "session_id": session["session_id"],
        "session_name": session.get("name"),
        "project_dir": session.get("project_dir"),
        "source": session.get("source_kind", "hooks"),
        "tasks": tasks,
        "runs": runs(session, now),
        "tool_calls": tool_calls(session),
        "usage": _usage(cfg, session),
    }


def _usage(cfg: Config, session: dict) -> dict | None:
    if session.get("agent_usage"):
        from devmonitor.agents import usage_summary

        return usage_summary(session)
    from devmonitor import usage

    return usage.summary(store.read_json(usage.usage_path(cfg, session["session_id"])))


_REGISTRY_STATE = {"busy": "running", "idle": "done", "waiting": "blocked"}


def registry_session(entry: dict) -> dict:
    """Minimal session state for a live session that has sent no hook event yet."""
    from devmonitor.events import project_root

    cwd = entry.get("cwd") or ""
    root = project_root(cwd) if cwd else None
    updated = entry.get("updatedAt") or entry.get("startedAt")
    last = datetime.fromtimestamp(updated / 1000, timezone.utc).astimezone().isoformat(timespec="seconds") if updated else None
    return {
        "session_id": entry["sessionId"],
        "name": entry.get("name"),
        "project": root.name if root else None,
        "project_dir": str(root) if root else None,
        "cwd": cwd,
        "last_event": last,
        "registry_status": entry.get("status"),
        "source_kind": "registry",
    }


def render_registry_session(session: dict, host: str | None = None) -> dict:
    status = session.get("registry_status") or "unknown"
    task = {
        "title": f"Claude session {session.get('name') or str(session['session_id'])[:8]}",
        "state": _REGISTRY_STATE.get(status, "running"),
        "kind": "session",
        "phase": status,
        "note": f"status {status} · no devmonitor hooks in this session",
        "updated_at": session.get("last_event"),
    }
    return {
        "owner": owner(session),
        "updated": session.get("last_event"),
        "generator": GENERATOR,
        "host": host,
        "agent": "claude",
        "session_id": session["session_id"],
        "session_name": session.get("name"),
        "project_dir": session.get("project_dir"),
        "source": "registry",
        "tasks": [task],
    }


AGENT_TITLES = {"codex": "Codex", "pi": "Pi", "hermes": "Hermes", "antigravity": "Antigravity",
                "gemini": "Gemini CLI", "opencode": "OpenCode", "aider": "Aider", "cursor": "Cursor Agent",
                "amp": "Amp", "qwen": "Qwen Code", "crush": "Crush", "droid": "Factory Droid", "kiro": "Kiro"}


def agent_title(agent: str) -> str:
    return AGENT_TITLES.get(agent, agent)


def process_session(proc: dict, now: datetime) -> dict:
    """Minimal session state for an agent seen only as a running process."""
    from devmonitor.events import project_root

    cwd = proc.get("cwd") or ""
    root = project_root(cwd) if cwd else None
    return {
        "session_id": f"{proc['agent']}-pid{proc['pid']}",
        "agent": proc["agent"],
        "pid": proc["pid"],
        "project": root.name if root else None,
        "project_dir": str(root) if root else None,
        "cwd": cwd,
        "last_event": now.isoformat(timespec="seconds"),
    }


def render_process_session(session: dict, host: str | None = None) -> dict:
    title = agent_title(session["agent"])
    return {
        "owner": f"{title} · {session.get('project') or 'pid ' + str(session['pid'])}",
        "updated": session.get("last_event"),
        "generator": GENERATOR,
        "host": host,
        "agent": session["agent"],
        "session_id": session["session_id"],
        "session_name": None,
        "project_dir": session.get("project_dir"),
        "source": "process",
        "tasks": [{
            "title": f"{title} session in {session.get('project') or session.get('cwd') or '?'}",
            "state": "running",
            "kind": "session",
            "phase": "unknown",
            "note": "process seen · no devmonitor adapter",
            "updated_at": session.get("last_event"),
        }],
    }
