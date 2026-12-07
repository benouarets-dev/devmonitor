"""Token usage per session from Claude Code transcripts (JSONL).

Assistant lines carry message.id, message.model and message.usage. One API
message is written as several lines (one per content block) that repeat the
same usage, so lines are deduplicated by message id: a repeated id replaces
its earlier contribution instead of adding to it.

Reading is incremental: per file the byte offset of the last complete line is
kept, so each engine tick only reads what was appended since.
State: <state_dir>/usage/<session>.json
"""

from __future__ import annotations

import json
from pathlib import Path

from devmonitor import store
from devmonitor.config import Config

FIELDS = {
    "input_tokens": "input_tokens",
    "output_tokens": "output_tokens",
    "cache_read_input_tokens": "cache_read_tokens",
    "cache_creation_input_tokens": "cache_creation_tokens",
}
RECENT_IDS = 200


def usage_path(cfg: Config, session_id: str) -> Path:
    return cfg.state_dir / "usage" / f"{store.safe_name(session_id)}.json"


def _blank() -> dict:
    return {v: 0 for v in FIELDS.values()}


def _counts(usage: dict) -> dict:
    return {out: int(usage.get(src) or 0) for src, out in FIELDS.items()}


def _add(totals: dict, model: str, counts: dict, sign: int = 1) -> None:
    bucket = totals.setdefault(model, _blank())
    for k, v in counts.items():
        bucket[k] = bucket.get(k, 0) + sign * v


def _read_file(path: Path, entry: dict, totals: dict) -> bool:
    """Reads appended lines; returns True when the state changed."""
    try:
        size = path.stat().st_size
    except OSError:
        return False
    offset = int(entry.get("offset") or 0)
    if size < offset:  # rewritten or truncated: start over for this file
        for model, counts in (entry.get("contrib") or {}).items():
            _add(totals, model, counts, -1)
        entry.clear()
        offset = 0
    if size == offset:
        return False
    recent: dict = entry.setdefault("recent", {})
    contrib: dict = entry.setdefault("contrib", {})
    with open(path, "rb") as fh:
        fh.seek(offset)
        chunk = fh.read(size - offset)
    end = chunk.rfind(b"\n")
    if end < 0:
        return False  # no complete line yet
    for raw in chunk[: end + 1].splitlines():
        if b'"usage"' not in raw or b'"assistant"' not in raw:
            continue
        try:
            line = json.loads(raw)
        except ValueError:
            continue
        msg = line.get("message") if isinstance(line, dict) else None
        if line.get("type") != "assistant" or not isinstance(msg, dict) or not isinstance(msg.get("usage"), dict):
            continue
        model = str(msg.get("model") or "unknown")
        if model == "<synthetic>":
            continue
        counts = _counts(msg["usage"])
        mid = msg.get("id")
        if mid and mid in recent:
            old_model, old = recent.pop(mid)
            _add(totals, old_model, old, -1)
            _add(contrib, old_model, old, -1)
        _add(totals, model, counts)
        _add(contrib, model, counts)
        entry.setdefault("model", model)
        if mid:
            recent[mid] = [model, counts]
            while len(recent) > RECENT_IDS:
                recent.pop(next(iter(recent)))
    entry["offset"] = offset + end + 1
    return True


def transcript_files(session: dict) -> list[Path]:
    files: list[Path] = []
    main = session.get("transcript_path")
    if main:
        p = Path(main)
        files.append(p)
        sub = p.with_suffix("") / "subagents"
        if sub.is_dir():
            files += sorted(sub.glob("*.jsonl"))
    for agent in (session.get("agents") or {}).values():
        if agent.get("transcript_path"):
            files.append(Path(agent["transcript_path"]))
    seen, out = set(), []
    for f in files:
        if f not in seen:
            seen.add(f)
            out.append(f)
    return out


def update(cfg: Config, session: dict) -> dict:
    """Reads new transcript lines and returns the stored usage state."""
    path = usage_path(cfg, session["session_id"])
    state = store.read_json(path) or {"files": {}, "totals": {}}
    changed = False
    for f in transcript_files(session):
        changed |= _read_file(f, state["files"].setdefault(str(f), {}), state["totals"])
    if changed:
        store.write_json(path, state)
    return state


def model_of(state: dict, transcript: str | None) -> str | None:
    if not transcript:
        return None
    return (state.get("files", {}).get(str(transcript)) or {}).get("model")


def summary(state: dict | None) -> dict | None:
    """The dashboard shape: totals and per-model sums, no prices."""
    totals = (state or {}).get("totals") or {}
    models = [
        {"model": m, **counts}
        for m, counts in sorted(totals.items())
        if any(counts.values())
    ]
    if not models:
        return None
    total = _blank()
    for m in models:
        for k in total:
            total[k] += m[k]
    return {"total": total, "models": models}


def remove(cfg: Config, session_id: str) -> None:
    usage_path(cfg, session_id).unlink(missing_ok=True)
