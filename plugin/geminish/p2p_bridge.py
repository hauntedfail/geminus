"""Fail-closed P2P bridge for geminish (Layer 3 execution without Honcho).

Verifies owner-signed PromptEnvelopes against `local_peer_pub` and authorized
`owner_pubs` via `p2p_wire.verify_prompt_for_target`, enforces per-session
`turn_nonce` replay protection, and dispatches verified prompts to local agent
harnesses or an injected test runner. Zero Honcho, central relay, or
third-party push imports or calls (IF-5 / IF-7 / IF-9).
"""
from __future__ import annotations

import argparse
from collections import OrderedDict
import inspect
import json
import os
from pathlib import Path
import re
import sys
import threading
import time
from typing import Any, Callable, Sequence, TextIO

from .p2p_wire import verify_prompt_for_target

DEFAULT_TIMEOUT = 3600.0
DEFAULT_MAX_REPLAY_ENTRIES = 10_000
VALID_MODES = ("", "auto", "read-only", "accept-edits", "bypass", "manual")
_DEFAULT_MODES = ("", "auto")
_MODEL_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._:/@#\[\]+-]{0,127}\Z")
_EFFORT_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]{0,31}\Z")
_EXIT_STATUS_RE = re.compile(r"exited with status (\d+)")
_MODE_ARGS: dict[str, dict[str, tuple[str, ...]]] = {
    "claude": {
        "read-only": ("--permission-mode", "plan"),
        "accept-edits": ("--permission-mode", "acceptEdits"),
        "bypass": ("--permission-mode", "bypassPermissions"),
        "manual": ("--permission-mode", "default"),
    },
    "codex": {
        "read-only": ("--sandbox", "read-only"),
        "accept-edits": ("--sandbox", "workspace-write"),
        "bypass": ("--dangerously-bypass-approvals-and-sandbox",),
    },
}


def _resolve_mode_args(runtime_id: str, mode: str) -> tuple[tuple[str, ...] | None, str]:
    """Return CLI mode args for `runtime_id`, rejecting explicit modes the runtime cannot enforce."""
    if mode in _DEFAULT_MODES:
        return (), ""
    supported = _MODE_ARGS.get(runtime_id, {})
    if mode not in supported:
        return None, f"runtime '{runtime_id}' does not support tuning.mode={mode!r}"
    return supported[mode], ""


class ReplayGuard:
    """Bounded replay detector for `(target_peer, session_id, turn_nonce)` tuples."""

    def __init__(self, *, max_entries: int = DEFAULT_MAX_REPLAY_ENTRIES, state_path: str | Path | None = None) -> None:
        self._max_entries = max(1, int(max_entries))
        self._state_path = Path(state_path) if state_path else None
        self._lock = threading.Lock()
        self._seen: OrderedDict[tuple[str, str, str], None] = OrderedDict()
        if self._state_path is not None:
            try:
                content = self._state_path.read_text(encoding="utf-8")
            except FileNotFoundError:
                content = ""
            for lineno, raw in enumerate(content.splitlines(), 1):
                line = raw.strip()
                if not line:
                    continue
                rec = json.loads(line)
                if not isinstance(rec, dict):
                    raise ValueError(f"invalid replay state record at line {lineno}: expected JSON object")
                key = (str(rec.get("p", "")), str(rec.get("s", "")), str(rec.get("n", "")))
                if not all(key):
                    raise ValueError(f"invalid replay state record at line {lineno}: missing p/s/n fields")
                self._remember(key)

    def _remember(self, key: tuple[str, str, str]) -> None:
        self._seen[key] = None
        while len(self._seen) > self._max_entries:
            self._seen.popitem(last=False)

    def check_and_mark(self, target_peer_hex: str, session_id: str, turn_nonce: str) -> bool:
        """Return True and record the tuple if fresh; return False on replay."""
        key = (target_peer_hex, session_id, turn_nonce)
        with self._lock:
            if key in self._seen:
                return False
            self._remember(key)
            if self._state_path is not None:
                self._state_path.parent.mkdir(parents=True, exist_ok=True)
                line = json.dumps({"p": key[0], "s": key[1], "n": key[2]}, separators=(",", ":")) + "\n"
                fd = os.open(str(self._state_path), os.O_CREAT | os.O_APPEND | os.O_WRONLY, 0o600)
                try:
                    os.write(fd, line.encode("utf-8"))
                finally:
                    os.close(fd)
            return True

    def clear(self) -> None:
        with self._lock:
            self._seen.clear()


_DEFAULT_REPLAY_GUARD = ReplayGuard()


def reset_replay_cache() -> None:
    """Clear the process-default in-memory replay cache (for tests)."""
    _DEFAULT_REPLAY_GUARD.clear()


def _pubkey_bytes(key: bytes | bytearray | str) -> bytes | None:
    try:
        raw = bytes(key) if isinstance(key, (bytes, bytearray)) else bytes.fromhex(key.strip()) if isinstance(key, str) else b""
    except ValueError:
        return None
    return raw if len(raw) == 32 else None


def _normalize_keys(local_peer_pub: bytes | bytearray | str, owner_pubs: Sequence[bytes | bytearray | str]) -> tuple[bytes | None, list[bytes]]:
    local = _pubkey_bytes(local_peer_pub)
    owners = [_pubkey_bytes(item) for item in owner_pubs] if owner_pubs else []
    if local is None or not owners or any(item is None for item in owners):
        return None, []
    return local, [item for item in owners if item is not None]


def _validate_tuning(raw: Any) -> tuple[dict[str, str] | None, str]:
    if raw is None:
        return {"model": "", "effort": "", "mode": ""}, ""
    if not isinstance(raw, dict):
        return None, "invalid tuning object"
    model, effort, mode = str(raw.get("model") or "").strip(), str(raw.get("effort") or "").strip(), str(raw.get("mode") or "").strip()
    if model and not _MODEL_RE.match(model):
        return None, f"invalid tuning.model: {model!r}"
    if effort and not _EFFORT_RE.match(effort):
        return None, f"invalid tuning.effort: {effort!r}"
    if mode not in VALID_MODES:
        return None, f"invalid tuning.mode: {mode!r}"
    return {"model": model, "effort": effort, "mode": mode}, ""


def _resolve_cwd(asked_cwd: str, default_cwd: str | None) -> str:
    base = str(default_cwd) if default_cwd else str(Path.home())
    return os.path.normpath(os.path.join(base, os.path.expanduser(asked_cwd))) if asked_cwd else base


def _extract_exit_code(detail: str) -> int:
    match = _EXIT_STATUS_RE.search(detail or "")
    code = int(match.group(1)) if match else 1
    return code if code != 0 else 1


def _output_envelope(
    session_id: str, turn_nonce: str, *, exit_code: int, output: str = "", error: str = "",
    ts: int, deltas: list[dict[str, Any]] | None = None, native: str = "",
) -> dict[str, Any]:
    env: dict[str, Any] = {
        "type": "output", "v": 1, "session_id": session_id, "turn_nonce": turn_nonce,
        "ok": exit_code == 0 and not error, "exit_code": int(exit_code),
        "output": output, "error": error, "ts": int(ts), "deltas": list(deltas or ()),
    }
    if native:
        env["native"] = native
    return env


def _invoke_runner(runner: Callable[..., Any], request: dict[str, Any], emit: Callable[[str], None]) -> tuple[int, str, str, str]:
    params = list(inspect.signature(runner).parameters.values())
    pos = [p for p in params if p.kind in (inspect.Parameter.POSITIONAL_ONLY, inspect.Parameter.POSITIONAL_OR_KEYWORD)]
    raw = runner(request, emit) if (any(p.kind == inspect.Parameter.VAR_POSITIONAL for p in params) or len(pos) >= 2) else runner(request)
    if isinstance(raw, dict):
        code = int(raw["exit_code"]) if "exit_code" in raw else (0 if raw.get("ok") else 1) if raw.get("ok") is not None else (1 if raw.get("error") else 0)
        return code, str(raw.get("output") or ""), str(raw.get("error") or ""), str(raw.get("native") or "")
    if hasattr(raw, "ok"):
        ok_val, detail = bool(raw.ok), str(getattr(raw, "detail", "") or "")
        return (0 if ok_val else _extract_exit_code(detail)), "", ("" if ok_val else (detail or "execution failed")), str(getattr(raw, "native", "") or "")
    return (0, raw, "", "") if isinstance(raw, str) else (0, "", "", "")


def _execute_via_bridge(
    request: dict[str, Any], emit: Callable[[str], None], emit_event: Callable[[dict[str, Any]], None],
    *, timeout: float, native_sessions: dict[str, str] | None,
) -> tuple[int, str, str, str]:
    from . import bridge
    from .stream_decode import probe_stream_json

    cwd = request["cwd"]
    if not os.path.isdir(cwd):
        return 1, "", f"working directory does not exist: {cwd}", ""

    found, asked = bridge.available(), request["runtime"]
    if asked:
        selected = next(((h, b) for h, b in found if h.id == asked), None)
        if selected is None:
            return 1, "", f"runtime '{asked}' is not installed on this peer", ""
    elif found:
        selected = next(((h, b) for h, b in found if h.id == "hermes"), found[0])
    else:
        return 1, "", "no supported agent runtime is installed on this peer", ""

    harness, binary = selected
    model, effort, mode = request["tuning"]["model"], request["tuning"]["effort"], request["tuning"]["mode"]
    for name, val in (("model", model), ("effort", effort)):
        if val and name not in harness.options:
            return 1, "", f"{harness.name} has no {name} setting", ""
    extra, mode_err = _resolve_mode_args(harness.id, mode)
    if extra is None:
        return 1, "", mode_err, ""

    providers: set[str] = set()
    if harness.id == "hermes" and model:
        try:
            _, providers = bridge.discover_hermes_models(binary)
        except Exception:
            providers = set()
    try:
        preludes = harness.preludes({"model": model, "effort": effort}, {}, hermes_providers=providers)
    except bridge.CannotGoBack as exc:
        return 1, "", f"{harness.name} cannot reset {exc} in-session", ""

    sid = request["session_id"]
    native = native_sessions.get(sid) if native_sessions is not None else None
    tune = tuple(harness.tuning(model, effort))
    use_stream = probe_stream_json(harness.id, binary, env=bridge.shell_env())

    for name, line in preludes:
        took = bridge.run_prompt(harness, binary, sid, native, line, cwd=cwd, emit=lambda _t: None, extra_args=extra, timeout=timeout, tune=tune, stream_json=False)
        if not took.ok:
            return _extract_exit_code(took.detail), "", f"{harness.name} rejected {name} setting: {took.detail}", took.native
        native = took.native or native

    on_piece = lambda p: emit_event({"kind": p.kind, "text": p.text, "tool": p.tool, "detail": p.detail, "ok": p.ok})
    res = bridge.run_prompt(
        harness, binary, sid, native, request["payload"], cwd=cwd, emit=emit,
        extra_args=extra, timeout=timeout, tune=tune, on_event=on_piece if use_stream else None, stream_json=use_stream,
    )
    if res.native and native_sessions is not None:
        native_sessions[sid] = res.native
    return (0, "", "", res.native) if res.ok else (_extract_exit_code(res.detail), "", (res.detail or f"{harness.name} failed"), res.native)


def verify_and_execute_prompt(
    envelope: dict[str, Any], local_peer_pub: bytes | bytearray | str, owner_pubs: Sequence[bytes | bytearray | str],
    *, runner: Callable[..., Any] | None = None, default_cwd: str | None = None, replay_guard: ReplayGuard | None = None,
    on_delta: Callable[[dict[str, Any]], None] | None = None, native_sessions: dict[str, str] | None = None,
    timeout: float = DEFAULT_TIMEOUT, clock: Callable[[], float] = time.time,
) -> dict[str, Any]:
    """Strictly verify an owner-signed PromptEnvelope and execute it locally."""
    sid = str(envelope.get("session_id", "")).strip() if isinstance(envelope, dict) else ""
    nonce = str(envelope.get("turn_nonce", "")).strip() if isinstance(envelope, dict) else ""
    peer_bytes, owner_bytes = _normalize_keys(local_peer_pub, owner_pubs)
    if peer_bytes is None or not owner_bytes:
        return _output_envelope(sid, nonce, exit_code=1, error="verification failed: invalid key material", ts=int(clock()))

    ok, reason = verify_prompt_for_target(envelope, peer_bytes, owner_bytes)
    if not ok:
        return _output_envelope(sid, nonce, exit_code=1, error=f"verification failed: {reason}", ts=int(clock()))

    tuning, tuning_err = _validate_tuning(envelope.get("tuning"))
    if tuning is None:
        return _output_envelope(sid, nonce, exit_code=1, error=f"verification failed: {tuning_err}", ts=int(clock()))

    runtime = str(envelope.get("runtime") or "").strip()
    if runtime:
        _, mode_err = _resolve_mode_args(runtime, tuning["mode"])
        if mode_err:
            return _output_envelope(sid, nonce, exit_code=1, error=f"verification failed: {mode_err}", ts=int(clock()))

    guard, peer_hex = (_DEFAULT_REPLAY_GUARD if replay_guard is None else replay_guard), peer_bytes.hex()
    if not guard.check_and_mark(peer_hex, sid, nonce):
        return _output_envelope(sid, nonce, exit_code=1, error="replay rejected: duplicate turn_nonce for session", ts=int(clock()))

    request = {
        "session_id": sid, "turn_nonce": nonce, "runtime": runtime,
        "cwd": _resolve_cwd(str(envelope.get("cwd") or "").strip(), default_cwd), "tuning": tuning,
        "payload": str(envelope.get("payload") or ""), "ts": int(envelope.get("ts") or 0),
        "target_peer_pubkey": peer_hex, "envelope": dict(envelope),
    }
    chunks, deltas, seq = [], [], 0

    def push_delta(fields: dict[str, Any]) -> None:
        nonlocal seq
        seq += 1
        evt: dict[str, Any] = {"type": "delta", "v": 1, "session_id": sid, "turn_nonce": nonce, "seq": seq, "ts": int(clock()), **fields}
        deltas.append(evt)
        if on_delta is not None:
            on_delta(evt)

    def emit(text: str) -> None:
        if text:
            chunks.append(text)
            push_delta({"kind": "delta", "text": text})

    try:
        if runner is not None:
            code, direct_out, err_msg, native = _invoke_runner(runner, request, emit)
        else:
            code, direct_out, err_msg, native = _execute_via_bridge(request, emit, push_delta, timeout=timeout, native_sessions=native_sessions)
    except Exception as exc:
        return _output_envelope(sid, nonce, exit_code=1, output="".join(chunks), error=f"runner failed: {exc.__class__.__name__}: {exc}", ts=int(clock()), deltas=deltas)

    return _output_envelope(sid, nonce, exit_code=code, output="".join(chunks) or direct_out, error=err_msg, ts=int(clock()), deltas=deltas, native=native)


def serve_stdio(
    local_peer_pub_hex: str | bytes, owner_pubs_hex: Sequence[str | bytes],
    *, stdin: TextIO | None = None, stdout: TextIO | None = None, runner: Callable[..., Any] | None = None,
    default_cwd: str | None = None, replay_state_path: str | Path | None = None,
    timeout: float = DEFAULT_TIMEOUT, clock: Callable[[], float] = time.time,
) -> int:
    """Read one JSON PromptEnvelope per stdin line and stream JSONL delta/output events."""
    peer_bytes, owner_bytes = _normalize_keys(local_peer_pub_hex, owner_pubs_hex)
    if peer_bytes is None or not owner_bytes:
        print("geminish p2p-exec: invalid --local-peer-pub or --owner-pub hex", file=sys.stderr)
        return 2

    inp, out = (sys.stdin if stdin is None else stdin), (sys.stdout if stdout is None else stdout)
    for is_default, stream in ((stdin is None, inp), (stdout is None, out)):
        reconf = getattr(stream, "reconfigure", None) if is_default else None
        if callable(reconf):
            try:
                reconf(encoding="utf-8", errors="replace")
            except Exception:
                pass
    try:
        guard = ReplayGuard(state_path=replay_state_path)
    except (OSError, ValueError) as exc:
        print(f"geminish p2p-exec: failed to load replay state: {exc}", file=sys.stderr)
        return 2
    native_sessions: dict[str, str] = {}

    def write_line(obj: dict[str, Any]) -> None:
        out.write(json.dumps(obj, ensure_ascii=False, separators=(",", ":")) + "\n")
        out.flush()

    for raw_line in inp:
        line = raw_line.strip()
        if not line:
            continue
        try:
            envelope = json.loads(line)
        except ValueError as exc:
            envelope = None
            parse_err = f"invalid JSON prompt envelope: {exc}"
        else:
            parse_err = "" if isinstance(envelope, dict) else "invalid prompt envelope: expected JSON object"
        if parse_err or not isinstance(envelope, dict):
            err = _output_envelope("", "", exit_code=1, error=parse_err or "invalid prompt envelope: expected JSON object", ts=int(clock()))
            err.pop("deltas", None)
            write_line(err)
            continue
        res = verify_and_execute_prompt(
            envelope, peer_bytes, owner_bytes, runner=runner, default_cwd=default_cwd,
            replay_guard=guard, on_delta=write_line, native_sessions=native_sessions, timeout=timeout, clock=clock,
        )
        write_line({k: v for k, v in res.items() if k != "deltas"})
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="geminish p2p-exec", description="Fail-closed P2P prompt stdio worker")
    parser.add_argument("--local-peer-pub", required=True, help="Local peer Ed25519 public key (64-char hex)")
    parser.add_argument("--owner-pub", action="append", required=True, dest="owner_pubs", help="Authorized owner Ed25519 public key (64-char hex, repeatable)")
    parser.add_argument("--cwd", default=None, help="Default working directory when prompt omits cwd")
    parser.add_argument("--replay-state", default=None, help="Optional file path to persist seen turn nonces")
    parser.add_argument("--timeout", type=float, default=DEFAULT_TIMEOUT, help="Per-turn timeout in seconds")
    args = parser.parse_args(argv)
    return serve_stdio(args.local_peer_pub, args.owner_pubs, default_cwd=args.cwd, replay_state_path=args.replay_state, timeout=args.timeout)


if __name__ == "__main__":
    raise SystemExit(main())
