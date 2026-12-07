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
from datetime import datetime, timezone
from pathlib import Path

from devmonitor import config as config_mod
from devmonitor import store
from devmonitor.render import age_seconds, now_iso, output_path, render_session

TASK_STATES = ("running", "blocked", "queued", "done")


def cmd_hook(cfg, args) -> int:
    """Same as bin/devmonitor-hook, for manual tests: `devmonitor hook < event.json`."""
    from devmonitor import hook

    try:
        hook.handle(sys.stdin.read(), cfg)
    except Exception as exc:  # noqa: BLE001 - a hook must always exit 0
        hook._log_error(cfg, exc)
    return 0


def cmd_event(cfg, args) -> int:
    """Neutral events from other agents' adapters: one JSON object or JSON lines on stdin.
    Like a hook it never fails the caller: errors go to hook.log, exit code 0."""
    from devmonitor import agents, hook

    raw = sys.stdin.read()
    lines = [raw] if raw.lstrip().startswith("{") and "\n{" not in raw.strip() else raw.splitlines()
    for line in lines:
        if not line.strip():
            continue
        try:
            agents.handle(cfg, json.loads(line))
        except Exception as exc:  # noqa: BLE001
            hook._log_error(cfg, exc)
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
            alive = age < 3 * max(float(beat.get("heartbeat_every") or 10), float(beat.get("interval") or 2))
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


def _agent_projects(args) -> list[Path]:
    from devmonitor import install

    projects = [Path(p).expanduser().resolve() for p in args.project or []]
    if args.all_projects:
        projects += install.project_dirs([Path(args.all_projects).expanduser()])
    if not projects:
        raise SystemExit("name the projects: --project <dir> (repeatable) or --all-projects [root]")
    return projects


def _agent_install(args, remove: bool) -> int:
    from devmonitor import adapters

    agents = list(adapters.ADAPTERS) if args.agent == "all" else [args.agent]
    if "hermes" in agents:
        agents.remove("hermes")
        if not remove:
            print("Hermes has only a global config; add this yourself:\n" + adapters.hermes_snippet())
        if args.agent == "hermes":
            return 0
    for project in _agent_projects(args):
        for agent in agents:
            note = adapters.uninstall(project, agent) if remove else adapters.install(project, agent, args.dry_run)
            if note:
                print(note)
    if not remove and "codex" in agents:
        print("Codex: trust the new hooks once with /hooks in each project.")
    if not remove and "pi" in agents:
        print("Pi: trust each project once so it loads .pi/extensions/.")
    return 0


def cmd_install(cfg, args) -> int:
    from devmonitor import install

    what = args.what
    if what == "agent":
        return _agent_install(args, remove=False)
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
    if what == "agent":
        return _agent_install(args, remove=True)
    if what in ("hooks", "all"):
        for settings, _ in _settings_targets(args):
            if settings.exists():
                print(install.uninstall_hooks(settings, dry_run=args.dry_run))
    if what in ("skill", "all") and not args.dry_run:
        print(install.uninstall_skill())
    if what in ("service", "all") and not args.dry_run:
        print(install.uninstall_service())
    return 0


def set_config_keys(path: Path, values: dict) -> None:
    """Sets top-level keys in config.toml, keeping every other line."""
    lines = path.read_text().splitlines() if path.exists() else []
    for key, value in values.items():
        line = f"{key} = {json.dumps(value)}"
        for i, old in enumerate(lines):
            if old.split("=", 1)[0].strip() == key:
                lines[i] = line
                break
        else:
            lines.append(line)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("\n".join(lines) + "\n")


INSTALL_URL = "https://raw.githubusercontent.com/benouarets-dev/devmonitor/main/install.sh"


def _lan_ip() -> str:
    """This machine's address on the network the default route uses (no packet is sent)."""
    import socket

    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
        try:
            s.connect(("10.255.255.255", 1))
            return s.getsockname()[0]
        except OSError:
            return socket.gethostname()


def cmd_remote(cfg, args) -> int:
    from devmonitor import remote

    conf = Path(os.environ.get("DEVMONITOR_CONFIG", config_mod.CONFIG_FILE))
    if args.action == "token":
        if args.new:
            remote.write_token(cfg.token_file, __import__("secrets").token_urlsafe(32))
        print(remote.ensure_token(cfg.token_file))
        return 0
    if args.action == "receive":
        remote.ensure_token(cfg.token_file)
        values: dict = {"receive_port": args.port}
        if args.bind:
            values["receive_bind"] = args.bind
        set_config_keys(conf, values)
        print(f"{conf}: receiver on {args.bind or cfg.receive_bind}:{args.port}")
        print("restart the engine: " + __import__("devmonitor.install", fromlist=["x"]).restart_hint())
        print("then `devmonitor remote invite` prints the install line for the other machines")
        return 0
    if args.action == "push":
        if not args.url or not args.url.startswith(("http://", "https://")):
            raise SystemExit("usage: devmonitor remote push http://<dashboard-machine>:<port>")
        token = sys.stdin.readline().strip() if not sys.stdin.isatty() else __import__("getpass").getpass("token: ").strip()
        if not token:
            raise SystemExit("no token given")
        remote.write_token(cfg.token_file, token)
        values = {"push_url": args.url}
        if args.host:
            values["host"] = args.host
        set_config_keys(conf, values)
        cfg = config_mod.load()
        p = remote.Pusher(cfg)
        ok = p.push(p.body())
        print(f"{conf}: pushing as {cfg.host} to {args.url}, rendering into {cfg.tasks_dir}")
        print("test push: " + ("ok" if ok else f"failed ({p.last_error})"))
        print("restart the engine so it pushes continuously (devmonitor install service --enable)")
        return 0 if ok else 1
    if args.action == "configure":
        values = {}
        if args.python:
            values["python"] = args.python
        if args.host:
            values["host"] = store.safe_name(args.host).replace("--", "-")[:64]
        if args.project_root:
            values["project_roots"] = [str(Path(p).expanduser()) for p in args.project_root]
        if args.agent_adapters:
            values["agent_adapters"] = [] if args.agent_adapters == "none" else args.agent_adapters.split(",")
        set_config_keys(conf, values)
        print(f"{conf}: " + ", ".join(f"{k} = {v}" for k, v in values.items()))
        return 0
    if args.action == "invite":
        token = remote.ensure_token(cfg.token_file)
        if not cfg.receive_port:
            raise SystemExit("this machine does not receive yet: devmonitor remote receive")
        ip = args.url or _lan_ip()
        print("# run on the other machine (the token is a secret: share it only with your own machines)")
        print(f"curl -fsSL {INSTALL_URL} | bash -s -- --hub {ip}:{cfg.receive_port} --token {token}")
        return 0
    if args.action == "off":
        set_config_keys(conf, {"push_url": "", "receive_port": 0})
        print(f"{conf}: push and receive switched off; restart the engine")
        return 0
    # status
    print(f"host     : {cfg.host}")
    print(f"push     : {cfg.push_url or 'off'}")
    print(f"receive  : {f'{cfg.receive_bind}:{cfg.receive_port}' if cfg.receive_port else 'off'}")
    print(f"token    : {cfg.token_file}{'' if remote.read_token(cfg.token_file) else '  (missing)'}")
    now = __import__("time").time()
    for h in remote.hosts(cfg):
        age = now - float(h.get("last_push") or 0)
        state = "live" if age < cfg.remote_stale_after else "stale"
        print(f"  {h['host']:<24} {state:<5} last push {int(age)} s ago  files:{h.get('files', 0)}  from {h.get('client') or '?'}")
    return 0


def cmd_update(cfg, args) -> int:
    from devmonitor import update

    if args.post:
        return update.post(cfg, args.post)
    return update.pull(check_only=args.check, force=args.force)


def cmd_msg(cfg, args) -> int:
    from devmonitor import mail

    try:
        if args.action == "send":
            if not args.to:
                raise SystemExit("usage: devmonitor msg send <name>[@host] <text>  (text or stdin)")
            text = " ".join(args.text) if args.text else sys.stdin.read()
            print(mail.send(cfg, args.to, text, sender=args.sender))
        elif args.action == "peers":
            peers = mail.remote_peers(cfg) if cfg.push_url and not cfg.receive_port else mail.peers(cfg)
            for p in peers:
                print(f"{p['address']:<40} {p.get('status') or '?':<8} {p.get('cwd') or ''}")
        else:  # inbox
            sid = args.session or (mail.own_session(cfg) or {}).get("sessionId")
            if not sid:
                raise SystemExit("not inside a Claude Code session: pass --session <id>")
            msgs = mail.read_inbox(cfg, sid, consume=not args.peek)
            print(mail.format_messages(msgs) if msgs else "no messages")
    except mail.MailError as exc:
        print(f"devmonitor msg: {exc}", file=sys.stderr)
        return 1
    return 0


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(prog="devmonitor", description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="command", required=True)

    sub.add_parser("hook", help="handle one Claude Code hook event (JSON on stdin)")
    sub.add_parser("event", help="handle neutral events from other agents' adapters (JSON on stdin)")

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

    rm = sub.add_parser("remote", help="sessions from other machines: token, receive, push, invite, configure, off, status")
    rm.add_argument("action", choices=("token", "receive", "push", "invite", "configure", "off", "status"))
    rm.add_argument("url", nargs="?", help="push: the receiver URL; invite: address to put in the line")
    rm.add_argument("--port", type=int, default=8791, help="receive: port (default 8791)")
    rm.add_argument("--bind", help="receive: address to bind (default 0.0.0.0, private clients only)")
    rm.add_argument("--host", help="push/configure: name for this machine (default: hostname)")
    rm.add_argument("--new", action="store_true", help="token: replace the token")
    rm.add_argument("--python", help="configure: interpreter for hooks and the wrapper")
    rm.add_argument("--project-root", action="append", help="configure: folder with git repos (repeatable)")
    rm.add_argument("--agent-adapters", help="configure: comma list of agents, or none")

    ms = sub.add_parser("msg", help="messages between sessions on any machine: send, peers, inbox")
    ms.add_argument("action", choices=("send", "peers", "inbox"))
    ms.add_argument("to", nargs="?", help="send: <session name>@<host> (bare name: this machine)")
    ms.add_argument("text", nargs="*", help="send: the message (default: stdin)")
    ms.add_argument("--from", dest="sender", help="send: sender address (default: this session)")
    ms.add_argument("--session", help="inbox: session id (default: this session)")
    ms.add_argument("--peek", action="store_true", help="inbox: do not consume")

    up = sub.add_parser("update", help="pull the newest devmonitor and apply it (hooks, service, engine restart)")
    up.add_argument("--check", action="store_true", help="only report whether an update is available")
    up.add_argument("--force", action="store_true", help="re-apply even when already up to date")
    up.add_argument("--post", metavar="OLD", help=argparse.SUPPRESS)

    sub.add_parser("sync", help="install per-project hooks into new repos and worktrees under project_roots")

    for name, fn_help in (("install", "install into Claude Code"), ("uninstall", "remove from Claude Code")):
        i = sub.add_parser(name, help=fn_help)
        i.add_argument("what", choices=("hooks", "skill", "service", "agent", "all"))
        i.add_argument("agent", nargs="?", default="all",
                       choices=("codex", "gemini", "droid", "kiro", "antigravity", "pi", "hermes", "all"),
                       help="agent: which coding agent's adapter (default all)")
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
    "event": cmd_event,
    "run": cmd_run,
    "status": cmd_status,
    "task": cmd_task,
    "sync": cmd_sync,
    "remote": cmd_remote,
    "msg": cmd_msg,
    "update": cmd_update,
    "install": cmd_install,
    "uninstall": cmd_uninstall,
}


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    cfg = config_mod.load()
    return COMMANDS[args.command](cfg, args)
