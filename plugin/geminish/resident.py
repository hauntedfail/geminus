"""Resident interactive Claude Code driver for geminish (P2P and Honcho).

Runs one long-lived Claude Code process per conversation in streaming JSON mode
with ``--permission-prompts host`` and ``--permission-prompt-tool
mcp__geminise__ask``. Both tool permission prompts (Bash, Edit, Write, MCP) and
agent-to-user questions (``AskUserQuestion``) are routed through ``AskServer``
to the caller's ``ask`` callback and resolved with owner-signed answers.

When ``mode`` is empty or ``"auto"``, ``--permission-mode`` is omitted so
Claude Code inherits host-native defaults from ``~/.claude/settings.json`` and
project ``.claude/settings*.json``.
"""
from __future__ import annotations

from dataclasses import dataclass
import json
import os
from pathlib import Path
import queue
import secrets
import socketserver
import subprocess
import sys
import tempfile
import threading
import time
from typing import Any, Callable
import uuid

ASK_TOOL = "mcp__geminise__ask"
ASK_KIND_PERMISSION = "permission"
ASK_KIND_QUESTION = "question"

_CLAUDE_MODE_MAP: dict[str, str] = {
    "read-only": "plan",
    "accept-edits": "acceptEdits",
    "bypass": "bypassPermissions",
    "manual": "default",
}


@dataclass
class ResidentAnswer:
    ok: bool
    native: str = ""
    detail: str = ""


def permission_mode_arg(mode: str) -> str | None:
    """Return the Claude Code ``--permission-mode`` value, or ``None`` to inherit host defaults."""
    norm = (mode or "").strip().lower()
    if norm in ("", "auto"):
        return None
    return _CLAUDE_MODE_MAP.get(norm)


def _kill_tree(proc: subprocess.Popen[Any] | None) -> None:
    if proc is None:
        return
    pid = getattr(proc, "pid", None)
    if sys.platform == "win32" and isinstance(pid, int) and pid > 0:
        try:
            subprocess.run(
                ["taskkill", "/T", "/F", "/PID", str(pid)],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                timeout=10,
                creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0),
            )
            return
        except (OSError, subprocess.SubprocessError):
            pass
    try:
        proc.kill()
    except OSError:
        pass


def _tool_summary(tool_name: str, payload: object) -> str:
    if not isinstance(payload, dict):
        return f"· {tool_name}"
    if tool_name == "Bash" and isinstance(payload.get("command"), str):
        return f"$ {payload['command']}"
    for key in ("file_path", "path", "notebook_path", "url", "pattern", "query"):
        if isinstance(payload.get(key), str):
            return f"· {tool_name} {payload[key]}"
    return f"· {tool_name}"


def _session_scope_key(tool_name: str, payload: object) -> str:
    """Build a conservative per-session allow key for ``allow_session`` approvals."""
    if tool_name == "Bash" and isinstance(payload, dict):
        cmd = str(payload.get("command") or "").strip()
        if cmd:
            return f"Bash:{cmd}"
    return tool_name


def format_permission_prompt(tool_name: str, payload: object) -> tuple[str, str]:
    """Build complete, untruncated (question, detail) for a tool permission prompt."""
    if isinstance(payload, dict):
        if tool_name == "Bash" and isinstance(payload.get("command"), str):
            cmd = payload["command"]
            desc = str(payload.get("description") or "").strip()
            question = f"Run Bash command?{f' ({desc})' if desc else ''}"
            return question, cmd
        for key in ("file_path", "path", "notebook_path"):
            if isinstance(payload.get(key), str):
                question = f"Allow {tool_name} on {payload[key]}?"
                detail = json.dumps(payload, ensure_ascii=False, indent=2)
                return question, detail
        detail = json.dumps(payload, ensure_ascii=False, indent=2)
        return f"Allow {tool_name}?", detail
    detail = "" if payload is None else str(payload)
    return f"Allow {tool_name}?", detail


def normalize_ask_user_questions(payload: object) -> list[dict[str, Any]]:
    """Normalize Claude Code ``AskUserQuestion`` input into wire-ready question items."""
    if not isinstance(payload, dict):
        return []
    raw_questions = payload.get("questions")
    if not isinstance(raw_questions, list):
        return []
    out: list[dict[str, Any]] = []
    for idx, item in enumerate(raw_questions):
        if not isinstance(item, dict):
            continue
        qtext = str(item.get("question") or "").strip()
        if not qtext:
            continue
        header = str(item.get("header") or "").strip()
        raw_opts = item.get("options")
        options: list[dict[str, str]] = []
        if isinstance(raw_opts, list):
            for opt in raw_opts:
                if isinstance(opt, dict):
                    label = str(opt.get("label") or "").strip()
                    if not label:
                        continue
                    entry: dict[str, str] = {"label": label}
                    desc = str(opt.get("description") or "").strip()
                    if desc:
                        entry["description"] = desc
                    options.append(entry)
                elif isinstance(opt, str) and opt.strip():
                    options.append({"label": opt.strip()})
        out.append({
            "id": str(item.get("id") or f"q{idx}"),
            "header": header,
            "question": qtext,
            "options": options,
            "multi_select": bool(item.get("multiSelect") or item.get("multi_select")),
            "allow_other": True,
        })
    return out


def build_ask_payload(
    tool_name: str,
    tool_input: object,
    *,
    request_id: str,
    deadline: int = 0,
) -> dict[str, Any]:
    """Build a canonical AskPayload dict for either ``AskUserQuestion`` or a permission prompt."""
    if tool_name == "AskUserQuestion":
        questions = normalize_ask_user_questions(tool_input)
        if questions:
            summary = "\n".join(q["question"] for q in questions)
            payload: dict[str, Any] = {
                "request_id": request_id,
                "kind": ASK_KIND_QUESTION,
                "tool": tool_name,
                "question": summary,
                "questions": questions,
                "allow_free_text": True,
            }
            if deadline > 0:
                payload["deadline"] = int(deadline)
            return payload

    question, detail = format_permission_prompt(tool_name, tool_input)
    payload = {
        "request_id": request_id,
        "kind": ASK_KIND_PERMISSION,
        "tool": tool_name,
        "question": question,
        "detail": detail,
        "choices": ["allow", "allow_session", "deny"],
    }
    if deadline > 0:
        payload["deadline"] = int(deadline)
    return payload


def decision_from_answer(
    ask_payload: dict[str, Any],
    tool_input: object,
    decision_str: str,
) -> tuple[dict[str, Any], bool]:
    """Convert an owner-signed decision string into Claude Code's MCP permission response.

    Returns ``(mcp_decision_dict, save_for_session)``.
    """
    kind = str(ask_payload.get("kind") or ASK_KIND_PERMISSION).strip().lower()
    raw = (decision_str or "").strip()

    if kind == ASK_KIND_QUESTION:
        if not raw or raw.lower() in ("cancel", "cancelled", "deny"):
            return {"behavior": "deny", "message": "the owner cancelled the question"}, False
        answers: dict[str, str] = {}
        try:
            parsed = json.loads(raw)
        except ValueError:
            parsed = None
        if isinstance(parsed, dict):
            if parsed.get("cancelled"):
                return {"behavior": "deny", "message": "the owner cancelled the question"}, False
            raw_answers = parsed.get("answers")
            if isinstance(raw_answers, dict):
                for k, v in raw_answers.items():
                    key = str(k).strip()
                    val = str(v).strip()
                    if key and val:
                        answers[key] = val
        else:
            qs = ask_payload.get("questions") or []
            if len(qs) == 1 and isinstance(qs[0], dict):
                qkey = str(qs[0].get("question") or "").strip()
                if qkey:
                    answers[qkey] = raw
        if not answers:
            return {"behavior": "deny", "message": "the owner provided no answers"}, False
        # Map any qid-keyed answers onto exact question text expected by Claude AskUserQuestion.
        mapped_answers = dict(answers)
        for q in ask_payload.get("questions") or []:
            if not isinstance(q, dict):
                continue
            qid = str(q.get("id") or "").strip()
            qtext = str(q.get("question") or "").strip()
            if qid and qtext and qid in answers and qtext not in mapped_answers:
                mapped_answers[qtext] = answers[qid]
        updated = dict(tool_input) if isinstance(tool_input, dict) else {}
        updated["answers"] = mapped_answers
        return {"behavior": "allow", "updatedInput": updated}, False

    choice = raw.lower()
    if choice in ("allow", "allow_session", "allow_always"):
        updated = dict(tool_input) if isinstance(tool_input, dict) else {}
        return {"behavior": "allow", "updatedInput": updated}, (choice == "allow_session")
    return {"behavior": "deny", "message": "the owner denied this tool call"}, False


class AskServer(socketserver.ThreadingTCPServer):
    """Loopback TCP server receiving MCP ask requests from ``askbridge.py``."""

    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, handler_cls, token: str, on_request: Callable[[str, object], dict[str, Any]]):
        self.token = token
        self.on_request = on_request
        super().__init__(("127.0.0.1", 0), handler_cls)

    @property
    def address_line(self) -> str:
        host, port = self.server_address[:2]
        return f"{host}:{port}"


class AskHandler(socketserver.StreamRequestHandler):
    def handle(self) -> None:
        try:
            line = self.rfile.readline(1 << 20)
            request = json.loads(line.decode("utf-8", "replace"))
        except (ValueError, OSError):
            return
        server: AskServer = self.server  # type: ignore[assignment]
        if not isinstance(request, dict) or not secrets.compare_digest(str(request.get("token") or ""), server.token):
            self._send({"behavior": "deny", "message": "unauthenticated ask request"})
            return
        tool_name = str(request.get("tool_name") or "tool")
        try:
            decision = server.on_request(tool_name, request.get("input"))
        except Exception as exc:
            decision = {"behavior": "deny", "message": f"ask handler failed ({exc.__class__.__name__})"}
        self._send(decision)

    def _send(self, decision: dict[str, Any]) -> None:
        try:
            self.wfile.write((json.dumps(decision, ensure_ascii=False) + "\n").encode("utf-8"))
            self.wfile.flush()
        except OSError:
            pass


class Resident:
    """One resident Claude Code process supporting streaming output, permissions, and AskUserQuestion."""

    def __init__(
        self,
        *,
        binary: str,
        session: str,
        cwd: str,
        ask: Callable[[dict[str, Any]], str],
        emit: Callable[[str], None],
        tool_line: Callable[[str], None] = lambda _t: None,
        mode: str = "",
        model: str = "",
        effort: str = "",
        native: str = "",
        extra_args: tuple[str, ...] = (),
        env: dict[str, str] | None = None,
        ask_deadline_seconds: float = 1800.0,
        config_dir: Path | None = None,
        popen=subprocess.Popen,
        clock: Callable[[], float] = time.time,
    ) -> None:
        self.binary = binary
        self.session = session
        self.cwd = cwd
        self.ask = ask
        self.emit = emit
        self.tool_line = tool_line
        self.mode = mode
        self.model = model
        self.effort = effort
        self.native = native
        self.extra_args = tuple(extra_args)
        self.env = env
        self.ask_deadline_seconds = float(ask_deadline_seconds)
        self._config_dir = config_dir
        self._popen = popen
        self._clock = clock

        self.proc: subprocess.Popen[Any] | None = None
        self.server: AskServer | None = None
        self._config_path: Path | None = None
        self.lines: queue.Queue[str | None] = queue.Queue()
        self._closed = threading.Event()
        self._session_allowed: set[str] = set()
        self._session_lock = threading.Lock()
        self._saw_partial_delta = False

    def matches_config(self, *, cwd: str, mode: str, model: str, effort: str) -> bool:
        return (
            self.alive()
            and self.cwd == cwd
            and self.mode == mode
            and self.model == model
            and self.effort == effort
        )

    def _handle_mcp_ask(self, tool_name: str, tool_input: object) -> dict[str, Any]:
        if tool_name != "AskUserQuestion":
            scope_key = _session_scope_key(tool_name, tool_input)
            with self._session_lock:
                if scope_key in self._session_allowed:
                    updated = dict(tool_input) if isinstance(tool_input, dict) else {}
                    return {"behavior": "allow", "updatedInput": updated}

        req_id = f"ask-{uuid.uuid4().hex[:12]}"
        deadline = int(self._clock() + self.ask_deadline_seconds) if self.ask_deadline_seconds > 0 else 0
        payload = build_ask_payload(tool_name, tool_input, request_id=req_id, deadline=deadline)
        decision_str = self.ask(payload)
        mcp_decision, save_session = decision_from_answer(payload, tool_input, decision_str)
        if save_session and tool_name != "AskUserQuestion":
            scope_key = _session_scope_key(tool_name, tool_input)
            with self._session_lock:
                self._session_allowed.add(scope_key)
        return mcp_decision

    def _write_mcp_config(self) -> Path:
        plugin_root = str(Path(__file__).resolve().parent.parent)
        base_dir = self._config_dir or Path(tempfile.gettempdir())
        base_dir.mkdir(parents=True, exist_ok=True)
        cfg_path = base_dir / f"geminish-mcp-{uuid.uuid4().hex[:12]}.json"
        cfg_obj = {
            "mcpServers": {
                "geminise": {
                    "type": "stdio",
                    "command": sys.executable,
                    "args": ["-m", "geminish.askbridge"],
                    "env": {
                        "GEMINISH_ASK_ADDR": self.server.address_line if self.server else "",
                        "GEMINISH_ASK_TOKEN": self.server.token if self.server else "",
                        "PYTHONPATH": plugin_root,
                    },
                }
            }
        }
        raw = json.dumps(cfg_obj, ensure_ascii=False).encode("utf-8")
        flags = os.O_WRONLY | os.O_CREAT | os.O_TRUNC
        fd = os.open(str(cfg_path), flags, 0o600)
        try:
            os.write(fd, raw)
        finally:
            os.close(fd)
        return cfg_path

    def start(self) -> None:
        self._closed.clear()
        self.server = AskServer(AskHandler, secrets.token_hex(24), self._handle_mcp_ask)
        threading.Thread(target=self.server.serve_forever, daemon=True, name=f"ask-{self.session}").start()
        self._config_path = self._write_mcp_config()

        args = [
            "-p",
            "--input-format", "stream-json",
            "--output-format", "stream-json",
            "--verbose",
            "--include-partial-messages",
            "--permission-prompts", "host",
            "--mcp-config", str(self._config_path),
            "--permission-prompt-tool", ASK_TOOL,
        ]
        pm = permission_mode_arg(self.mode)
        if pm is not None:
            args += ["--permission-mode", pm]
        if self.model:
            args += ["--model", self.model]
        if self.effort:
            args += ["--effort", self.effort]
        if self.native:
            args += ["--resume", self.native]

        kwargs: dict[str, Any] = {}
        if sys.platform == "win32":
            kwargs["creationflags"] = getattr(subprocess, "CREATE_NO_WINDOW", 0)
        self.proc = self._popen(
            [self.binary, *args, *self.extra_args],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            cwd=self.cwd,
            env=self.env,
            text=True,
            encoding="utf-8",
            errors="replace",
            bufsize=1,
            **kwargs,
        )
        threading.Thread(target=self._read_lines, daemon=True, name=f"out-{self.session}").start()
        threading.Thread(target=self._drain_errors, daemon=True, name=f"err-{self.session}").start()

    def alive(self) -> bool:
        return self.proc is not None and self.proc.poll() is None

    def _read_lines(self) -> None:
        assert self.proc is not None and self.proc.stdout is not None
        try:
            for line in self.proc.stdout:
                if self._closed.is_set():
                    break
                self.lines.put(line)
        except (OSError, ValueError):
            pass
        self.lines.put(None)

    def _drain_errors(self) -> None:
        assert self.proc is not None and self.proc.stderr is not None
        try:
            for _line in self.proc.stderr:
                if self._closed.is_set():
                    break
        except (OSError, ValueError):
            pass

    def stop(self, timeout: float = 5.0) -> None:
        self._closed.set()
        if self.server is not None:
            try:
                self.server.shutdown()
                self.server.server_close()
            except OSError:
                pass
            self.server = None
        if self.proc is not None:
            proc = self.proc
            self.proc = None
            if proc.poll() is None:
                try:
                    if proc.stdin is not None:
                        proc.stdin.close()
                except OSError:
                    pass
                try:
                    proc.terminate()
                    proc.wait(timeout=timeout)
                except (OSError, subprocess.TimeoutExpired):
                    _kill_tree(proc)
        if self._config_path is not None:
            try:
                self._config_path.unlink(missing_ok=True)
            except OSError:
                pass
            self._config_path = None

    def turn(self, text: str, timeout: float) -> ResidentAnswer:
        if not self.alive() or self.proc is None or self.proc.stdin is None:
            return ResidentAnswer(False, native=self.native, detail="the conversation's process is not running")
        self._saw_partial_delta = False
        message = {
            "type": "user",
            "uuid": uuid.uuid4().hex,
            "message": {"role": "user", "content": [{"type": "text", "text": text}]},
        }
        try:
            self.proc.stdin.write(json.dumps(message, ensure_ascii=False) + "\n")
            self.proc.stdin.flush()
        except (OSError, ValueError):
            self.stop()
            return ResidentAnswer(False, native=self.native, detail="the conversation's process is not taking input")

        deadline = time.monotonic() + timeout
        while True:
            if time.monotonic() > deadline:
                self.stop()
                return ResidentAnswer(False, native=self.native, detail=f"the turn did not finish in {int(timeout)} seconds")
            try:
                line = self.lines.get(timeout=0.5)
            except queue.Empty:
                if not self.alive() and self.lines.empty():
                    self.stop()
                    return ResidentAnswer(False, native=self.native, detail="the conversation's process exited")
                continue
            if line is None:
                self.stop()
                return ResidentAnswer(False, native=self.native, detail="the conversation's process exited")
            done = self._handle_line(line.rstrip("\n"))
            if done is not None:
                return done

    def _handle_line(self, line: str) -> ResidentAnswer | None:
        try:
            event = json.loads(line)
        except ValueError:
            return None
        if not isinstance(event, dict):
            return None
        kind = event.get("type")
        if kind == "system" and event.get("subtype") == "init":
            if isinstance(event.get("session_id"), str) and event["session_id"]:
                self.native = event["session_id"]
            return None
        if kind == "stream_event":
            inner = event.get("event")
            if isinstance(inner, dict) and inner.get("type") == "content_block_delta":
                delta = inner.get("delta")
                if isinstance(delta, dict) and delta.get("type") == "text_delta":
                    txt = delta.get("text")
                    if isinstance(txt, str) and txt:
                        self._saw_partial_delta = True
                        self.emit(txt)
            return None
        if kind == "assistant":
            blocks = (event.get("message") or {}).get("content") or []
            for block in blocks:
                if not isinstance(block, dict):
                    continue
                if block.get("type") == "text" and isinstance(block.get("text"), str):
                    if not self._saw_partial_delta and block["text"]:
                        self.emit(block["text"])
                elif block.get("type") == "tool_use":
                    self.tool_line(_tool_summary(str(block.get("name") or "tool"), block.get("input")))
            self._saw_partial_delta = False
            return None
        if kind == "result":
            ok = not event.get("is_error") and event.get("subtype") not in ("error_during_execution", "error")
            if isinstance(event.get("session_id"), str) and event["session_id"]:
                self.native = event["session_id"]
            detail = ""
            if not ok:
                detail = str(event.get("result") or event.get("error") or event.get("subtype") or "the turn failed")
            return ResidentAnswer(ok, native=self.native, detail=detail[:600])
        return None
