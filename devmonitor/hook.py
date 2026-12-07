"""Fast entry point for Claude Code hooks (bin/devmonitor-hook).

Runs twice per tool call in every session, so it imports only what one event
needs: no argparse, no traceback (unless something fails), no registry scan
once the session name is known. It never prints and always exits 0.
"""

from __future__ import annotations

import time

# Taken before any other import: the hook's place in the event order (async hooks).
STARTED_MS = int(time.time() * 1000)

import json  # noqa: E402
import sys  # noqa: E402

NAME_RECHECK_MS = 60_000


def _log_error(cfg, exc: BaseException) -> None:
    try:
        import traceback

        from devmonitor.render import now_iso

        log = cfg.state_dir / "hook.log"
        log.parent.mkdir(parents=True, exist_ok=True)
        if log.exists() and log.stat().st_size > 256 * 1024:
            log.write_text("")
        with open(log, "a") as fh:
            fh.write(f"{now_iso()} {exc!r}\n{traceback.format_exc()}\n")
    except Exception:  # noqa: BLE001
        pass


def handle(raw: str, cfg, started_ms: int | None = None) -> None:
    from devmonitor import store
    from devmonitor.events import apply_event
    from devmonitor.render import now_iso, output_path, render_session

    event = json.loads(raw) if raw.strip() else {}
    session_id = event.get("session_id") if isinstance(event, dict) else None
    if not session_id:
        return
    now = now_iso()
    if started_ms is None:
        started_ms = int(time.time() * 1000)
    with store.edit_session(cfg, session_id) as session:
        if (
            not session.get("name")
            and not event.get("session_name")
            and started_ms - int(session.get("name_checked_ms") or 0) > NAME_RECHECK_MS
        ):
            # Only while the name is unknown, at most once a minute; the engine keeps
            # it current after /rename.
            from devmonitor import registry

            event["session_name"] = registry.name_of(cfg.claude_sessions_dir, session_id)
            session["name_checked_ms"] = started_ms
        apply_event(session, event, now, started_ms)
        snapshot = dict(session)
    store.write_json(output_path(cfg, snapshot), render_session(cfg, snapshot), only_if_changed=True)


def main() -> int:
    cfg = None
    try:
        from devmonitor import config

        cfg = config.load()
        handle(sys.stdin.read(), cfg, STARTED_MS)
    except Exception as exc:  # noqa: BLE001 - a hook must always exit 0
        if cfg is not None:
            _log_error(cfg, exc)
    return 0
