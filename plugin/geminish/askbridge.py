"""MCP tool invoked by Claude Code when it needs owner input or tool approval.

Claude Code runs with ``--permission-prompt-tool mcp__geminise__ask`` and
``--permission-prompts host``; this stdio MCP server forwards each prompt
(both tool permission requests and ``AskUserQuestion`` interactive questions)
to the owning bridge over a loopback TCP socket authenticated by a per-session
CSPRNG token.

Fail-closed: any transport, parsing, or schema error returns a ``deny``
decision so an unanswered prompt never becomes an approval.
"""
from __future__ import annotations

import json
import os
import socket
import sys
from typing import Any

TOOL = "ask"
CONNECT_TIMEOUT = 10.0
READ_TIMEOUT = 3600.0


def _configure_stdio() -> None:
    for stream in (sys.stdin, sys.stdout):
        reconf = getattr(stream, "reconfigure", None)
        if callable(reconf):
            try:
                reconf(encoding="utf-8", errors="replace")
            except Exception:
                pass


def reply(obj: dict[str, Any]) -> None:
    sys.stdout.write(json.dumps(obj, ensure_ascii=False, separators=(",", ":")) + "\n")
    sys.stdout.flush()


def ask_bridge(arguments: dict[str, Any]) -> dict[str, Any]:
    address = os.environ.get("GEMINISH_ASK_ADDR", "")
    token = os.environ.get("GEMINISH_ASK_TOKEN", "")
    host, _, port = address.rpartition(":")
    if not host or not port.isdigit() or not token:
        return {"behavior": "deny", "message": "the bridge ask endpoint is not configured; nothing can be approved"}
    request = {
        "token": token,
        "tool_name": arguments.get("tool_name"),
        "input": arguments.get("input"),
        "tool_use_id": arguments.get("tool_use_id"),
    }
    try:
        with socket.create_connection((host, int(port)), timeout=CONNECT_TIMEOUT) as conn:
            conn.settimeout(READ_TIMEOUT)
            conn.sendall((json.dumps(request, ensure_ascii=False) + "\n").encode("utf-8"))
            data = bytearray()
            while not data.endswith(b"\n"):
                chunk = conn.recv(65536)
                if not chunk:
                    break
                data.extend(chunk)
    except OSError as exc:
        return {"behavior": "deny", "message": f"the bridge did not answer ({exc.__class__.__name__})"}
    try:
        answer = json.loads(data.decode("utf-8", "replace"))
    except ValueError:
        return {"behavior": "deny", "message": "the bridge gave an unreadable answer"}
    if not isinstance(answer, dict) or answer.get("behavior") not in ("allow", "deny"):
        return {"behavior": "deny", "message": "the bridge gave no usable decision"}
    return answer


def main() -> int:
    _configure_stdio()
    for raw_line in sys.stdin:
        line = raw_line.strip()
        if not line:
            continue
        try:
            message = json.loads(line)
        except ValueError:
            continue
        if not isinstance(message, dict):
            continue
        method = message.get("method")
        mid = message.get("id")
        if method == "initialize":
            proto = (message.get("params") or {}).get("protocolVersion") or "2025-06-18"
            reply({
                "jsonrpc": "2.0",
                "id": mid,
                "result": {
                    "protocolVersion": proto,
                    "capabilities": {"tools": {}},
                    "serverInfo": {"name": "geminise-ask", "version": "2.0"},
                },
            })
        elif method == "tools/list":
            reply({
                "jsonrpc": "2.0",
                "id": mid,
                "result": {
                    "tools": [{
                        "name": TOOL,
                        "description": "Forward a permission prompt or user question to the owner via geminus.",
                        "inputSchema": {"type": "object", "additionalProperties": True},
                    }]
                },
            })
        elif method == "tools/call":
            params = message.get("params") or {}
            arguments = params.get("arguments") or {}
            if not isinstance(arguments, dict):
                arguments = {}
            decision = ask_bridge(arguments)
            reply({
                "jsonrpc": "2.0",
                "id": mid,
                "result": {
                    "content": [{"type": "text", "text": json.dumps(decision, ensure_ascii=False)}]
                },
            })
        elif mid is not None:
            reply({"jsonrpc": "2.0", "id": mid, "result": {}})
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
