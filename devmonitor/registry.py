"""Claude Code's live session registry: ~/.claude/sessions/<pid>.json.

Each file holds pid, sessionId, cwd, name (the /rename name other sessions use
to address it), status (busy|idle|shell|…) and startedAt / updatedAt in ms.
The registry gives sessions their names and lets the engine show live sessions
that have no hooks installed.
"""

from __future__ import annotations

import json
import os
from pathlib import Path


def _alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    return True


def load(directory: Path) -> dict[str, dict]:
    """sessionId -> registry entry, live processes only."""
    out: dict[str, dict] = {}
    if not directory.is_dir():
        return out
    for path in directory.glob("*.json"):
        try:
            data = json.loads(path.read_text())
        except (OSError, json.JSONDecodeError):
            continue
        sid = data.get("sessionId") if isinstance(data, dict) else None
        pid = data.get("pid") if isinstance(data, dict) else None
        if not sid or not isinstance(pid, int) or not _alive(pid):
            continue
        # A pid can be reused: keep the most recently updated entry.
        if sid in out and (out[sid].get("updatedAt") or 0) > (data.get("updatedAt") or 0):
            continue
        out[sid] = data
    return out


def name_of(directory: Path, session_id: str) -> str | None:
    entry = load(directory).get(session_id)
    return entry.get("name") if entry else None
