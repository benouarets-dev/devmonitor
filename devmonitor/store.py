"""Locked, atomic JSON files for session state and task output."""

from __future__ import annotations

import fcntl
import json
import os
import re
import tempfile
from contextlib import contextmanager
from pathlib import Path
from typing import Any, Iterator

from devmonitor.config import Config

_SAFE = re.compile(r"[^A-Za-z0-9_.-]+")


def safe_name(value: str) -> str:
    return _SAFE.sub("-", value).strip("-.") or "unknown"


def read_json(path: Path) -> Any:
    try:
        return json.loads(path.read_text())
    except (FileNotFoundError, json.JSONDecodeError):
        return None


def write_json(path: Path, data: Any, *, only_if_changed: bool = False) -> bool:
    """Writes atomically (tmp + rename). Returns False when nothing changed."""
    text = json.dumps(data, indent=2, ensure_ascii=False) + "\n"
    if only_if_changed:
        try:
            if path.read_text() == text:
                return False
        except FileNotFoundError:
            pass
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(dir=path.parent, prefix=f".{path.name}.", suffix=".tmp")
    try:
        with os.fdopen(fd, "w") as fh:
            fh.write(text)
        os.chmod(tmp, 0o644)
        os.replace(tmp, path)
    except BaseException:
        Path(tmp).unlink(missing_ok=True)
        raise
    return True


@contextmanager
def locked(lock_path: Path) -> Iterator[None]:
    lock_path.parent.mkdir(parents=True, exist_ok=True)
    with open(lock_path, "a") as fh:
        fcntl.flock(fh, fcntl.LOCK_EX)
        try:
            yield
        finally:
            fcntl.flock(fh, fcntl.LOCK_UN)


def session_path(cfg: Config, session_id: str) -> Path:
    return cfg.sessions_dir / f"{safe_name(session_id)}.json"


@contextmanager
def edit_session(cfg: Config, session_id: str) -> Iterator[dict]:
    """Yields the session dict under an exclusive lock and saves it afterwards."""
    path = session_path(cfg, session_id)
    with locked(path.with_suffix(".lock")):
        session = read_json(path) or {"session_id": session_id}
        yield session
        write_json(path, session)


def remove_session(cfg: Config, session_id: str) -> None:
    path = session_path(cfg, session_id)
    with locked(path.with_suffix(".lock")):
        path.unlink(missing_ok=True)
    path.with_suffix(".lock").unlink(missing_ok=True)


def list_sessions(cfg: Config) -> list[dict]:
    if not cfg.sessions_dir.is_dir():
        return []
    out = []
    for p in sorted(cfg.sessions_dir.glob("*.json")):
        data = read_json(p)
        if isinstance(data, dict) and data.get("session_id"):
            out.append(data)
    return out
