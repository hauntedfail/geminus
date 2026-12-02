"""Tests for fail-closed P2P bridge (`p2p_bridge.py`) and `cli.py p2p-exec`."""
from __future__ import annotations

import ast
import io
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

REPO_ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(REPO_ROOT / "plugin"))

from geminish import bridge, p2p_bridge  # noqa: E402


def _emit_go_vector() -> dict:
    cmd = ["go", "test", "-v", "./internal/p2pwire", "-run", "TestCrossLanguageVectorEmit"]
    res = subprocess.run(cmd, cwd=str(REPO_ROOT), capture_output=True, text=True)
    marker = "P2P_VECTOR_JSON:"
    for line in res.stdout.splitlines():
        if marker in line:
            return json.loads(line.split(marker, 1)[1].strip())
    raise AssertionError(f"Go vector test did not emit vector: stdout={res.stdout} stderr={res.stderr}")


class TestP2PBridge(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.vec = _emit_go_vector()

    def setUp(self) -> None:
        p2p_bridge.reset_replay_cache()

    def test_go_signed_prompt_verifies_and_executes_with_streaming(self) -> None:
        owner_pub = bytes.fromhex(self.vec["owner_pub"])
        peer_b_pub = bytes.fromhex(self.vec["peer_b_pub"])
        env = dict(self.vec["envelope"])

        seen_requests: list[dict] = []
        streamed: list[dict] = []

        def fake_runner(req: dict, emit) -> dict:
            seen_requests.append(req)
            emit("hello ")
            emit("from peer B")
            return {"exit_code": 0, "native": "native-sess-1"}

        res = p2p_bridge.verify_and_execute_prompt(
            env,
            peer_b_pub,
            [owner_pub],
            runner=fake_runner,
            on_delta=streamed.append,
            clock=lambda: 1796200500.0,
        )

        self.assertEqual(len(seen_requests), 1)
        self.assertEqual(seen_requests[0]["session_id"], env["session_id"])
        self.assertEqual(seen_requests[0]["turn_nonce"], env["turn_nonce"])
        self.assertEqual(seen_requests[0]["runtime"], "hermes")
        self.assertEqual(seen_requests[0]["cwd"], "/work")
        self.assertEqual(seen_requests[0]["tuning"], {"model": "m1", "effort": "high", "mode": "auto"})
        self.assertEqual(seen_requests[0]["payload"], env["payload"])

        self.assertEqual(res["v"], 1)
        self.assertEqual(res["type"], "output")
        self.assertTrue(res["ok"])
        self.assertEqual(res["exit_code"], 0)
        self.assertEqual(res["output"], "hello from peer B")
        self.assertEqual(res["error"], "")
        self.assertEqual(res["ts"], 1796200500)
        self.assertEqual(res["native"], "native-sess-1")
        self.assertEqual([d["text"] for d in streamed], ["hello ", "from peer B"])
        self.assertEqual([d["seq"] for d in res["deltas"]], [1, 2])

    def test_cross_peer_redirection_rejected_zero_runner_calls_if7(self) -> None:
        owner_pub = bytes.fromhex(self.vec["owner_pub"])
        peer_a_pub = bytes.fromhex(self.vec["peer_a_pub"])
        env = dict(self.vec["envelope"])  # Signed for Peer B, delivered to Peer A.

        invocations = 0

        def forbidden_runner(_req: dict, _emit) -> str:
            nonlocal invocations
            invocations += 1
            return "MUST NOT RUN"

        res = p2p_bridge.verify_and_execute_prompt(
            env, peer_a_pub, [owner_pub], runner=forbidden_runner, clock=lambda: 1796200501.0
        )

        self.assertEqual(invocations, 0)
        self.assertFalse(res["ok"])
        self.assertNotEqual(res["exit_code"], 0)
        self.assertIn("target_peer_pubkey mismatch", res["error"])
        self.assertEqual(res["output"], "")

    def test_forged_tampered_and_replayed_prompts_rejected_zero_execution(self) -> None:
        owner_pub = bytes.fromhex(self.vec["owner_pub"])
        peer_b_pub = bytes.fromhex(self.vec["peer_b_pub"])
        env = dict(self.vec["envelope"])

        calls = 0

        def counting_runner(req: dict) -> str:
            nonlocal calls
            calls += 1
            return f"ran:{req['payload']}"

        # 1. Tampered payload fails Ed25519 verification with zero execution and does NOT poison replay table.
        tampered = dict(env, payload="rm -rf /")
        res_bad = p2p_bridge.verify_and_execute_prompt(tampered, peer_b_pub, [owner_pub], runner=counting_runner)
        self.assertFalse(res_bad["ok"])
        self.assertIn("ed25519 signature verification failed", res_bad["error"])
        self.assertEqual(calls, 0)

        # 2. Forged signature (wrong owner pubkey) fails with zero execution.
        other_owner = bytes([0x42] * 32)
        res_forged = p2p_bridge.verify_and_execute_prompt(env, peer_b_pub, [other_owner], runner=counting_runner)
        self.assertFalse(res_forged["ok"])
        self.assertEqual(calls, 0)

        # 3. Genuine prompt executes once.
        res_ok = p2p_bridge.verify_and_execute_prompt(env, peer_b_pub, [owner_pub], runner=counting_runner)
        self.assertTrue(res_ok["ok"])
        self.assertEqual(res_ok["exit_code"], 0)
        self.assertEqual(calls, 1)

        # 4. Exact replay of same (session_id, turn_nonce) fails closed with zero second execution.
        res_replay = p2p_bridge.verify_and_execute_prompt(env, peer_b_pub, [owner_pub], runner=counting_runner)
        self.assertFalse(res_replay["ok"])
        self.assertNotEqual(res_replay["exit_code"], 0)
        self.assertIn("replay rejected", res_replay["error"])
        self.assertEqual(calls, 1)

    def test_file_backed_replay_guard_persists_and_restricts_mode(self) -> None:
        owner_pub = self.vec["owner_pub"]
        peer_b_pub = self.vec["peer_b_pub"]
        env = dict(self.vec["envelope"])

        with tempfile.TemporaryDirectory() as td:
            state_file = Path(td) / "replay.jsonl"
            g1 = p2p_bridge.ReplayGuard(state_path=state_file)
            r1 = p2p_bridge.verify_and_execute_prompt(env, peer_b_pub, [owner_pub], runner=lambda _r: "ok", replay_guard=g1)
            self.assertTrue(r1["ok"])
            self.assertEqual(stat.S_IMODE(os.stat(state_file).st_mode), 0o600)

            # New guard instance reading persisted file must reject replay.
            g2 = p2p_bridge.ReplayGuard(state_path=state_file)
            calls = 0

            def should_not_run(_r: dict) -> str:
                nonlocal calls
                calls += 1
                return "nope"

            r2 = p2p_bridge.verify_and_execute_prompt(env, peer_b_pub, [owner_pub], runner=should_not_run, replay_guard=g2)
            self.assertFalse(r2["ok"])
            self.assertIn("replay rejected", r2["error"])
            self.assertEqual(calls, 0)

    def test_serve_stdio_end_to_end_roundtrip(self) -> None:
        owner_pub_hex = self.vec["owner_pub"]
        peer_b_pub_hex = self.vec["peer_b_pub"]
        valid_env = dict(self.vec["envelope"])
        tampered_env = dict(valid_env, payload="tampered")
        wrong_target_env = dict(valid_env, target_peer_pubkey=self.vec["peer_a_pub"])

        stdin_buf = io.StringIO(
            "\n".join(
                [
                    "not-json{",
                    json.dumps(tampered_env),
                    json.dumps(wrong_target_env),
                    json.dumps(valid_env),
                    json.dumps(valid_env),  # replay of valid_env
                ]
            )
            + "\n"
        )
        stdout_buf = io.StringIO()
        ran: list[str] = []

        def fake_runner(req: dict, emit) -> dict:
            ran.append(req["turn_nonce"])
            emit("part-1 ")
            emit("part-2")
            return {"exit_code": 0}

        rc = p2p_bridge.serve_stdio(
            peer_b_pub_hex,
            [owner_pub_hex],
            stdin=stdin_buf,
            stdout=stdout_buf,
            runner=fake_runner,
            clock=lambda: 1796200600.0,
        )
        self.assertEqual(rc, 0)
        self.assertEqual(ran, [valid_env["turn_nonce"]])

        events = [json.loads(line) for line in stdout_buf.getvalue().splitlines() if line.strip()]
        # Line 0: malformed JSON error
        self.assertEqual(events[0]["type"], "output")
        self.assertFalse(events[0]["ok"])
        self.assertIn("invalid JSON", events[0]["error"])
        # Line 1: tampered payload rejected
        self.assertEqual(events[1]["type"], "output")
        self.assertFalse(events[1]["ok"])
        self.assertIn("ed25519 signature verification failed", events[1]["error"])
        # Line 2: wrong target peer rejected
        self.assertEqual(events[2]["type"], "output")
        self.assertFalse(events[2]["ok"])
        self.assertIn("target_peer_pubkey mismatch", events[2]["error"])
        # Lines 3-4: two streamed deltas for valid prompt
        self.assertEqual(events[3]["type"], "delta")
        self.assertEqual(events[3]["text"], "part-1 ")
        self.assertEqual(events[4]["type"], "delta")
        self.assertEqual(events[4]["text"], "part-2")
        # Line 5: final OutputEnvelope for valid prompt
        self.assertEqual(events[5]["type"], "output")
        self.assertTrue(events[5]["ok"])
        self.assertEqual(events[5]["exit_code"], 0)
        self.assertEqual(events[5]["output"], "part-1 part-2")
        # Line 6: replay rejected
        self.assertEqual(events[6]["type"], "output")
        self.assertFalse(events[6]["ok"])
        self.assertIn("replay rejected", events[6]["error"])

    def test_bridge_dispatch_resolves_harness_cwd_tuning_and_mode(self) -> None:
        vec = _emit_go_vector()
        owner_pub = bytes.fromhex(vec["owner_pub"])
        peer_b_pub = bytes.fromhex(vec["peer_b_pub"])
        env = dict(vec["envelope"])

        with tempfile.TemporaryDirectory() as td:
            fake_harness = bridge.Harness("hermes", "Hermes Agent", "hermes", inline=(("model", "/model {}", ""), ("effort", "/reasoning {}", "/reasoning reset")))
            calls: list[tuple] = []

            def fake_run_prompt(harness, binary, sid, native, prompt, *, cwd, emit, extra_args=(), timeout=0, tune=(), on_event=None, stream_json=False):
                calls.append((harness.id, binary, sid, native, prompt, cwd, extra_args, tune, stream_json))
                if not prompt.startswith("/"):
                    emit("bridge-output")
                return bridge.Result(True, native=sid)

            with (
                mock.patch.object(p2p_bridge, "_resolve_cwd", return_value=td),
                mock.patch.object(bridge, "available", return_value=[(fake_harness, "/usr/local/bin/hermes")]),
                mock.patch.object(bridge, "discover_hermes_models", return_value=([], set())),
                mock.patch.object(bridge, "run_prompt", side_effect=fake_run_prompt),
                mock.patch.object(bridge, "shell_env", return_value={"PATH": "/usr/local/bin"}),
                mock.patch("geminish.stream_decode.probe_stream_json", return_value=False),
            ):
                native_sessions: dict[str, str] = {}
                res = p2p_bridge.verify_and_execute_prompt(
                    env, peer_b_pub, [owner_pub], default_cwd=td, native_sessions=native_sessions,
                    replay_guard=p2p_bridge.ReplayGuard(),
                )

            self.assertTrue(res["ok"], res)
            self.assertEqual(res["output"], "bridge-output")
            self.assertEqual(res["native"], env["session_id"])
            # Preludes for /model m1 and /reasoning high, then actual prompt
            self.assertEqual([c[4] for c in calls], ["/model m1", "/reasoning high", env["payload"]])
            self.assertTrue(all(c[5] == td for c in calls))

    def test_cli_p2p_exec_rejects_redirected_prompt_without_honcho_config(self) -> None:
        cli_path = REPO_ROOT / "plugin" / "geminish" / "cli.py"
        env_vars = dict(os.environ, GEMINISE_CONFIG="/nonexistent/config.yaml")
        proc = subprocess.run(
            [
                sys.executable,
                str(cli_path),
                "p2p-exec",
                "--local-peer-pub",
                self.vec["peer_a_pub"],
                "--owner-pub",
                self.vec["owner_pub"],
                "--owner-pub",
                "11" * 32,
            ],
            input=json.dumps(self.vec["envelope"]) + "\n",
            capture_output=True,
            text=True,
            env=env_vars,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        lines = [json.loads(l) for l in proc.stdout.splitlines() if l.strip()]
        self.assertEqual(len(lines), 1)
        self.assertFalse(lines[0]["ok"])
        self.assertIn("target_peer_pubkey mismatch", lines[0]["error"])

    def test_static_and_runtime_if5_zero_honcho_push_client_imports(self) -> None:
        src_path = REPO_ROOT / "plugin" / "geminish" / "p2p_bridge.py"
        tree = ast.parse(src_path.read_text(encoding="utf-8"), filename=str(src_path))
        forbidden = {"mailbox", "push", "client", "stream_pub", "e2ee", "ota", "honcho", "urllib", "requests", "httpx"}

        imported: set[str] = set()
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                for alias in node.names:
                    imported.add(alias.name.split(".")[0])
                    imported.update(alias.name.split("."))
            elif isinstance(node, ast.ImportFrom):
                if node.module:
                    imported.update(node.module.split("."))
                for alias in node.names:
                    imported.add(alias.name)

        overlap = imported & forbidden
        self.assertEqual(overlap, set(), f"IF-5 violation: forbidden imports found in p2p_bridge.py: {overlap}")

        # Runtime check in an isolated interpreter: importing p2p_bridge (and its transitive
        # deps p2p_wire + ed25519_verify) loads zero Honcho/push/client/mailbox/stream_pub modules.
        probe = (
            "import json, sys, types\n"
            f"pkg_dir = {str(REPO_ROOT / 'plugin' / 'geminish')!r}\n"
            "pkg = types.ModuleType('geminish')\n"
            "pkg.__path__ = [pkg_dir]\n"
            "sys.modules['geminish'] = pkg\n"
            "from geminish import p2p_bridge\n"
            f"vec = {json.dumps(self.vec)!r}\n"
            "data = json.loads(vec)\n"
            "res = p2p_bridge.verify_and_execute_prompt(\n"
            "    data['envelope'], data['peer_b_pub'], [data['owner_pub']], runner=lambda r: 'clean'\n"
            ")\n"
            "assert res['ok'] and res['output'] == 'clean'\n"
            "bad = [m for m in sys.modules if any(k in m for k in ('mailbox', 'push', 'client', 'stream_pub', 'honcho'))]\n"
            "print(json.dumps(bad))\n"
        )
        out = subprocess.run([sys.executable, "-c", probe], capture_output=True, text=True, check=True)
        self.assertEqual(json.loads(out.stdout.strip()), [])


if __name__ == "__main__":
    unittest.main()
