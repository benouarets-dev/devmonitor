"""Locked, atomic JSON files for session state and task output."""

from __future__ import annotations

import fcntl
import json
import os
import time
from contextlib import contextmanager
from pathlib import Path
from typing import Any, Iterator

from devmonitor.config import Config

_SAFE_CHARS = frozenset("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.-")


def safe_name(value: str) -> str:
    """Runs of unsafe characters become one "-" (no `re`: keeps the hook's startup small)."""
    out: list[str] = []
    for ch in str(value):
        if ch in _SAFE_CHARS:
            out.append(ch)
        elif not out or out[-1] != "-":
            out.append("-")
    return "".join(out).strip("-.") or "unknown"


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
    tmp = path.parent / f".{path.name}.{os.getpid()}.{time.monotonic_ns()}.tmp"
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o644)
    try:
        with os.fdopen(fd, "w") as fh:
            fh.write(text)
        os.replace(tmp, path)
    except BaseException:
        tmp.unlink(missing_ok=True)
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
