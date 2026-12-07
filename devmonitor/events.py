"""Applies one Claude Code hook event to a session state dict.

Session state (stored per session id):
  project, cwd, started, last_event, ended, phase (working|waiting|idle|ended),
  prompt, turn_started, activity, waiting_reason, tools,
  todos: [{title, state, started}], tasks: {id: {title, state, started}},
  agents: {agent_id: {title, type, state, started, ended, activity}},
  pending_agents: [{description, type}]
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

PHASES = ("working", "waiting", "idle", "ended")


def short(text: Any, limit: int = 100) -> str:
    s = " ".join(str(text or "").split())
    return s if len(s) <= limit else s[: limit - 1] + "…"


def first_line(text: Any, limit: int = 120) -> str:
    for line in str(text or "").splitlines():
        if line.strip():
            return short(line, limit)
    return ""


_PATTERNS: dict = {}


def _patterns() -> dict:
    """Compiled on first use: most hook events never need `re`."""
    if not _PATTERNS:
        import re

        _PATTERNS.update(
            # Blocks that are context for the model, not what the user asked: dropped with content.
            drop=re.compile(
                r"<(system-reminder|local-command-stdout|local-command-stderr|command-message)\b[^>]*>.*?</\1>",
                re.S,
            ),
            tag=re.compile(r"</?[A-Za-z][\w:-]*(?:\s[^<>]*)?/?>"),
            cross=re.compile(r"<cross-session-message\b([^>]*)>(.*?)(?:</cross-session-message>|$)", re.S),
            attr=re.compile(r'([\w-]+)="([^"]*)"'),
            cmd_name=re.compile(r"<command-name>(.*?)</command-name>", re.S),
            cmd_args=re.compile(r"<command-args>(.*?)</command-args>", re.S),
            task_note=re.compile(r"<task-notification>(.*?)(?:</task-notification>|$)", re.S),
            task_status=re.compile(r"<status>(.*?)</status>", re.S),
            task_summary=re.compile(r"<summary>(.*?)</summary>", re.S),
            quoted=re.compile(r'"([^"]{1,200})"'),
            hash_id=re.compile(r"#(\d+)"),
            number=re.compile(r"\b(\d+)\b"),
        )
    return _PATTERNS


def prompt_title(prompt: Any, limit: int = 120) -> str:
    """A clean one-line title from a UserPromptSubmit prompt.

    Slash commands become "/cmd args", cross-session messages
    "Message from <name>: <first line>", wrapper tags are stripped and
    system reminders dropped.
    """
    text = str(prompt or "")
    if "<" not in text:
        return first_line(text, limit)
    p = _patterns()
    cmd = p["cmd_name"].search(text)
    if cmd:
        name = cmd.group(1).strip()
        if not name.startswith("/"):
            name = "/" + name
        args = p["cmd_args"].search(text)
        return short(f"{name} {first_line(args.group(1)) if args else ''}".strip(), limit)
    note = p["task_note"].search(text)
    if note:
        # A background task finished: never show its id or output path, only the
        # status and its description (the quoted part of the summary).
        body = note.group(1)
        status = p["task_status"].search(body)
        summary = p["task_summary"].search(body)
        label = ""
        if summary:
            quoted = p["quoted"].search(summary.group(1))
            label = quoted.group(1) if quoted else first_line(summary.group(1))
        state = first_line(status.group(1)) if status else "finished"
        return short(f"Background task {state}: {label}" if label else f"Background task {state}", limit)
    cross = p["cross"].search(text)
    if cross:
        attrs = dict(p["attr"].findall(cross.group(1)))
        sender = attrs.get("from-name") or attrs.get("from") or "another session"
        body = first_line(p["tag"].sub("", p["drop"].sub("", cross.group(2))), limit)
        return short(f"Message from {sender}: {body}" if body else f"Message from {sender}", limit)
    return first_line(p["tag"].sub("", p["drop"].sub("", text)), limit)


def project_root(cwd: str) -> Path:
    """Nearest parent with a .git entry, else cwd itself."""
    p = Path(cwd)
    for candidate in (p, *p.parents):
        if (candidate / ".git").exists():
            return candidate
    return p


def _rel(path: Any, cwd: str | None) -> str:
    s = str(path or "")
    if cwd and s.startswith(cwd.rstrip("/") + "/"):
        return s[len(cwd.rstrip("/")) + 1 :]
    home = str(Path.home())
    if s.startswith(home + "/"):
        return "~" + s[len(home) :]
    return s


def tool_detail(tool: str, inp: Any, cwd: str | None = None) -> str | None:
    """A short, secret-safe detail for a tool call: never raw commands, URLs,
    queries, file contents or results. Bash only shows its `description`."""
    inp = inp if isinstance(inp, dict) else {}
    if tool == "Bash":
        return short(inp.get("description"), 80) or None
    if tool in ("Edit", "Write", "Read", "NotebookEdit", "MultiEdit"):
        path = inp.get("file_path") or inp.get("notebook_path")
        return _rel(path, cwd) if path else None
    if tool in ("Grep", "Glob"):
        return short(inp.get("pattern"), 60) or None
    if tool in ("Agent", "Task"):
        return short(inp.get("description") or inp.get("subagent_type"), 80) or None
    return None


def tool_label(tool: str) -> str:
    if tool.startswith("mcp__"):
        parts = tool.split("__")
        return f"{parts[1]}: {parts[-1]}" if len(parts) >= 3 else tool
    return tool


def describe_tool(tool: str, inp: Any, cwd: str | None = None) -> str:
    detail = tool_detail(tool, inp, cwd)
    label = tool_label(tool)
    if not detail:
        return label
    sep = ": " if tool in ("Bash", "Agent", "Task") else " "
    return f"{'Agent' if tool == 'Task' else label}{sep}{detail}"


MAX_RUNS = 50
MAX_TOOL_CALLS = 10


def _open_run(session: dict) -> dict | None:
    runs = session.get("runs") or []
    return runs[-1] if runs and runs[-1].get("ended_at") is None else None


def _close_run(session: dict, now: str, outcome: str) -> None:
    run = _open_run(session)
    if run:
        run["ended_at"] = now
        run["outcome"] = outcome


def close_open_run(session: dict, now: str, outcome: str) -> None:
    """Public for the engine (registry says idle, Stop never arrived)."""
    _close_run(session, now, outcome)


def _set_run_outcome(session: dict, outcome: str) -> None:
    run = _open_run(session)
    if run:
        run["outcome"] = outcome


def _start_tool_call(session: dict, event: dict, tool: str, inp: dict, cwd, now: str, now_ms: int) -> None:
    calls = session.setdefault("tool_calls", [])
    seq = int(session.get("tool_seq") or 0) + 1
    session["tool_seq"] = seq
    call = {
        "id": str(event.get("tool_use_id") or f"t{seq}"),
        "tool": tool_label(tool),
        "status": "running",
        "started_at": now,
        "started_ms": now_ms,
        "duration_ms": None,
        "summary": tool_detail(tool, inp, cwd) or tool_label(tool),
    }
    if event.get("agent_id"):
        call["agent_id"] = event["agent_id"]
    early = (session.get("early_done") or {}).pop(call["id"], None)
    if early:  # its PostToolUse got the lock first
        call["status"] = "error" if early["failed"] else "success"
        call["duration_ms"] = max(0, int(early["ms"]) - now_ms)
        if early["failed"]:
            call["error"] = early["error"]
    calls.append(call)
    del calls[:-MAX_TOOL_CALLS]


def _finish_tool_call(session: dict, event: dict, tool: str, failed: bool, now_ms: int) -> None:
    calls = session.get("tool_calls") or []
    tid = event.get("tool_use_id")
    call = None
    if tid:
        call = next((c for c in reversed(calls) if c["id"] == str(tid)), None)
    if call is None and not tid:
        call = next((c for c in reversed(calls) if c["status"] == "running" and c["tool"] == tool_label(tool)), None)
    if call is None:
        if tid:  # arrived before its PreToolUse: settle it when the start shows up
            early = session.setdefault("early_done", {})
            early[str(tid)] = {
                "failed": failed,
                "ms": now_ms,
                "error": "interrupted" if event.get("is_interrupt") else "tool failed",
            }
            for key in list(early)[:-20]:
                del early[key]
        return
    call["status"] = "error" if failed else "success"
    if call.get("started_ms") is not None:
        call["duration_ms"] = max(0, now_ms - int(call["started_ms"]))
    if failed:
        call["error"] = "interrupted" if event.get("is_interrupt") else "tool failed"


_TODO_STATE = {
    "pending": "queued",
    "in_progress": "running",
    "completed": "done",
}


def _todo_state(value: Any) -> str:
    return _TODO_STATE.get(str(value or "").lower(), "queued")


def _find_id(value: Any) -> str | None:
    """Pulls a task id out of a TaskCreate tool_response (dict or text)."""
    if isinstance(value, dict):
        for key in ("taskId", "task_id", "id"):
            if value.get(key) not in (None, ""):
                return str(value[key])
        for v in value.values():
            found = _find_id(v)
            if found:
                return found
        return None
    if isinstance(value, list):
        for v in value:
            found = _find_id(v)
            if found:
                return found
        return None
    if isinstance(value, str):
        try:
            return _find_id(json.loads(value))
        except (json.JSONDecodeError, ValueError):
            p = _patterns()
            m = p["hash_id"].search(value) or p["number"].search(value)
            return m.group(1) if m else None
    return None


def _apply_todos(session: dict, todos: Any, now: str) -> None:
    if not isinstance(todos, list):
        return
    previous = {t.get("title"): t for t in session.get("todos", [])}
    out = []
    for t in todos:
        if not isinstance(t, dict):
            continue
        state = _todo_state(t.get("status"))
        title = short(t.get("activeForm") if state == "running" and t.get("activeForm") else t.get("content"), 140)
        key = short(t.get("content"), 140)
        old = previous.get(key) or {}
        started = old.get("started") or (now if state == "running" else None)
        changed = old.get("state") != state or old.get("label") != title
        updated = now if changed or not old.get("updated") else old["updated"]
        out.append({"title": key, "label": title, "state": state, "started": started, "updated": updated})
    session["todos"] = out


def _apply_task_tool(session: dict, tool: str, inp: dict, response: Any, now: str) -> None:
    tasks: dict = session.setdefault("tasks", {})
    if tool == "TaskCreate":
        tid = _find_id(response) or str(len(tasks) + 1)
        tasks[tid] = {
            "title": short(inp.get("subject") or inp.get("description"), 140),
            "label": short(inp.get("activeForm"), 140) or None,
            "state": "queued",
            "started": None,
            "updated": now,
        }
    elif tool == "TaskUpdate":
        tid = str(inp.get("taskId") or inp.get("task_id") or inp.get("id") or "")
        if not tid:
            return
        status = str(inp.get("status") or "").lower()
        if status == "deleted":
            tasks.pop(tid, None)
            return
        task = tasks.setdefault(tid, {"title": f"Task #{tid}", "label": None, "state": "queued", "started": None})
        task["updated"] = now
        if inp.get("subject"):
            task["title"] = short(inp["subject"], 140)
        if inp.get("activeForm"):
            task["label"] = short(inp["activeForm"], 140)
        if status:
            task["state"] = _todo_state(status)
            if task["state"] == "running" and not task.get("started"):
                task["started"] = now


# Events that open or close a run; they always apply, even when they arrive late.
RUN_BOUNDARIES = ("UserPromptSubmit", "Stop", "StopFailure", "SessionEnd", "SessionStart")
_PHASE_KEYS = ("phase", "activity", "waiting_reason", "turn_started")


def apply_event(session: dict, event: dict, now: str, now_ms: int | None = None) -> dict:
    """Mutates and returns `session` for one hook payload.

    Hooks run async (in the background), so two events of one session can reach the
    lock out of order. `now_ms` is the moment the hook process started. An event
    older than the newest one already applied still updates its bookkeeping (tool
    calls, todos, agents, counters) but must not turn the session's phase back.
    """
    if now_ms is None:
        import time

        now_ms = int(time.time() * 1000)
    newest = int(session.get("event_ms") or 0)
    name = event.get("hook_event_name") or ""
    keep = None
    if now_ms < newest and name not in RUN_BOUNDARIES:
        run = _open_run(session)
        keep = ({k: session.get(k) for k in _PHASE_KEYS}, run.get("outcome") if run else None)
    _apply(session, event, now, now_ms)
    if keep is not None:
        session.update(keep[0])
        run = _open_run(session)
        if run is not None and keep[1]:
            run["outcome"] = keep[1]
    session["event_ms"] = max(newest, now_ms)
    return session


def _take_pending(session: dict, agent_type: str | None) -> dict | None:
    """The Agent tool call a subagent belongs to (same type first, else the oldest)."""
    pending = session.get("pending_agents") or []
    match = next((p for p in pending if p.get("type") == agent_type), None) or (pending[0] if pending else None)
    if match:
        pending.remove(match)
    return match


def prune_agents(session: dict, now, keep_seconds: float = 24 * 3600) -> list[str]:
    """Drops finished agents older than keep_seconds and phantom helper entries
    ("subagent" without a type). Returns the dropped ids."""
    from datetime import datetime

    drop = []
    for agent_id, a in (session.get("agents") or {}).items():
        if a.get("state") != "done":
            continue
        if not a.get("type") and a.get("title") in (None, "", "subagent"):
            drop.append(agent_id)
            continue
        try:
            ended = datetime.fromisoformat(a.get("ended") or "")
        except ValueError:
            continue
        if (now - ended).total_seconds() > keep_seconds:
            drop.append(agent_id)
    for agent_id in drop:
        del session["agents"][agent_id]
    return drop


def _apply(session: dict, event: dict, now: str, now_ms: int) -> dict:
    name = event.get("hook_event_name") or ""
    cwd = event.get("cwd") or session.get("cwd")
    if cwd and not session.get("project_dir"):
        root = project_root(cwd)
        session["project_dir"] = str(root)
        session["project"] = root.name
    if cwd:
        session["cwd"] = cwd
    session.setdefault("started", now)
    session.setdefault("phase", "idle")
    session["last_event"] = now
    session["last_hook"] = name
    if event.get("session_name"):
        session["name"] = event["session_name"]
    if event.get("transcript_path"):
        session["transcript_path"] = event["transcript_path"]

    agent_id = event.get("agent_id")
    agents: dict = session.setdefault("agents", {})
    tool = str(event.get("tool_name") or "")
    inp = event.get("tool_input") if isinstance(event.get("tool_input"), dict) else {}

    if name == "SessionStart":
        session["phase"] = "idle"
        session["ended"] = None
        session["source"] = event.get("source")
    elif name == "UserPromptSubmit":
        prompt = prompt_title(event.get("prompt"))
        if prompt:
            session["prompt"] = prompt
        session["phase"] = "working"
        session["turn_started"] = now
        session["waiting_reason"] = None
        session["activity"] = None
        # A run still open here never got its Stop (interrupted or superseded).
        _close_run(session, now, "failed")
        seq = int(session.get("run_seq") or 0) + 1
        session["run_seq"] = seq
        runs = session.setdefault("runs", [])
        runs.append({
            "id": f"run-{seq}",
            "started_at": now,
            "ended_at": None,
            "outcome": "running",
            "summary": prompt or None,
            "tool_calls": 0,
        })
        del runs[:-MAX_RUNS]
    elif name == "PreToolUse":
        description = describe_tool(tool, inp, cwd)
        _start_tool_call(session, event, tool, inp, cwd, now, now_ms)
        if agent_id and agent_id in agents:
            agents[agent_id]["activity"] = description
            agents[agent_id]["updated"] = now
        else:
            session["phase"] = "working"
            session["waiting_reason"] = None
            session["activity"] = description
            _set_run_outcome(session, "running")
        if tool in ("Agent", "Task") and (inp.get("description") or inp.get("subagent_type")):
            session.setdefault("pending_agents", []).append(
                {"description": short(inp.get("description"), 100), "type": inp.get("subagent_type"),
                 "parent": agent_id if agent_id in agents else None,
                 "model": inp.get("model")}
            )
            session["pending_agents"] = session["pending_agents"][-20:]
    elif name in ("PostToolUse", "PostToolUseFailure"):
        session["tools"] = int(session.get("tools") or 0) + 1
        _finish_tool_call(session, event, tool, name == "PostToolUseFailure", now_ms)
        if (run := _open_run(session)) is not None:
            run["tool_calls"] = int(run.get("tool_calls") or 0) + 1
        if agent_id and agent_id in agents:
            agents[agent_id]["updated"] = now
        else:
            if session.get("phase") == "waiting":
                session["phase"] = "working"
                session["waiting_reason"] = None
                _set_run_outcome(session, "running")
            if name == "PostToolUseFailure":
                session["activity"] = describe_tool(tool, inp, cwd) + " (failed)"
        if tool == "TodoWrite":
            _apply_todos(session, inp.get("todos"), now)
        elif tool in ("TaskCreate", "TaskUpdate"):
            _apply_task_tool(session, tool, inp, event.get("tool_response"), now)
    elif name == "PermissionRequest":
        session["phase"] = "waiting"
        session["waiting_reason"] = "needs permission: " + describe_tool(tool, inp, cwd)
        _set_run_outcome(session, "waiting")
    elif name == "Notification":
        kind = str(event.get("notification_type") or "")
        message = short(event.get("message"), 100)
        if kind == "idle_prompt":
            session["phase"] = "idle"
        elif kind in ("permission_prompt", "elicitation_dialog") or "permission" in message.lower():
            session["phase"] = "waiting"
            session["waiting_reason"] = message or "needs input"
            _set_run_outcome(session, "waiting")
    elif name == "Stop":
        _close_run(session, now, "success")
        session["phase"] = "idle"
        session["activity"] = None
        session["waiting_reason"] = None
    elif name == "StopFailure":
        _close_run(session, now, "failed")
        session["phase"] = "waiting"
        session["waiting_reason"] = "turn failed: " + short(event.get("error") or event.get("message") or "error", 80)
    elif name == "SubagentStart" and agent_id:
        agent_type = event.get("agent_type")
        prior = agents.get(agent_id) or {}  # set when its Stop overtook the Start
        match = None if prior else _take_pending(session, agent_type)
        if prior:
            match = {"description": prior.get("title"), "parent": prior.get("parent"), "model": prior.get("model")}
        done = prior.get("state") == "done"
        agents[agent_id] = {
            "title": (match or {}).get("description") or agent_type or "subagent",
            "type": agent_type,
            "parent": (match or {}).get("parent"),
            "model": event.get("model") or (match or {}).get("model"),
            "state": "running",
            "started": now,
            "updated": now,
            "ended": None,
            "activity": None,
        }
        if done:
            agents[agent_id].update(state="done", ended=now)
    elif name == "SubagentStop" and agent_id:
        if agent_id not in agents:
            if not event.get("agent_type"):
                # A Stop without Start, type or transcript: Claude Code's internal helper
                # agents, not an Agent tool call. Listing them only adds "subagent" noise.
                return session
            match = _take_pending(session, event.get("agent_type"))
            agents[agent_id] = {"title": (match or {}).get("description") or event.get("agent_type"),
                                "type": event.get("agent_type"), "parent": (match or {}).get("parent"),
                                "model": (match or {}).get("model"), "started": now}
        agent = agents[agent_id]
        agent["state"] = "done"
        agent["ended"] = now
        agent["updated"] = now
        agent["activity"] = None
        if event.get("agent_transcript_path"):
            agent["transcript_path"] = event["agent_transcript_path"]
        if event.get("model"):
            agent["model"] = event["model"]
    elif name == "SessionEnd":
        _close_run(session, now, "failed")
        session["phase"] = "ended"
        session["ended"] = now
        session["end_reason"] = event.get("reason")
        session["activity"] = None
        for agent in agents.values():
            if agent.get("state") == "running":
                agent["state"] = "done"
                agent["ended"] = now
    return session
