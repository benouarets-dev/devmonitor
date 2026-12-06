"""Turns session state into the dashboard's task file format.

opngw-dashboard reads data/tasks.d/*.json:
  {"owner", "updated", "tasks": [{title, state, note?, estimate_min?, started?}]}
with state one of running | blocked | queued | done. Extra keys are ignored
by the dashboard; devmonitor marks its files with "generator": "devmonitor".
"""

from __future__ import annotations

from datetime import datetime, timezone
from pathlib import Path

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
    return f"{session.get('project') or 'session'} · {str(session['session_id'])[:8]}"


def session_task(cfg: Config, session: dict, now: datetime) -> dict:
    project = session.get("project") or "session"
    phase = session.get("phase") or "idle"
    title = session.get("prompt") or f"Claude session in {project}"
    task: dict = {"title": title, "kind": "session", "phase": phase}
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
        task = {"title": t.get("title") or "(untitled)", "state": state, "kind": "todo"}
        if state == "running" and t.get("label") and t["label"] != t["title"]:
            task["note"] = t["label"]
        if t.get("started"):
            task["started"] = t["started"]
        out.append(task)
    return out


def render_session(cfg: Config, session: dict, now: datetime | None = None) -> dict:
    now = now or datetime.now(timezone.utc).astimezone()
    tasks = [session_task(cfg, session, now)]
    tasks += agent_tasks(cfg, session, now)
    tasks += todo_tasks(session)
    return {
        "owner": owner(session),
        "updated": session.get("last_event"),
        "generator": GENERATOR,
        "session_id": session["session_id"],
        "project_dir": session.get("project_dir"),
        "tasks": tasks,
    }
