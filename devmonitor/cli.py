"""devmonitor: streams Claude Code activity into the opngw dashboard (data/tasks.d).

Per-project hooks feed `devmonitor hook`; the engine (`devmonitor run`, usually the
systemd user service) adds timing, token usage, cleanup and the hook sync for new
repos and worktrees. Docs: README.md and skills/devmonitor/SKILL.md.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import traceback
from datetime import datetime, timezone
from pathlib import Path

from devmonitor import config as config_mod
from devmonitor import store
from devmonitor.render import age_seconds, now_iso, output_path, render_session

TASK_STATES = ("running", "blocked", "queued", "done")


def _log_error(cfg, exc: BaseException) -> None:
    """Hooks must never disturb Claude Code: errors go to a small log file."""
    try:
        log = cfg.state_dir / "hook.log"
        log.parent.mkdir(parents=True, exist_ok=True)
        if log.exists() and log.stat().st_size > 256 * 1024:
            log.write_text("")
        with open(log, "a") as fh:
            fh.write(f"{now_iso()} {exc!r}\n{traceback.format_exc()}\n")
    except OSError:
        pass


def cmd_hook(cfg, args) -> int:
    from devmonitor.events import apply_event

    try:
        raw = sys.stdin.read()
        event = json.loads(raw) if raw.strip() else {}
        session_id = event.get("session_id")
        if not session_id:
            return 0
        from devmonitor import registry

        event.setdefault("session_name", registry.name_of(cfg.claude_sessions_dir, session_id))
        now = now_iso()
        with store.edit_session(cfg, session_id) as session:
            apply_event(session, event, now)
            snapshot = dict(session)
        store.write_json(output_path(cfg, snapshot), render_session(cfg, snapshot), only_if_changed=True)
    except Exception as exc:  # noqa: BLE001 - a hook must always exit 0
        _log_error(cfg, exc)
    return 0


def cmd_run(cfg, args) -> int:
    from devmonitor.engine import run

    if args.interval:
        cfg.interval = args.interval
    return run(cfg, once=args.once)


def cmd_status(cfg, args) -> int:
    from devmonitor.engine import heartbeat_path

    now = datetime.now(timezone.utc).astimezone()
    beat = store.read_json(heartbeat_path(cfg))
    alive = False
    if isinstance(beat, dict):
        try:
            os.kill(int(beat["pid"]), 0)
            age = age_seconds(beat.get("last_tick"), now) or 0
            alive = age < max(10.0, 5 * float(beat.get("interval") or 2))
        except (OSError, KeyError, ValueError):
            alive = False
    sessions = store.list_sessions(cfg)
    from devmonitor import registry

    live = registry.load(cfg.claude_sessions_dir)
    hooked = {s["session_id"] for s in sessions}
    unhooked = [e for sid, e in live.items() if sid not in hooked]
    if args.json:
        print(json.dumps({"engine": beat if alive else None, "sessions": sessions,
                          "sessions_without_hooks": unhooked}, indent=2))
        return 0
    print(f"tasks dir : {cfg.tasks_dir}{'' if cfg.tasks_dir.is_dir() else '  (missing!)'}")
    print(f"state dir : {cfg.state_dir}")
    print(f"engine    : {'running, pid ' + str(beat['pid']) + ', last tick ' + beat['last_tick'] if alive else 'not running'}")
    print(f"sessions  : {len(sessions)} with hooks, {len(unhooked)} live without hooks")
    for s in sessions:
        quiet = age_seconds(s.get("last_event"), now) or 0
        agents = sum(1 for a in (s.get("agents") or {}).values() if a.get("state") == "running")
        print(
            f"  {str(s['session_id'])[:8]}  {s.get('name') or s.get('project') or '?':<20} {s.get('phase', '?'):<8}"
            f" {int(quiet // 60):>4} min ago  agents:{agents}  {s.get('activity') or s.get('waiting_reason') or ''}"
        )
    for e in unhooked:
        print(f"  {str(e['sessionId'])[:8]}  {e.get('name') or '?':<20} {e.get('status') or '?':<8}"
              f"  no hooks · started in {e.get('cwd')}")
    log = cfg.state_dir / "hook.log"
    if log.exists() and log.stat().st_size:
        print(f"hook errors logged in {log}")
    return 0


def cmd_task(cfg, args) -> int:
    """Manual task reports, same shape as the dashboard's `pnpm task`."""
    path = cfg.tasks_dir / f"{store.safe_name(args.owner)}.json"
    with store.locked(cfg.state_dir / "manual.lock"):
        data = store.read_json(path)
        if not isinstance(data, dict):
            data = {"owner": args.owner, "tasks": []}
        tasks = [t for t in data.get("tasks", []) if isinstance(t, dict)]
        if args.clear:
            tasks = []
        elif args.remove:
            tasks = [t for t in tasks if t.get("title") != args.title]
        else:
            if not args.title or not args.state:
                raise SystemExit("usage: devmonitor task <owner> <title> <state> [note]")
            existing = next((t for t in tasks if t.get("title") == args.title), None)
            task = existing or {"title": args.title}
            if existing is None:
                tasks.append(task)
            if args.state == "running" and task.get("state") != "running":
                task["started"] = now_iso()
            task["state"] = args.state
            if args.note is not None:
                task["note"] = args.note
            if args.estimate is not None:
                task["estimate_min"] = args.estimate
        data["owner"] = args.owner
        data["updated"] = now_iso()
        data["tasks"] = tasks
        store.write_json(path, data)
    print(f"{path}: {len(tasks)} task(s)")
    return 0


def _settings_targets(args) -> list[tuple[Path, Path | None]]:
    """(settings file, project dir or None) for --settings / --project / --all-projects."""
    from devmonitor import install

    if args.settings:
        return [(Path(args.settings).expanduser(), None)]
    projects = [Path(p).expanduser().resolve() for p in args.project or []]
    if args.all_projects:
        projects += install.project_dirs([Path(args.all_projects).expanduser()])
    if args.global_:
        return [(install.default_settings(), None)]
    if not projects:
        raise SystemExit(
            "name the projects: --project <dir> (repeatable) or --all-projects [root];"
            " --global for ~/.claude/settings.json"
        )
    seen, out = set(), []
    for p in projects:
        if p not in seen:
            seen.add(p)
            out.append((install.project_settings(p), p))
    return out


def cmd_sync(cfg, args) -> int:
    from devmonitor import install

    done = install.sync_hooks(cfg.project_roots)
    print("\n".join(f"hooks installed: {d}" for d in done) or "all project folders have current hooks")
    return 0


def cmd_install(cfg, args) -> int:
    from devmonitor import install

    what = args.what
    if what in ("hooks", "all"):
        for settings, project in _settings_targets(args):
            print(install.install_hooks(settings, install.hook_command(), dry_run=args.dry_run))
            if project and not args.dry_run and (note := install.ensure_ignored(project)):
                print("  " + note)
    if what in ("skill", "all") and not args.dry_run:
        print(install.install_skill())
    if what in ("service", "all") and not args.dry_run:
        print(install.install_service(enable=args.enable))
    return 0


def cmd_uninstall(cfg, args) -> int:
    from devmonitor import install

    what = args.what
    if what in ("hooks", "all"):
        for settings, _ in _settings_targets(args):
            if settings.exists():
                print(install.uninstall_hooks(settings, dry_run=args.dry_run))
    if what in ("skill", "all") and not args.dry_run:
        print(install.uninstall_skill())
    if what in ("service", "all") and not args.dry_run:
        print(install.uninstall_service())
    return 0


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(prog="devmonitor", description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="command", required=True)

    sub.add_parser("hook", help="handle one Claude Code hook event (JSON on stdin)")

    r = sub.add_parser("run", help="run the engine (keeps the dashboard task files current)")
    r.add_argument("--once", action="store_true", help="one pass, then exit")
    r.add_argument("--interval", type=float, help="seconds between passes (default 2)")

    s = sub.add_parser("status", help="show engine and session state")
    s.add_argument("--json", action="store_true")

    t = sub.add_parser("task", help="report a manual task: task <owner> <title> <state> [note]")
    t.add_argument("owner")
    t.add_argument("title", nargs="?")
    t.add_argument("state", nargs="?", choices=TASK_STATES)
    t.add_argument("note", nargs="?")
    t.add_argument("--estimate", type=int, help="estimate in minutes")
    t.add_argument("--remove", action="store_true", help="remove the task with this title")
    t.add_argument("--clear", action="store_true", help="remove all tasks of this owner")

    sub.add_parser("sync", help="install per-project hooks into new repos and worktrees under project_roots")

    for name, fn_help in (("install", "install into Claude Code"), ("uninstall", "remove from Claude Code")):
        i = sub.add_parser(name, help=fn_help)
        i.add_argument("what", choices=("hooks", "skill", "service", "all"))
        i.add_argument("--project", action="append", metavar="DIR",
                       help="hooks into DIR/.claude/settings.local.json (repeatable)")
        i.add_argument("--all-projects", nargs="?", const=str(Path.home() / "Projects"), metavar="ROOT",
                       help="every git repo directly under ROOT (default ~/Projects) and all its worktrees")
        i.add_argument("--global", dest="global_", action="store_true",
                       help="hooks into ~/.claude/settings.json (all sessions)")
        i.add_argument("--settings", help="explicit settings file to edit")
        i.add_argument("--dry-run", action="store_true", help="print the resulting hooks, change nothing")
        if name == "install":
            i.add_argument("--enable", action="store_true", help="service: enable and start it now")
    return p


COMMANDS = {
    "hook": cmd_hook,
    "run": cmd_run,
    "status": cmd_status,
    "task": cmd_task,
    "sync": cmd_sync,
    "install": cmd_install,
    "uninstall": cmd_uninstall,
}


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    cfg = config_mod.load()
    return COMMANDS[args.command](cfg, args)
