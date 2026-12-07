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
import re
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


# Blocks that are context for the model, not what the user asked: dropped with their content.
_DROP_BLOCKS = re.compile(
    r"<(system-reminder|local-command-stdout|local-command-stderr|command-message)\b[^>]*>.*?</\1>",
    re.S,
)
_TAG = re.compile(r"</?[A-Za-z][\w:-]*(?:\s[^<>]*)?/?>")
_CROSS = re.compile(r"<cross-session-message\b([^>]*)>(.*?)(?:</cross-session-message>|$)", re.S)
_ATTR = re.compile(r'([\w-]+)="([^"]*)"')
_CMD_NAME = re.compile(r"<command-name>(.*?)</command-name>", re.S)
_CMD_ARGS = re.compile(r"<command-args>(.*?)</command-args>", re.S)


def prompt_title(prompt: Any, limit: int = 120) -> str:
    """A clean one-line title from a UserPromptSubmit prompt.

    Slash commands become "/cmd args", cross-session messages
    "Message from <name>: <first line>", wrapper tags are stripped and
    system reminders dropped.
    """
    text = str(prompt or "")
    cmd = _CMD_NAME.search(text)
    if cmd:
        name = cmd.group(1).strip()
        if not name.startswith("/"):
            name = "/" + name
        args = _CMD_ARGS.search(text)
        return short(f"{name} {first_line(args.group(1)) if args else ''}".strip(), limit)
    cross = _CROSS.search(text)
    if cross:
        attrs = dict(_ATTR.findall(cross.group(1)))
        sender = attrs.get("from-name") or attrs.get("from") or "another session"
        body = first_line(_TAG.sub("", _DROP_BLOCKS.sub("", cross.group(2))), limit)
        return short(f"Message from {sender}: {body}" if body else f"Message from {sender}", limit)
    return first_line(_TAG.sub("", _DROP_BLOCKS.sub("", text)), limit)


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


def describe_tool(tool: str, inp: Any, cwd: str | None = None) -> str:
    inp = inp if isinstance(inp, dict) else {}
    if tool == "Bash":
        return "Bash: " + short(inp.get("description") or first_line(inp.get("command")), 80)
    if tool in ("Edit", "Write", "Read", "NotebookEdit", "MultiEdit"):
        return f"{tool} {_rel(inp.get('file_path') or inp.get('notebook_path'), cwd)}"
    if tool in ("Grep", "Glob"):
        return f"{tool} {short(inp.get('pattern'), 60)}"
    if tool in ("Agent", "Task"):
        return "Agent: " + short(inp.get("description") or inp.get("subagent_type"), 80)
    if tool == "WebFetch":
        return "WebFetch " + short(inp.get("url"), 80)
    if tool == "WebSearch":
        return "WebSearch " + short(inp.get("query"), 80)
    if tool.startswith("mcp__"):
        parts = tool.split("__")
        return f"{parts[1]}: {parts[-1]}" if len(parts) >= 3 else tool
    return tool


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
            m = re.search(r"#(\d+)", value) or re.search(r"\b(\d+)\b", value)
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


def apply_event(session: dict, event: dict, now: str) -> dict:
    """Mutates and returns `session` for one hook payload."""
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
    elif name == "PreToolUse":
        description = describe_tool(tool, inp, cwd)
        if agent_id and agent_id in agents:
            agents[agent_id]["activity"] = description
            agents[agent_id]["updated"] = now
        else:
            session["phase"] = "working"
            session["waiting_reason"] = None
            session["activity"] = description
        if tool in ("Agent", "Task") and (inp.get("description") or inp.get("subagent_type")):
            session.setdefault("pending_agents", []).append(
                {"description": short(inp.get("description"), 100), "type": inp.get("subagent_type"),
                 "parent": agent_id if agent_id in agents else None}
            )
            session["pending_agents"] = session["pending_agents"][-20:]
    elif name in ("PostToolUse", "PostToolUseFailure"):
        session["tools"] = int(session.get("tools") or 0) + 1
        if agent_id and agent_id in agents:
            agents[agent_id]["updated"] = now
        else:
            if session.get("phase") == "waiting":
                session["phase"] = "working"
                session["waiting_reason"] = None
            if name == "PostToolUseFailure":
                session["activity"] = describe_tool(tool, inp, cwd) + " (failed)"
        if tool == "TodoWrite":
            _apply_todos(session, inp.get("todos"), now)
        elif tool in ("TaskCreate", "TaskUpdate"):
            _apply_task_tool(session, tool, inp, event.get("tool_response"), now)
    elif name == "PermissionRequest":
        session["phase"] = "waiting"
        session["waiting_reason"] = "needs permission: " + describe_tool(tool, inp, cwd)
    elif name == "Notification":
        kind = str(event.get("notification_type") or "")
        message = short(event.get("message"), 100)
        if kind == "idle_prompt":
            session["phase"] = "idle"
        elif kind in ("permission_prompt", "elicitation_dialog") or "permission" in message.lower():
            session["phase"] = "waiting"
            session["waiting_reason"] = message or "needs input"
    elif name == "Stop":
        session["phase"] = "idle"
        session["activity"] = None
        session["waiting_reason"] = None
    elif name == "StopFailure":
        session["phase"] = "waiting"
        session["waiting_reason"] = "turn failed: " + short(event.get("error") or event.get("message") or "error", 80)
    elif name == "SubagentStart" and agent_id:
        agent_type = event.get("agent_type")
        pending = session.get("pending_agents", [])
        match = next((p for p in pending if p.get("type") == agent_type), None) or (pending[0] if pending else None)
        if match:
            pending.remove(match)
        agents[agent_id] = {
            "title": (match or {}).get("description") or agent_type or "subagent",
            "type": agent_type,
            "parent": (match or {}).get("parent"),
            "state": "running",
            "started": now,
            "updated": now,
            "ended": None,
            "activity": None,
        }
    elif name == "SubagentStop" and agent_id:
        agent = agents.setdefault(
            agent_id,
            {"title": event.get("agent_type") or "subagent", "type": event.get("agent_type"), "started": now},
        )
        agent["state"] = "done"
        agent["ended"] = now
        agent["updated"] = now
        agent["activity"] = None
    elif name == "SessionEnd":
        session["phase"] = "ended"
        session["ended"] = now
        session["end_reason"] = event.get("reason")
        session["activity"] = None
        for agent in agents.values():
            if agent.get("state") == "running":
                agent["state"] = "done"
                agent["ended"] = now
    return session
