"""`devmonitor update` (and update.sh): pull the checkout, then apply the new code everywhere.

Stage 1 (old code): refuse a dirty checkout or a branch other than the default one,
fetch, fast-forward. Stage 2 runs in a new process with the new code
(`devmonitor update --post <old>`): show the changes, re-sync the per-project hooks
and agent adapters, rewrite and restart the engine service (systemd or launchd; the
macOS engine app is only rebuilt when its launcher changed, so the Local Network
permission survives), and confirm the engine is up again.
"""

from __future__ import annotations

import subprocess
import time
from pathlib import Path

from devmonitor import store

REPO = Path(__file__).resolve().parent.parent


def _git(*args: str, check: bool = True) -> str:
    return subprocess.run(["git", "-C", str(REPO), *args], capture_output=True, text=True,
                          check=check).stdout.strip()


def pull(check_only: bool = False, force: bool = False) -> int:
    if not (REPO / ".git").exists():
        print(f"{REPO} is not a git checkout; reinstall with install.sh")
        return 1
    if _git("status", "--porcelain", "--untracked-files=no"):
        print(f"{REPO} has local changes; commit or stash them, then update again")
        return 1
    branch = _git("rev-parse", "--abbrev-ref", "HEAD")
    upstream = _git("rev-parse", "--abbrev-ref", "@{u}", check=False)
    if not upstream or branch != upstream.split("/", 1)[-1]:
        print(f"{REPO} is on {branch!r} without a matching upstream; update the default branch only")
        return 1
    old = _git("rev-parse", "HEAD")
    subprocess.run(["git", "-C", str(REPO), "fetch", "-q"], check=True)
    behind = int(_git("rev-list", "--count", "HEAD..@{u}") or 0)
    if check_only:
        print(f"{behind} new commit(s) on {upstream}" if behind else "up to date")
        return 0
    if not behind and not force:
        print(f"devmonitor is up to date ({old[:7]})")
        return 0
    if behind:
        subprocess.run(["git", "-C", str(REPO), "pull", "-q", "--ff-only"], check=True)
    # Stage 2 with the new code.
    return subprocess.run([str(REPO / "bin" / "devmonitor"), "update", "--post", old]).returncode


def post(cfg, old: str) -> int:
    from devmonitor import install

    new = _git("rev-parse", "HEAD")
    print(f"devmonitor {old[:7]} -> {new[:7]}")
    log = _git("log", "--oneline", f"{old}..{new}", check=False)
    if log:
        print("\n".join("  " + line for line in log.splitlines()))
    if cfg.project_roots:
        from devmonitor.adapters import installed_agents

        agents = cfg.agent_adapters if cfg.agent_adapters is not None else installed_agents()
        done = install.sync_hooks(cfg.project_roots, agent_adapters=agents)
        print(f"hooks: {len(done)} project folder(s) updated" if done else "hooks: current")
    else:
        print("hooks: no project_roots, sync skipped")
    if not install.service_path().exists():
        print("service: not installed; restart a manually started `devmonitor run` yourself")
        return 0
    before = _started(cfg)
    if install.is_macos():
        print(install.install_service(enable=True))
    else:
        install.install_service(enable=False)
        subprocess.run(["systemctl", "--user", "daemon-reload"], check=False)
        subprocess.run(["systemctl", "--user", "restart", "devmonitor.service"], check=False)
    for _ in range(20):
        time.sleep(1)
        started = _started(cfg)
        if started and started != before:
            print(f"engine restarted with {new[:7]}")
            return 0
    print(f"engine did not come back: {install.restart_hint()} and check the log")
    return 1


def _started(cfg) -> str | None:
    from devmonitor.engine import heartbeat_path

    beat = store.read_json(heartbeat_path(cfg))
    return beat.get("started") if isinstance(beat, dict) else None
