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
from pathlib import Path

from devmonitor import registry, store, usage
from devmonitor.config import Config
from devmonitor.render import (
    GENERATOR,
    age_seconds,
    now_iso,
    output_name,
    process_session,
    registry_session,
    render_process_session,
    render_registry_session,
    render_session,
)


def _expired(cfg: Config, session: dict, now: datetime) -> bool:
    if session.get("phase") == "ended":
        age = age_seconds(session.get("ended"), now)
        return age is not None and age > cfg.keep_ended
    age = age_seconds(session.get("last_event"), now)
    return age is not None and age > cfg.stale_after


def _agent_models(session: dict, state: dict) -> dict[str, str]:
    """Models for subagents that have none yet, from their transcripts."""
    out = {}
    for agent_id, agent in (session.get("agents") or {}).items():
        if agent.get("model"):
            continue
        model = usage.model_of(state, agent.get("transcript_path"))
        if model is None:
            model = next(
                (e.get("model") for f, e in state.get("files", {}).items()
                 if agent_id in Path(f).name and e.get("model")),
                None,
            )
        if model:
            out[agent_id] = model
    return out


_proc_cache: dict = {"at": 0.0, "procs": []}
PROC_EVERY = 10.0


def _process_agents(cfg: Config) -> list[dict]:
    """The process scan, at most every PROC_EVERY seconds."""
    if time.monotonic() - _proc_cache["at"] >= PROC_EVERY:
        from devmonitor import procs

        try:
            _proc_cache["procs"] = procs.scan()
        except OSError:
            _proc_cache["procs"] = []
        _proc_cache["at"] = time.monotonic()
    return _proc_cache["procs"]


def tick(cfg: Config, now: datetime | None = None) -> dict:
    """One pass. Returns counters for status output and tests."""
    now = now or datetime.now(timezone.utc).astimezone()
    stats = {"sessions": 0, "written": 0, "removed": 0}
    keep: set[str] = set()
    live = registry.load(cfg.claude_sessions_dir)
    known: set[str] = set()

    for session in store.list_sessions(cfg):
        known.add(session["session_id"])
        entry = live.get(session["session_id"])
        changes: dict = {}
        if entry:
            if not session.get("in_registry"):
                changes["in_registry"] = True
            if entry.get("name") and entry["name"] != session.get("name"):
                changes["name"] = entry["name"]
        close_run = False
        agent_models: dict[str, str] = {}
        if session.get("transcript_path") and (session.get("phase") != "ended" or not session.get("usage_final")):
            try:
                state = usage.update(cfg, session)
            except OSError:
                state = None
            if session.get("phase") == "ended":
                changes["usage_final"] = True
            agent_models = _agent_models(session, state or {})
        if (
            entry
            and entry.get("status") == "idle"
            and session.get("phase") == "working"
            and (age_seconds(session.get("last_event"), now) or 0) > REGISTRY_IDLE_GRACE
        ):
            # Claude Code says the session is idle, but its Stop never reached us (turns
            # started by a cross-session message or a task notification, or a lost async
            # event): close the turn instead of leaving it "running" on the dashboard.
            changes.update(phase="idle", activity=None)
            close_run = True
        if session.get("pid") and session.get("phase") != "ended" and not registry._alive(int(session["pid"])):
            # Adapter sessions report their pid: the agent exited without session_end.
            changes.update(phase="ended", ended=now.isoformat(timespec="seconds"),
                           end_reason="process exited", activity=None)
        if not entry and session.get("in_registry") and session.get("phase") != "ended":
            # The process is gone without a SessionEnd event (crash, kill).
            changes.update(phase="ended", ended=now.isoformat(timespec="seconds"),
                           end_reason="process exited", activity=None)
        from devmonitor.events import prune_agents

        prune = bool(prune_agents(dict(session, agents=dict(session.get("agents") or {})), now))
        if changes or agent_models or prune:
            with store.edit_session(cfg, session["session_id"]) as s:
                if close_run and s.get("phase") != "working":
                    changes = {}  # a hook got there first
                    close_run = False
                s.update(changes)
                if close_run:
                    from devmonitor.events import close_open_run

                    close_open_run(s, now.isoformat(timespec="seconds"), "success")
                if prune:
                    prune_agents(s, now)
                for agent_id, model in agent_models.items():
                    if agent_id in (s.get("agents") or {}):
                        s["agents"][agent_id]["model"] = model
                fresh = dict(s)
            session = fresh
        name = output_name(cfg, session)
        if _expired(cfg, session, now):
            store.remove_session(cfg, session["session_id"])
            usage.remove(cfg, session["session_id"])
            (cfg.tasks_dir / name).unlink(missing_ok=True)
            stats["removed"] += 1
            continue
        stats["sessions"] += 1
        keep.add(name)
        if store.write_json(cfg.tasks_dir / name, render_session(cfg, session, now), only_if_changed=True):
            stats["written"] += 1

    # Live sessions without hooks: one minimal task each, straight from the registry.
    if cfg.registry_sessions:
        for sid, entry in live.items():
            if sid in known:
                continue
            session = registry_session(entry)
            name = output_name(cfg, session)
            stats["sessions"] += 1
            keep.add(name)
            if store.write_json(cfg.tasks_dir / name, render_registry_session(session, cfg.host), only_if_changed=True):
                stats["written"] += 1

    # Other coding agents seen only as processes (no adapter reports them).
    if cfg.process_agents:
        reported = {int(s["pid"]) for s in store.list_sessions(cfg) if s.get("pid") and s.get("phase") != "ended"}
        adapter_dirs = {(s.get("agent"), s.get("cwd")) for s in store.list_sessions(cfg)
                        if s.get("agent") and s.get("phase") != "ended"}
        for proc in _process_agents(cfg):
            if proc["pid"] in reported or (proc["agent"], proc.get("cwd")) in adapter_dirs:
                continue
            session = process_session(proc, now)
            name = output_name(cfg, session)
            stats["sessions"] += 1
            keep.add(name)
            old = store.read_json(cfg.tasks_dir / name)
            if isinstance(old, dict) and old.get("updated"):
                session["last_event"] = old["updated"]  # first seen, not every tick
            if store.write_json(cfg.tasks_dir / name, render_process_session(session, cfg.host),
                                only_if_changed=True):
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


HEARTBEAT_EVERY = 10.0
# Other machines fetch messages for their sessions from the dashboard machine this often.
FETCH_EVERY = 2.0


# Seconds a session must have been quiet before the registry's "idle" closes its turn.
REGISTRY_IDLE_GRACE = 20.0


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
    next_sync = 0.0
    sync_sig: tuple | None = None
    synced: list[str] = []
    next_beat = 0.0
    last_stats: dict | None = None
    from devmonitor import remote

    receiver = None
    if cfg.receive_port:
        try:
            receiver = remote.start_receiver(cfg)
            print(f"receiving remote sessions on {cfg.receive_bind}:{cfg.receive_port}", flush=True)
        except Exception as exc:  # noqa: BLE001 - the local dashboard keeps working without it
            print(f"receiver not started: {exc}", flush=True)
    pusher = remote.Pusher(cfg) if cfg.push_url else None
    next_fetch = next_pending = 0.0
    while True:
        if cfg.project_roots and time.monotonic() >= next_sync:
            next_sync = time.monotonic() + cfg.sync_interval
            try:
                from devmonitor.install import sync_hooks, sync_signature

                sig = sync_signature(cfg.project_roots)
                if sig != sync_sig:  # git only runs when repos, worktrees or settings changed
                    from devmonitor.adapters import installed_agents

                    agents = cfg.agent_adapters if cfg.agent_adapters is not None else installed_agents()
                    new = sync_hooks(cfg.project_roots, agent_adapters=agents)
                    if new:
                        print(f"hooks installed in: {', '.join(new)}", flush=True)
                        synced = (synced + new)[-20:]
                    sync_sig = sync_signature(cfg.project_roots)
            except Exception as exc:  # noqa: BLE001 - never stop the engine for a sync problem
                print(f"hook sync failed: {exc!r}", flush=True)
        stats = tick(cfg)
        if receiver is not None or cfg.receive_port:
            stats["removed"] += remote.cleanup(cfg)
            stats["remote_hosts"] = len(remote.hosts(cfg))
        if pusher is not None:
            before = pusher.last_error
            result = pusher.maybe_push()
            if result is False and pusher.last_error != before:
                print(f"push to {cfg.push_url} failed: {pusher.last_error}", flush=True)
            elif result and before:
                print(f"push to {cfg.push_url} works again", flush=True)
            stats["push_error"] = pusher.last_error
            if not pusher.last_error and time.monotonic() >= next_fetch:
                next_fetch = time.monotonic() + FETCH_EVERY
                try:
                    from devmonitor import mail

                    mail.fetch(cfg)
                except Exception as exc:  # noqa: BLE001 - messages must not stop the engine
                    print(f"message fetch failed: {exc}", flush=True)
        if time.monotonic() >= next_pending:
            next_pending = time.monotonic() + 10
            from devmonitor import mail

            mail.retry_pending(cfg)
        # Heartbeat: every 10 s, or at once when the counters change (fewer disk writes).
        if once or stats != last_stats or time.monotonic() >= next_beat:
            next_beat = time.monotonic() + HEARTBEAT_EVERY
            last_stats = stats
            beat = {
                "pid": os.getpid(),
                "started": started,
                "last_tick": now_iso(),
                "interval": cfg.interval,
                "heartbeat_every": HEARTBEAT_EVERY,
                "tasks_dir": str(cfg.tasks_dir),
                "project_roots": [str(r) for r in cfg.project_roots],
                "recently_synced": synced,
                "host": cfg.host,
                "push_url": cfg.push_url,
                "receive": f"{cfg.receive_bind}:{cfg.receive_port}" if receiver is not None else None,
                **stats,
            }
            store.write_json(heartbeat_path(cfg), beat)
        if once or stop:
            break
        deadline = time.monotonic() + cfg.interval
        while not stop and time.monotonic() < deadline:
            time.sleep(min(0.25, cfg.interval))
        if stop:
            break
    if receiver is not None:
        receiver.shutdown()
        receiver.server_close()
    if not once:
        heartbeat_path(cfg).unlink(missing_ok=True)
    return 0
