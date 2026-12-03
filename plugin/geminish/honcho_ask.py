"""Honcho presence, role=ask/role=answer, and role=state exchange for interactive bridges."""
from __future__ import annotations

import logging
import time
from typing import Any, Callable

from .mailbox import MailboxError, sign, verify

log = logging.getLogger("geminish")


def _verify_human_sig(bridge: Any, author: str, content: str, label: str, ts: int, meta: dict) -> bool:
    ok, _err = bridge._verify_human_prompt(author, content, label, ts, meta)
    return ok


def owner_present(bridge: Any, sid: str, human: str) -> bool:
    """Return True when ``human`` holds a fresh, validly signed ``geminus_presence`` for ``sid``."""
    from .bridge import PRESENCE_FRESH, PRESENCE_KEY, presence_label

    try:
        peers = bridge.api.peers()
    except (MailboxError, AttributeError):
        return False
    rec = ((peers.get(human) or {}).get("metadata") or {}).get(PRESENCE_KEY)
    if not isinstance(rec, dict):
        return False
    if rec.get("session") != sid or type(rec.get("ts")) is not int:
        return False
    now = bridge._clock()
    if abs(now - rec["ts"]) > PRESENCE_FRESH:
        return False
    return _verify_human_sig(bridge, human, sid, presence_label(human, sid), rec["ts"], rec)


def post_state(bridge: Any, sid: str, turn: str, phase: str, detail: str = "") -> None:
    from .bridge import KIND, state_label

    content = f"{phase}: {detail}" if detail else phase
    ts = int(bridge._clock())
    meta: dict[str, Any] = {
        "v": 1,
        "role": "state",
        "turn": turn,
        "phase": phase,
        "detail": detail,
        "ts": ts,
        "sig": sign(bridge.cfg.secret, content, state_label(sid, turn, phase), ts),
    }
    try:
        bridge.api.post(sid, bridge.cfg.me, content, {KIND: meta})
    except MailboxError as exc:
        log.warning("geminus: state %s of %s not posted: %s", phase, sid, exc)


def post_ask(bridge: Any, sid: str, turn: str, ask_payload: dict[str, Any]) -> None:
    from .bridge import KIND, ask_label, ask_question_label, questions_digest

    req_id = str(ask_payload.get("request_id") or "")
    ask_kind = str(ask_payload.get("kind") or "permission").strip().lower()
    tool = str(ask_payload.get("tool") or "")
    question = str(ask_payload.get("question") or "")
    detail = str(ask_payload.get("detail") or "")
    choices = list(ask_payload.get("choices") or ())
    questions: list[dict[str, Any]] = [q for q in (ask_payload.get("questions") or ()) if isinstance(q, dict)]
    allow_free = bool(ask_payload.get("allow_free_text"))
    deadline = int(ask_payload.get("deadline") or 0)
    ts = int(bridge._clock())

    choices_str = ",".join(str(c) for c in choices)
    if ask_kind == "question" or questions:
        q_dig = questions_digest(questions)
        label = ask_question_label(sid, turn, req_id, question, choices_str, ask_kind, q_dig)
    else:
        if not choices_str:
            choices_str = "allow,deny"
        label = ask_label(sid, turn, req_id, question, choices_str)

    meta: dict[str, Any] = {
        "v": 1,
        "role": "ask",
        "turn": turn,
        "request": req_id,
        "tool": tool,
        "detail": detail,
        "deadline": deadline,
        "ts": ts,
        "sig": sign(bridge.cfg.secret, question, label, ts),
    }
    if choices:
        meta["choices"] = choices
    if ask_kind == "question" or questions:
        meta["ask_kind"] = "question"
        if questions:
            meta["questions"] = questions
        if allow_free:
            meta["allow_free_text"] = True

    bridge.api.post(sid, bridge.cfg.me, question, {KIND: meta})


def find_answer(bridge: Any, sid: str, turn: str, req_id: str, human: str, ask_payload: dict[str, Any]) -> str | None:
    from .bridge import KIND, answer_label

    try:
        messages = bridge.api.messages(sid)
    except MailboxError:
        return None
    ask_kind = str(ask_payload.get("kind") or "permission").strip().lower()
    offered = list(ask_payload.get("choices") or ("allow", "deny"))
    for msg in reversed(messages):
        meta = (msg.get("metadata") or {}).get(KIND)
        if not isinstance(meta, dict) or meta.get("role") != "answer":
            continue
        if msg.get("peer_id") != human or meta.get("turn") != turn or meta.get("request") != req_id:
            continue
        ts = meta.get("ts")
        content = msg.get("content")
        if type(ts) is not int or not isinstance(content, str) or not content.strip():
            continue
        if not _verify_human_sig(bridge, human, content, answer_label(sid, turn, req_id, human), ts, meta):
            continue
        if ask_kind == "question":
            return content
        if content in offered:
            return content
    return None


def wait_honcho_answer(
    bridge: Any,
    sid: str,
    turn: str,
    human: str,
    ask_payload: dict[str, Any],
    *,
    poll_interval: float = 1.0,
) -> str:
    """Post ``role=ask`` when the owner is attached, wait for a signed ``role=answer``, fail closed on timeout."""
    req_id = str(ask_payload.get("request_id") or "")
    deadline_ts = float(ask_payload.get("deadline") or (bridge._clock() + bridge.ask_deadline_seconds))
    posted = False
    waited_notice = False

    while bridge._clock() < deadline_ts:
        if not posted:
            if owner_present(bridge, sid, human):
                post_ask(bridge, sid, turn, ask_payload)
                posted = True
            elif not waited_notice:
                post_state(bridge, sid, turn, "waiting", "the program is asking; nobody is attached, so the question is held")
                waited_notice = True
        if posted:
            ans = find_answer(bridge, sid, turn, req_id, human, ask_payload)
            if ans is not None:
                post_state(bridge, sid, turn, "answered")
                return ans
        bridge._sleep(poll_interval)

    post_state(bridge, sid, turn, "timeout", f"no answer in {int(bridge.ask_deadline_seconds)} seconds")
    return "deny"
