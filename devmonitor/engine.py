"""The engine: keeps data/tasks.d in step with all known sessions.

Hooks already render their own session on every event. The engine adds what
needs a clock: "no event for N min" notes, expiring finished agents, removing
ended and stale sessions, and cleaning up task files whose session is gone.
"""

from __future__ import annotations

import os
import signal
import time
from datetime import datetime, timezone

from devmonitor import store
from devmonitor.config import Config
from devmonitor.render import GENERATOR, age_seconds, now_iso, output_name, render_session


def _expired(cfg: Config, session: dict, now: datetime) -> bool:
    if session.get("phase") == "ended":
        age = age_seconds(session.get("ended"), now)
        return age is not None and age > cfg.keep_ended
    age = age_seconds(session.get("last_event"), now)
    return age is not None and age > cfg.stale_after


def tick(cfg: Config, now: datetime | None = None) -> dict:
    """One pass. Returns counters for status output and tests."""
    now = now or datetime.now(timezone.utc).astimezone()
    stats = {"sessions": 0, "written": 0, "removed": 0}
    keep: set[str] = set()

    for session in store.list_sessions(cfg):
        name = output_name(cfg, session)
        if _expired(cfg, session, now):
            store.remove_session(cfg, session["session_id"])
            (cfg.tasks_dir / name).unlink(missing_ok=True)
            stats["removed"] += 1
            continue
        stats["sessions"] += 1
        keep.add(name)
        if store.write_json(cfg.tasks_dir / name, render_session(cfg, session, now), only_if_changed=True):
            stats["written"] += 1

    # Orphans: our own files (prefix + generator marker) without a session.
    if cfg.tasks_dir.is_dir():
        for path in cfg.tasks_dir.glob(f"{cfg.prefix}*.json"):
            if path.name in keep:
                continue
            data = store.read_json(path)
            if isinstance(data, dict) and data.get("generator") == GENERATOR:
                path.unlink(missing_ok=True)
                stats["removed"] += 1
    return stats


def heartbeat_path(cfg: Config):
    return cfg.state_dir / "engine.json"


def run(cfg: Config, once: bool = False) -> int:
    stop = False

    def _stop(*_):
        nonlocal stop
        stop = True

    signal.signal(signal.SIGTERM, _stop)
    signal.signal(signal.SIGINT, _stop)
    started = now_iso()
    while True:
        stats = tick(cfg)
        store.write_json(
            heartbeat_path(cfg),
            {
                "pid": os.getpid(),
                "started": started,
                "last_tick": now_iso(),
                "interval": cfg.interval,
                "tasks_dir": str(cfg.tasks_dir),
                **stats,
            },
        )
        if once or stop:
            break
        deadline = time.monotonic() + cfg.interval
        while not stop and time.monotonic() < deadline:
            time.sleep(min(0.25, cfg.interval))
        if stop:
            break
    if not once:
        heartbeat_path(cfg).unlink(missing_ok=True)
    return 0
