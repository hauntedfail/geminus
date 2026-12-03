"""Tests for interactive agent questions (AskUserQuestion), tool permissions,
Resident Claude driver, P2P bidirectional ask/answer, and Honcho ask parity.
"""
from __future__ import annotations

import json
import os
import queue
import sys
import threading
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))

from geminish import askbridge, bridge, honcho_ask, p2p_bridge, p2p_wire, resident
from geminish.mailbox import sign as hmac_sign


class _PipeStream:
    def __init__(self) -> None:
        self._q: queue.Queue[str | None] = queue.Queue()

    def push(self, obj: dict) -> None:
        self._q.put(json.dumps(obj, ensure_ascii=False) + "\n")

    def close(self) -> None:
        self._q.put(None)

    def __iter__(self):
        while True:
            item = self._q.get()
            if item is None:
                return
            yield item


class _CaptureStream:
    def __init__(self) -> None:
        self._q: queue.Queue[dict] = queue.Queue()
        self.events: list[dict] = []

    def write(self, data: str) -> int:
        for line in data.splitlines():
            line = line.strip()
            if not line:
                continue
            obj = json.loads(line)
            self.events.append(obj)
            self._q.put(obj)
        return len(data)

    def flush(self) -> None:
        pass

    def next_event(self, timeout: float = 5.0) -> dict:
        return self._q.get(timeout=timeout)


class AgentQuestionTests(unittest.TestCase):
    def test_host_default_mode_omits_permission_mode_flag(self) -> None:
        self.assertIsNone(resident.permission_mode_arg(""))
        self.assertIsNone(resident.permission_mode_arg("auto"))
        self.assertEqual(resident.permission_mode_arg("read-only"), "plan")
        self.assertEqual(resident.permission_mode_arg("accept-edits"), "acceptEdits")
        self.assertEqual(resident.permission_mode_arg("bypass"), "bypassPermissions")
        self.assertEqual(resident.permission_mode_arg("manual"), "default")

    def test_ask_user_question_payload_and_updated_input_answers(self) -> None:
        tool_input = {
            "questions": [
                {
                    "header": "Transport",
                    "question": "Which transport should be default?",
                    "options": [
                        {"label": "P2P", "description": "Direct encrypted P2P"},
                        {"label": "Honcho", "description": "Legacy mailbox"},
                    ],
                    "multiSelect": False,
                },
                {
                    "header": "Extras",
                    "question": "Which features do you want?",
                    "options": [
                        {"label": "AskUI", "description": "Interactive questions"},
                        {"label": "Notify", "description": "Terminal notifications"},
                    ],
                    "multiSelect": True,
                },
            ]
        }
        payload = resident.build_ask_payload("AskUserQuestion", tool_input, request_id="ask-1", deadline=9999)
        self.assertEqual(payload["kind"], "question")
        self.assertTrue(payload["allow_free_text"])
        self.assertEqual(len(payload["questions"]), 2)
        self.assertFalse(payload["questions"][0]["multi_select"])
        self.assertTrue(payload["questions"][1]["multi_select"])

        answer_json = json.dumps({
            "answers": {
                "Which transport should be default?": "P2P",
                "Which features do you want?": "AskUI, Notify",
            },
            "cancelled": False,
        })
        decision, save_session = resident.decision_from_answer(payload, tool_input, answer_json)
        self.assertFalse(save_session)
        self.assertEqual(decision["behavior"], "allow")
        self.assertEqual(decision["updatedInput"]["answers"]["Which transport should be default?"], "P2P")
        self.assertEqual(decision["updatedInput"]["answers"]["Which features do you want?"], "AskUI, Notify")

        cancel_decision, _ = resident.decision_from_answer(payload, tool_input, json.dumps({"cancelled": True}))
        self.assertEqual(cancel_decision["behavior"], "deny")

    def test_permission_prompt_and_session_allow_caching(self) -> None:
        calls: list[dict] = []

        def fake_ask(payload: dict) -> str:
            calls.append(payload)
            return "allow_session"

        res = resident.Resident(binary="claude", session="s1", cwd=".", ask=fake_ask, emit=lambda _t: None)
        d1 = res._handle_mcp_ask("Bash", {"command": "git status"})
        self.assertEqual(d1["behavior"], "allow")
        self.assertEqual(len(calls), 1)
        self.assertEqual(calls[0]["kind"], "permission")
        self.assertIn("git status", calls[0]["detail"])

        d2 = res._handle_mcp_ask("Bash", {"command": "git status"})
        self.assertEqual(d2["behavior"], "allow")
        self.assertEqual(len(calls), 1)

        d3 = res._handle_mcp_ask("Bash", {"command": "rm -rf /tmp/x"})
        self.assertEqual(d3["behavior"], "allow")
        self.assertEqual(len(calls), 2)

    def test_askbridge_roundtrip_and_fail_closed(self) -> None:
        with mock.patch.dict(os.environ, {}, clear=True):
            denied = askbridge.ask_bridge({"tool_name": "Bash", "input": {"command": "ls"}})
            self.assertEqual(denied["behavior"], "deny")

        srv = resident.AskServer(
            resident.AskHandler,
            "tok-secret-1",
            lambda tool, inp: {"behavior": "allow", "updatedInput": {**(inp if isinstance(inp, dict) else {}), "answers": {"Q?": "Yes"}}},
        )
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        try:
            with mock.patch.dict(os.environ, {
                "GEMINISH_ASK_ADDR": srv.address_line,
                "GEMINISH_ASK_TOKEN": "tok-secret-1",
            }):
                ans = askbridge.ask_bridge({"tool_name": "AskUserQuestion", "input": {"questions": [{"question": "Q?"}]}})
                self.assertEqual(ans["behavior"], "allow")
                self.assertEqual(ans["updatedInput"]["answers"]["Q?"], "Yes")

            with mock.patch.dict(os.environ, {
                "GEMINISH_ASK_ADDR": srv.address_line,
                "GEMINISH_ASK_TOKEN": "wrong-token",
            }):
                bad = askbridge.ask_bridge({"tool_name": "Bash", "input": {"command": "ls"}})
                self.assertEqual(bad["behavior"], "deny")
        finally:
            srv.shutdown()
            srv.server_close()

    def test_honcho_ask_presence_and_question_roundtrip(self) -> None:
        secret = b"0123456789abcdef0123456789abcdef"
        sid = "geminus-chrome-test"
        turn = "turn-1"
        human = "h1karu"
        now = 1_700_000_000

        posted_msgs: list[dict] = []
        present = {"attached": False}

        class _FakeApi:
            def peers(self):
                if not present["attached"]:
                    return {human: {"id": human, "metadata": {}}}
                ts = now
                sig = hmac_sign(secret, sid, bridge.presence_label(human, sid), ts)
                return {human: {"id": human, "metadata": {bridge.PRESENCE_KEY: {"v": 1, "session": sid, "ts": ts, "sig": sig}}}}

            def post(self, session, peer, content, metadata):
                msg = {"id": f"m-{len(posted_msgs)+1}", "peer_id": peer, "content": content, "metadata": metadata}
                posted_msgs.append(msg)
                return msg

            def messages(self, session):
                return list(posted_msgs)

        class _FakeCfg:
            me = "chrome"
            human_pubkeys: dict[str, str] = {}
            geminus = {"ask_deadline_seconds": 30, "human_auth": "dual"}

            def __init__(self, sec: bytes) -> None:
                self.secret = sec

        br = bridge.Bridge(_FakeCfg(secret), store=mock.MagicMock(), api=_FakeApi(), clock=lambda: float(now), sleep=lambda _s: None)  # type: ignore[arg-type]

        ask_payload = resident.build_ask_payload(
            "AskUserQuestion",
            {"questions": [{"id": "q0", "header": "Color", "question": "Favorite color?", "options": [{"label": "Blue-Green"}]}]},
            request_id="req-q1",
            deadline=now + 30,
        )

        step = {"n": 0}
        answer_text = json.dumps({"answers": {"Favorite color?": "Blue-Green"}, "cancelled": False})

        def fake_sleep(_s: float) -> None:
            step["n"] += 1
            if step["n"] == 1:
                present["attached"] = True
            elif step["n"] == 2:
                sig = hmac_sign(secret, answer_text, bridge.answer_label(sid, turn, "req-q1", human), now)
                posted_msgs.append({
                    "id": "ans-1",
                    "peer_id": human,
                    "content": answer_text,
                    "metadata": {bridge.KIND: {"v": 1, "role": "answer", "turn": turn, "request": "req-q1", "ts": now, "sig": sig}},
                })

        br._sleep = fake_sleep
        got = honcho_ask.wait_honcho_answer(br, sid, turn, human, ask_payload, poll_interval=0.01)
        self.assertEqual(got, answer_text)
        roles = [(m["metadata"][bridge.KIND]["role"], m["metadata"][bridge.KIND].get("phase")) for m in posted_msgs]
        self.assertIn(("state", "waiting"), roles)
        self.assertIn(("ask", None), roles)
        self.assertIn(("state", "answered"), roles)
        ask_msg = next(m for m in posted_msgs if m["metadata"][bridge.KIND]["role"] == "ask")
        self.assertEqual(ask_msg["metadata"][bridge.KIND]["ask_kind"], "question")
        self.assertEqual(len(ask_msg["metadata"][bridge.KIND]["questions"]), 1)

    def test_p2p_bridge_bidirectional_ask_and_target_binding(self) -> None:
        local_pub = bytes.fromhex("11" * 32)
        owner_pub = bytes.fromhex("22" * 32)
        other_pub = bytes.fromhex("33" * 32)

        ok, reason = p2p_wire.verify_answer_for_target(
            {
                "v": 1,
                "target_peer_pubkey": other_pub.hex(),
                "session_id": "s1",
                "turn_nonce": "n1",
                "request_id": "r1",
                "decision": "allow",
                "ts": 100,
                "owner_sig": "00" * 64,
            },
            local_pub,
            [owner_pub],
        )
        self.assertFalse(ok)
        self.assertIn("target_peer_pubkey mismatch", reason)

        inp = _PipeStream()
        out = _CaptureStream()

        def interactive_runner(req, emit, ask):
            emit("thinking...")
            perm = ask({
                "request_id": "req-perm",
                "kind": "permission",
                "tool": "Bash",
                "question": "Run echo hi?",
                "detail": "echo hi",
                "choices": ["allow", "deny"],
            })
            ans = ask({
                "request_id": "req-q",
                "kind": "question",
                "tool": "AskUserQuestion",
                "question": "Pick mode?",
                "questions": [{"id": "q0", "header": "Mode", "question": "Pick mode?", "options": [{"label": "Fast"}], "allow_other": True}],
                "allow_free_text": True,
            })
            return {"ok": True, "output": f"perm={perm};ans={ans}"}

        def driver():
            while True:
                ev = out.next_event(timeout=5.0)
                if ev.get("type") == "ask" and ev.get("request_id") == "req-perm":
                    inp.push({
                        "type": "answer",
                        "envelope": {
                            "v": 1, "target_peer_pubkey": local_pub.hex(),
                            "session_id": "s1", "turn_nonce": "n1",
                            "request_id": "req-perm", "decision": "allow", "ts": 101,
                            "owner_sig": "aa" * 64,
                        },
                    })
                elif ev.get("type") == "ask" and ev.get("request_id") == "req-q":
                    inp.push({
                        "type": "answer",
                        "envelope": {
                            "v": 1, "target_peer_pubkey": local_pub.hex(),
                            "session_id": "s1", "turn_nonce": "n1",
                            "request_id": "req-q",
                            "decision": json.dumps({"answers": {"Pick mode?": "Fast"}, "cancelled": False}),
                            "ts": 102,
                            "owner_sig": "bb" * 64,
                        },
                    })
                elif ev.get("type") == "output":
                    inp.close()
                    return

        with mock.patch.object(p2p_bridge, "verify_prompt_for_target", return_value=(True, "")), \
             mock.patch.object(p2p_bridge, "verify_answer_for_target", return_value=(True, "")):
            inp.push({
                "v": 1, "target_peer_pubkey": local_pub.hex(),
                "session_id": "s1", "turn_nonce": "n1",
                "runtime": "claude", "cwd": ".", "payload": "go", "ts": 100,
                "owner_sig": "00" * 64,
            })
            t = threading.Thread(target=driver, daemon=True)
            t.start()
            rc = p2p_bridge.serve_stdio(local_pub, [owner_pub], stdin=inp, stdout=out, runner=interactive_runner)  # type: ignore[arg-type]
            t.join(timeout=5.0)
        self.assertEqual(rc, 0)
        final = [e for e in out.events if e.get("type") == "output"][-1]
        self.assertTrue(final["ok"])
        self.assertIn("perm=allow", final["output"])
        self.assertIn('"Pick mode?": "Fast"', final["output"])


if __name__ == "__main__":
    unittest.main()
