"""Sessions from other machines: push (remote side) and receive (dashboard side).

Remote machine: the engine renders into its own tasks dir (default
<state_dir>/tasks.d) and pushes a full snapshot of its devmonitor files to
`push_url` whenever they change, and at least every PUSH_EVERY seconds.

Dashboard machine: `receive_port` starts a small HTTP receiver inside the engine.
A snapshot replaces everything of that host:
  data/tasks.d/remote-<host>--<file name>.json
with "host" forced to the pushing host (the dashboard shows "owner @ host"). Files of a host that
stopped pushing are removed after `remote_stale_after` seconds.

Protocol ("Authorization: Bearer <token>" on everything but /v1/health):
  POST /v1/snapshot        {"host": "<host>", "files": {"claude-<project>-<id8>.json": {...}}}
  POST /v1/messages        one message (see mail.py), delivered or queued for its host
  GET  /v1/messages?host=H messages queued for host H
  POST /v1/messages/ack    {"host": H, "ids": [...]}
  GET  /v1/peers           addressable sessions on all hosts
  GET  /v1/health          "ok", no token

Security:
- the token lives in a 0600 file, never in a repo, and is compared in constant time;
- bodies are capped at MAX_BODY;
- only clients from `receive_allow` networks (default: private and loopback) are served;
- file names are checked and re-built; a payload can only write remote-<host>--* files
  of the host it names, and content is re-serialised from parsed JSON.
"""

from __future__ import annotations

import hashlib
import hmac
import json
import os
import secrets
import threading
import time
from pathlib import Path

from devmonitor import store
from devmonitor.config import Config
from devmonitor.render import GENERATOR

REMOTE_PREFIX = "remote-"
MAX_BODY = 4 * 1024 * 1024
MAX_FILES = 200
MAX_HOST = 64
PUSH_EVERY = 60.0
RETRY_AFTER = 10.0
BLOCKED_RETRY = 300.0


# ---------------------------------------------------------------- token

def read_token(path: Path) -> str | None:
    try:
        token = path.read_text().strip()
    except OSError:
        return None
    return token or None


def write_token(path: Path, token: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as fh:
        fh.write(token.strip() + "\n")
    os.chmod(path, 0o600)


def ensure_token(path: Path) -> str:
    token = read_token(path)
    if not token:
        token = secrets.token_urlsafe(32)
        write_token(path, token)
    return token


# ---------------------------------------------------------------- names

def valid_host(host: object) -> bool:
    return (isinstance(host, str) and 0 < len(host) <= MAX_HOST
            and store.safe_name(host) == host and "--" not in host)


def valid_file_name(cfg: Config, name: object) -> bool:
    return (isinstance(name, str) and len(name) <= 200 and name.startswith(cfg.prefix)
            and name.endswith(".json") and store.safe_name(name) == name)


def remote_name(host: str, name: str) -> str:
    return f"{REMOTE_PREFIX}{host}--{name}"


def host_of(file_name: str) -> str | None:
    if not file_name.startswith(REMOTE_PREFIX) or "--" not in file_name:
        return None
    return file_name[len(REMOTE_PREFIX):].split("--", 1)[0]


# ---------------------------------------------------------------- receive

def _host_state(cfg: Config, host: str) -> Path:
    return cfg.state_dir / "remote" / f"{host}.json"


def apply_snapshot(cfg: Config, payload: object, client: str = "") -> dict:
    """Validates one snapshot and replaces the host's files. Raises ValueError."""
    if not isinstance(payload, dict):
        raise ValueError("body must be an object")
    host, files = payload.get("host"), payload.get("files")
    if not valid_host(host):
        raise ValueError("invalid host")
    if not isinstance(files, dict) or len(files) > MAX_FILES:
        raise ValueError("files must be an object with at most %d entries" % MAX_FILES)
    out: dict[str, dict] = {}
    for name, data in files.items():
        if not valid_file_name(cfg, name):
            raise ValueError("invalid file name")
        if not isinstance(data, dict) or data.get("generator") != GENERATOR:
            raise ValueError("file is not a devmonitor task file")
        if not isinstance(data.get("tasks"), list):
            raise ValueError("file has no task list")
        data = dict(data)
        data["host"] = host  # forced: a payload can only speak for the host it names
        data["owner"] = str(data.get("owner") or "session")[:100]
        out[remote_name(host, name)] = data
    written = removed = 0
    with store.locked(cfg.state_dir / "remote" / f"{host}.lock"):
        for name, data in out.items():
            if store.write_json(cfg.tasks_dir / name, data, only_if_changed=True):
                written += 1
        for path in cfg.tasks_dir.glob(f"{REMOTE_PREFIX}{host}--*.json"):
            if path.name not in out and host_of(path.name) == host:
                path.unlink(missing_ok=True)
                removed += 1
        store.write_json(_host_state(cfg, host), {
            "host": host, "last_push": time.time(), "client": client, "files": len(out)})
    return {"ok": True, "written": written, "removed": removed}


def cleanup(cfg: Config, now: float | None = None) -> int:
    """Removes files of hosts that stopped pushing. Returns the number removed."""
    now = time.time() if now is None else now
    if not cfg.tasks_dir.is_dir():
        return 0
    removed = 0
    fresh: dict[str, bool] = {}
    for path in cfg.tasks_dir.glob(f"{REMOTE_PREFIX}*--*.json"):
        host = host_of(path.name)
        if not host:
            continue
        if host not in fresh:
            st = store.read_json(_host_state(cfg, host)) if valid_host(host) else None
            last = float(st.get("last_push") or 0) if isinstance(st, dict) else 0.0
            fresh[host] = now - last < cfg.remote_stale_after
        if fresh[host]:
            continue
        data = store.read_json(path)
        if isinstance(data, dict) and data.get("generator") == GENERATOR:
            path.unlink(missing_ok=True)
            removed += 1
    return removed


def hosts(cfg: Config) -> list[dict]:
    d = cfg.state_dir / "remote"
    out = []
    for p in sorted(d.glob("*.json")) if d.is_dir() else []:
        st = store.read_json(p)
        if isinstance(st, dict) and st.get("host"):
            out.append(st)
    return out


def _allowed(cfg: Config, client: str) -> bool:
    import ipaddress

    try:
        addr = ipaddress.ip_address(client.split("%", 1)[0])
    except ValueError:
        return False
    if getattr(addr, "ipv4_mapped", None):
        addr = addr.ipv4_mapped
    for net in cfg.receive_allow:
        try:
            if addr in ipaddress.ip_network(net, strict=False):
                return True
        except ValueError:
            continue
    return False


def make_server(cfg: Config, token: str):
    """A threading HTTP server for the receiver (not started)."""
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

    expected = token.encode()

    class Handler(BaseHTTPRequestHandler):
        server_version = "devmonitor"
        sys_version = ""

        def log_message(self, *_):  # quiet; errors are answered, not logged with content
            pass

        def _send(self, code: int, body: dict) -> None:
            raw = (json.dumps(body) + "\n").encode()
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def _client_ok(self) -> bool:
            if _allowed(cfg, self.client_address[0]):
                return True
            self._send(403, {"error": "client not allowed"})
            return False

        def _authorized(self) -> bool:
            auth = self.headers.get("Authorization", "")
            given = auth[7:].strip().encode() if auth.startswith("Bearer ") else b""
            if hmac.compare_digest(given, expected):
                return True
            self._send(401, {"error": "bad token"})
            return False

        def do_GET(self):  # noqa: N802
            if not self._client_ok():
                return
            from urllib.parse import parse_qs, urlsplit

            url = urlsplit(self.path)
            if url.path == "/v1/health":
                self._send(200, {"ok": True})
                return
            if url.path not in ("/v1/messages", "/v1/peers"):
                self._send(404, {"error": "not found"})
                return
            if not self._authorized():
                return
            from devmonitor import mail

            if url.path == "/v1/peers":
                self._send(200, {"peers": mail.peers(cfg)})
                return
            host = (parse_qs(url.query).get("host") or [""])[0]
            if not valid_host(host):
                self._send(400, {"error": "invalid host"})
                return
            self._send(200, {"messages": mail.queued_for_host(cfg, host)})

        def do_POST(self):  # noqa: N802
            if not self._client_ok():
                return
            if self.path not in ("/v1/snapshot", "/v1/messages", "/v1/messages/ack"):
                self._send(404, {"error": "not found"})
                return
            if not self._authorized():
                return
            try:
                length = int(self.headers.get("Content-Length") or -1)
            except ValueError:
                length = -1
            if length < 0 or length > MAX_BODY:
                self._send(413, {"error": "body missing or too large"})
                return
            from devmonitor import mail

            try:
                payload = json.loads(self.rfile.read(length))
                if self.path == "/v1/snapshot":
                    result = apply_snapshot(cfg, payload, self.client_address[0])
                elif self.path == "/v1/messages":
                    result = {"ok": True, "status": mail.route(cfg, mail.check_message(payload))}
                else:
                    host = payload.get("host") if isinstance(payload, dict) else None
                    if not valid_host(host) or not isinstance(payload.get("ids"), list):
                        raise ValueError("invalid ack")
                    result = {"ok": True, "acked": mail.ack_for_host(cfg, host, payload["ids"])}
            except mail.MailError as exc:
                self._send(404 if str(exc).startswith("no live session") else 400, {"error": str(exc)})
                return
            except ValueError as exc:
                self._send(400, {"error": str(exc)})
                return
            except OSError:
                self._send(500, {"error": "write failed"})
                return
            self._send(200, result)

    server = ThreadingHTTPServer((cfg.receive_bind, cfg.receive_port), Handler)
    server.daemon_threads = True
    return server


def start_receiver(cfg: Config):
    """Starts the receiver in a daemon thread; returns the server or None when off."""
    if not cfg.receive_port:
        return None
    token = read_token(cfg.token_file)
    if not token:
        raise RuntimeError(f"receiver needs a token: run `devmonitor remote token` ({cfg.token_file})")
    server = make_server(cfg, token)
    threading.Thread(target=server.serve_forever, name="devmonitor-receiver", daemon=True).start()
    return server


# ---------------------------------------------------------------- push

def snapshot(cfg: Config) -> dict[str, dict]:
    files: dict[str, dict] = {}
    if not cfg.tasks_dir.is_dir():
        return files
    for path in sorted(cfg.tasks_dir.glob(f"{cfg.prefix}*.json")):
        data = store.read_json(path)
        if isinstance(data, dict) and data.get("generator") == GENERATOR and valid_file_name(cfg, path.name):
            files[path.name] = data
    return files


class Pusher:
    """Pushes the local snapshot when it changes, at least every PUSH_EVERY seconds."""

    def __init__(self, cfg: Config):
        self.cfg = cfg
        self.last_digest: str | None = None
        self.next_push = 0.0
        self.last_error: str | None = None
        self.last_ok: float | None = None
        self.blocked = False  # macOS Local Network privacy: back off, do not hammer

    def body(self) -> bytes:
        return json.dumps({"host": self.cfg.host, "files": snapshot(self.cfg)},
                          sort_keys=True, ensure_ascii=False).encode()

    def maybe_push(self, now: float | None = None) -> bool | None:
        """None: nothing to do; True: pushed; False: push failed (retried later)."""
        now = time.monotonic() if now is None else now
        body = self.body()
        digest = hashlib.sha256(body).hexdigest()
        if now < self.next_push and (digest == self.last_digest or self.last_error):
            return None  # unchanged, or backing off after a failure
        ok = self.push(body)
        if ok:
            self.last_digest = digest
            self.next_push = now + PUSH_EVERY
        else:
            self.next_push = now + (BLOCKED_RETRY if self.blocked else RETRY_AFTER)
        self.blocked = False
        return ok

    def push(self, body: bytes) -> bool:
        import urllib.error
        import urllib.request

        token = read_token(self.cfg.token_file)
        if not token:
            self.last_error = f"no token in {self.cfg.token_file}"
            return False
        req = urllib.request.Request(
            self.cfg.push_url.rstrip("/") + "/v1/snapshot", data=body, method="POST",
            headers={"Content-Type": "application/json", "Authorization": f"Bearer {token}"})
        try:
            with urllib.request.urlopen(req, timeout=5) as resp:
                resp.read()
        except urllib.error.HTTPError as exc:
            self.last_error = f"HTTP {exc.code}"
            exc.close()
            return False
        except (urllib.error.URLError, OSError) as exc:
            self.last_error = type(exc).__name__ + ": " + str(getattr(exc, "reason", exc))[:120]
            import sys

            if sys.platform == "darwin":
                from devmonitor import macos

                if macos.blocked_by_local_network(self.last_error):
                    self.last_error += " · " + macos.LOCAL_NETWORK_HINT
                    self.blocked = True
            return False
        self.last_error = None
        self.last_ok = time.time()
        return True
