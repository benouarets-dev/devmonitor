"""Configuration: defaults, ~/.config/devmonitor/config.toml, environment."""

from __future__ import annotations

import os
from pathlib import Path


def _xdg(var: str, fallback: str) -> Path:
    value = os.environ.get(var)
    return Path(value) if value else Path.home() / fallback


CONFIG_FILE = _xdg("XDG_CONFIG_HOME", ".config") / "devmonitor" / "config.toml"


# Private and loopback networks: the receiver's default client allow list.
DEFAULT_ALLOW = ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8",
                 "100.64.0.0/10", "::1/128", "fc00::/7", "fe80::/10")


class Config:
    """Settings; a plain class (no dataclasses import) to keep the hook's startup small."""

    def __init__(
        self,
        tasks_dir: Path,
        state_dir: Path,
        interval: float = 2.0,
        quiet_after: float = 10 * 60,
        stale_after: float = 6 * 3600,
        keep_ended: float = 15 * 60,
        keep_agents: float = 60 * 60,
        prefix: str = "claude-",
        claude_sessions_dir: Path | None = None,
        registry_sessions: bool = True,
        project_roots: list | None = None,
        sync_interval: float = 30.0,
        host: str | None = None,
        push_url: str | None = None,
        token_file: Path | None = None,
        receive_port: int = 0,
        receive_bind: str = "0.0.0.0",
        receive_allow: list | None = None,
        remote_stale_after: float = 180.0,
        process_agents: bool = True,
        agent_adapters: list | None = None,
        python: str = "python3",
    ):
        # Folder the dashboard reads (opngw-dashboard/data/tasks.d).
        self.tasks_dir = tasks_dir
        # Folder for per-session state, locks, usage offsets, engine heartbeat, hook log.
        self.state_dir = state_dir
        # Engine tick in seconds.
        self.interval = interval
        # A working session without any event for this long gets a "quiet" note.
        self.quiet_after = quiet_after
        # Sessions without any event for this long are removed from the dashboard.
        self.stale_after = stale_after
        # Ended sessions stay visible (as done) for this long.
        self.keep_ended = keep_ended
        # Finished subagents stay listed for this long.
        self.keep_agents = keep_agents
        # File name prefix of generated task files; only these are ever deleted.
        self.prefix = prefix
        # Claude Code's live session registry (names, status).
        self.claude_sessions_dir = claude_sessions_dir or Path.home() / ".claude" / "sessions"
        # Show live sessions from the registry that have no hook state yet.
        self.registry_sessions = registry_sessions
        # Roots whose git repos (and all their worktrees) get per-project hooks kept in
        # place by the engine. Empty list: no auto sync.
        self.project_roots = [Path.home() / "Projects"] if project_roots is None else project_roots
        # Seconds between hook syncs.
        self.sync_interval = sync_interval
        # This machine's name in every task file ("host") and in pushed snapshots.
        self.host = host or default_host()
        # Remote machines: the dashboard machine's receiver, e.g. http://192.168.1.24:8791.
        self.push_url = push_url
        # Shared secret for push and receive (0600 file, never in a repo).
        self.token_file = token_file or CONFIG_FILE.parent / "token"
        # Dashboard machine: port of the receiver for remote snapshots (0 = off).
        self.receive_port = receive_port
        self.receive_bind = receive_bind
        # Client networks the receiver serves (default: private and loopback ranges).
        self.receive_allow = list(DEFAULT_ALLOW) if receive_allow is None else receive_allow
        # Files of a host that has not pushed for this long are removed.
        self.remote_stale_after = remote_stale_after
        # Show other coding agents (Codex, Pi, Hermes, …) found by process scan.
        self.process_agents = process_agents
        # Agents whose adapters the hook sync installs into every project (None: every
        # agent installed on this machine, see adapters.installed_agents).
        self.agent_adapters = agent_adapters
        # Interpreter for hooks, adapters and the wrapper (Python 3.11+; on macOS usually
        # Homebrew's, since /usr/bin/python3 is older). Set by install.sh.
        self.python = python

    @property
    def sessions_dir(self) -> Path:
        return self.state_dir / "sessions"


def default_host() -> str:
    from devmonitor.store import safe_name

    return safe_name(os.uname().nodename.split(".")[0]).replace("--", "-")[:64]


def load() -> Config:
    tasks_dir = Path.home() / "Projects" / "opngw-dashboard" / "data" / "tasks.d"
    state_dir = _xdg("XDG_STATE_HOME", ".local/state") / "devmonitor"
    cfg = Config(tasks_dir=tasks_dir, state_dir=state_dir)

    path = Path(os.environ.get("DEVMONITOR_CONFIG", CONFIG_FILE))
    data: dict = {}
    if path.is_file():
        import tomllib  # only loaded when a config file exists (keeps hooks fast)

        data = tomllib.loads(path.read_text())
        if "tasks_dir" in data:
            cfg.tasks_dir = Path(data["tasks_dir"]).expanduser()
        if "state_dir" in data:
            cfg.state_dir = Path(data["state_dir"]).expanduser()
        if "interval" in data:
            cfg.interval = float(data["interval"])
        if "quiet_after_min" in data:
            cfg.quiet_after = float(data["quiet_after_min"]) * 60
        if "stale_after_h" in data:
            cfg.stale_after = float(data["stale_after_h"]) * 3600
        if "keep_ended_min" in data:
            cfg.keep_ended = float(data["keep_ended_min"]) * 60
        if "keep_agents_min" in data:
            cfg.keep_agents = float(data["keep_agents_min"]) * 60
        if "claude_sessions_dir" in data:
            cfg.claude_sessions_dir = Path(data["claude_sessions_dir"]).expanduser()
        if "registry_sessions" in data:
            cfg.registry_sessions = bool(data["registry_sessions"])
        if "project_roots" in data:
            cfg.project_roots = [Path(p).expanduser() for p in data["project_roots"]]
        if "sync_interval" in data:
            cfg.sync_interval = float(data["sync_interval"])
        if "prefix" in data:
            cfg.prefix = str(data["prefix"])
        if "host" in data:
            from devmonitor.store import safe_name

            cfg.host = safe_name(str(data["host"])).replace("--", "-")[:64]
        if "push_url" in data:
            cfg.push_url = str(data["push_url"]) or None
        if "token_file" in data:
            cfg.token_file = Path(data["token_file"]).expanduser()
        if "receive_port" in data:
            cfg.receive_port = int(data["receive_port"])
        if "receive_bind" in data:
            cfg.receive_bind = str(data["receive_bind"])
        if "receive_allow" in data:
            cfg.receive_allow = [str(n) for n in data["receive_allow"]]
        if "python" in data:
            cfg.python = str(data["python"]) or "python3"
        if "agent_adapters" in data:
            cfg.agent_adapters = [str(a) for a in data["agent_adapters"]]
        if "process_agents" in data:
            cfg.process_agents = bool(data["process_agents"])
        if "remote_stale_after_min" in data:
            cfg.remote_stale_after = float(data["remote_stale_after_min"]) * 60

    if v := os.environ.get("DEVMONITOR_STATE_DIR"):
        cfg.state_dir = Path(v).expanduser()
    if cfg.push_url and "tasks_dir" not in data:
        # No dashboard here: render into the state dir and push from there.
        cfg.tasks_dir = cfg.state_dir / "tasks.d"
    if v := os.environ.get("DEVMONITOR_TASKS_DIR"):
        cfg.tasks_dir = Path(v).expanduser()
    if v := os.environ.get("DEVMONITOR_CLAUDE_SESSIONS"):
        cfg.claude_sessions_dir = Path(v).expanduser()
    return cfg
