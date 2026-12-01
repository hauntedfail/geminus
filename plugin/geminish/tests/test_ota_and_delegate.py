"""Unit tests for geminish OTA updates and owner-delegated cross-device execution."""
from __future__ import annotations

import dataclasses
import hashlib
import io
import json
from pathlib import Path
import sys
import tarfile
import tempfile
import time
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))

from geminish import bridge, client, config, ota, policy, protocol  # noqa: E402
from geminish.config import Config, ConfigError  # noqa: E402
from geminish.store import Store  # noqa: E402


class _FakeMailbox:
    def __init__(self):
        self.messages: list[dict] = []
        self._seq = 0

    def post(self, peer_id: str, content: str, metadata: dict) -> dict:
        self._seq += 1
        item = {"id": f"h-{self._seq}", "peer_id": peer_id, "content": content, "metadata": metadata}
        self.messages.append(item)
        return item

    def recent(self, *, page: int = 1, size: int = 50) -> list[dict]:
        if page != 1:
            return []
        return list(reversed(self.messages))

    def peer_metadata(self, timeout=None) -> dict:
        return {}


def _make_cfg(me: str, tmp: Path, secret: bytes) -> Config:
    members = policy.Membership((
        policy.Member("h1karu", "human"),
        policy.Member("chrome", "agent"),
        policy.Member("sibyl", "agent"),
        policy.Member("mirai", "agent"),
    ))
    return Config(
        me=me,
        membership=members,
        session="geminise-main",
        base_url="https://honcho.haunted.fail",
        api_key="test",
        workspace="sibyl",
        secret=secret,
        state_dir=tmp / me,
        hermes_bin="/usr/bin/true",
        push=False,
    )


class TestOTA(unittest.TestCase):
    def test_version_compare(self):
        self.assertTrue(ota.is_newer("0.8.0", "0.9.0"))
        self.assertTrue(ota.is_newer("0.9.0-dev", "0.9.0"))
        self.assertFalse(ota.is_newer("0.9.0", "0.9.0"))
        self.assertFalse(ota.is_newer("0.10.0", "0.9.0"))

    def test_safe_extract_and_install(self):
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w:gz") as tf:
            for name, body in (
                ("geminish/plugin.yaml", "name: geminish\nversion: 0.9.0\n"),
                ("geminish/__init__.py", '__version__ = "0.9.0"\n'),
                ("geminish/cli.py", "#!/usr/bin/env python3\n"),
            ):
                data = body.encode("utf-8")
                info = tarfile.TarInfo(name)
                info.size = len(data)
                tf.addfile(info, io.BytesIO(data))
        archive = buf.getvalue()

        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            extracted = ota._safe_extract_bundle(archive, root / "stage", "0.9.0")
            self.assertTrue((extracted / "plugin.yaml").is_file())

            target = root / "plugins" / "geminish"
            target.mkdir(parents=True)
            (target / "old.py").write_text("old", encoding="utf-8")
            backup = ota._install_extracted(extracted, target, "0.8.0")
            self.assertTrue((backup / "old.py").is_file())
            self.assertTrue((target / "__init__.py").is_file())
            self.assertFalse((target / "old.py").exists())

    def test_safe_extract_rejects_traversal(self):
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w:gz") as tf:
            info = tarfile.TarInfo("geminish/../evil.py")
            data = b"evil"
            info.size = len(data)
            tf.addfile(info, io.BytesIO(data))
        with tempfile.TemporaryDirectory() as td:
            with self.assertRaises(ota.OTAError):
                ota._safe_extract_bundle(buf.getvalue(), Path(td), "0.9.0")


class TestDelegate(unittest.TestCase):
    def test_delegate_roundtrip_and_blocks_peer_escalation(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            chrome_cfg = _make_cfg("chrome", root, secret)
            mirai_cfg = _make_cfg("mirai", root, secret)
            chrome_cfg.state_dir.mkdir(parents=True)
            mirai_cfg.state_dir.mkdir(parents=True)
            chrome_store = Store(chrome_cfg.store_path)
            mirai_store = Store(mirai_cfg.store_path)
            mb = _FakeMailbox()

            # Baseline both stores.
            client.sync(chrome_cfg, chrome_store, mb)
            client.sync(mirai_cfg, mirai_store, mb)

            # Peer-woken turn MUST NOT be allowed to initiate a delegated task.
            with self.assertRaises(client.SendError):
                client.send(chrome_cfg, chrome_store, mb, "do stuff", to="mirai",
                            kind=client.DELEGATE_KIND, provenance="agent_reply", delegate=True)

            # Human-initiated turn sends delegated task.
            sent = client.send(chrome_cfg, chrome_store, mb, "check hostname", to="mirai",
                               kind=client.DELEGATE_KIND, stage="decided", expects_reply="requested",
                               notify="mention", provenance="initiated", delegate=True)
            self.assertTrue(sent["ok"])
            self.assertTrue(sent["delegated"])
            ref = sent["ref"]

            # Mirai ingests and sees Wake(delegated=True).
            wakes = client.sync(mirai_cfg, mirai_store, mb)
            self.assertEqual(len(wakes), 1)
            self.assertTrue(wakes[0].delegated)
            prompt = client.wake_prompt(mirai_cfg, wakes[0].envelope, delegated=True)
            self.assertIn("owner-delegated instruction from h1karu", prompt)

            # Mirai executes and automatically returns delegate_result.
            ok, detail = client.run_delegated_turn(
                mirai_cfg, mirai_store, mb, wakes[0],
                executor=lambda _cfg, _w: (True, "turn completed", "MIRAI_HOST_OK"),
            )
            self.assertTrue(ok)
            self.assertEqual(detail, "turn completed")

            # Chrome receives delegate_result in its inbox on the same ref.
            client.sync(chrome_cfg, chrome_store, mb, inline=True)
            inbox = chrome_store.take_inbox(ref=ref)
            self.assertEqual(len(inbox), 1)
            env = protocol.parse(inbox[0]["wire"])
            self.assertEqual(dict(env.metadata)["kind"], client.DELEGATE_RESULT_KIND)
            payload = json.loads(env.text)
            self.assertTrue(payload["ok"])
            self.assertEqual(payload["output"], "MIRAI_HOST_OK")


class TestHumanPubkeys(unittest.TestCase):
    def test_parse_single_and_multiple_pubkeys(self):
        k1 = "11" * 32
        k2 = "22" * 32
        single = config._human_pubkeys({"h1karu": k1})
        self.assertEqual(single["h1karu"], (bytes.fromhex(k1),))
        multi = config._human_pubkeys({"h1karu": [k1, k2]})
        self.assertEqual(multi["h1karu"], (bytes.fromhex(k1), bytes.fromhex(k2)))
        with self.assertRaises(ConfigError):
            config._human_pubkeys({"h1karu": []})
        with self.assertRaises(ConfigError):
            config._human_pubkeys({"h1karu": ["short"]})

    def test_bridge_verifies_any_configured_pubkey(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        k1 = bytes([0x11] * 32)
        k2 = bytes([0x22] * 32)
        with tempfile.TemporaryDirectory() as td:
            cfg = dataclasses.replace(_make_cfg("mirai", Path(td), secret), human_pubkeys={"h1karu": (k1, k2)})
            cfg.state_dir.mkdir(parents=True)
            b = bridge.Bridge(cfg, Store(cfg.store_path), _FakeMailbox())  # type: ignore[arg-type]
            orig = bridge.verify_human_ed25519
            try:
                bridge.verify_human_ed25519 = lambda pub, _c, _l, _t, sig: pub == k2 and sig == "ok-sig"
                ok, err = b._verify_human_prompt("h1karu", "hi", "lbl", 123, {"sig_alg": "ed25519", "sig": "ok-sig"})
                self.assertTrue(ok, err)
                ok2, _ = b._verify_human_prompt("h1karu", "hi", "lbl", 123, {"sig_alg": "ed25519", "sig": "bad-sig"})
                self.assertFalse(ok2)
            finally:
                bridge.verify_human_ed25519 = orig


class TestBridgeModelDiscovery(unittest.TestCase):
    def test_split_hermes_provider_and_preludes(self):
        providers = {"sibyl", "magpie", "custom:near-ai", "openai-codex"}
        self.assertEqual(bridge.split_hermes_provider("sibyl:group/lvmh", providers), ("sibyl", "group/lvmh"))
        self.assertEqual(
            bridge.split_hermes_provider("custom:near-ai:deepseek-ai/DeepSeek-V4", providers),
            ("custom:near-ai", "deepseek-ai/DeepSeek-V4"),
        )
        # Colon in a model tag (not a known provider) stays untouched.
        self.assertEqual(bridge.split_hermes_provider("llama3:8b", providers), ("", "llama3:8b"))
        self.assertEqual(bridge.split_hermes_provider("group/lvmh", providers), ("", "group/lvmh"))

        hermes = next(h for h in bridge.HARNESSES if h.id == "hermes")
        self.assertEqual(
            hermes.preludes({"model": "sibyl:group/miumiu", "effort": ""}, {}, hermes_providers=providers),
            [("model", "/model group/miumiu --provider sibyl")],
        )
        self.assertEqual(
            hermes.preludes({"model": "custom:near-ai:z-ai/glm", "effort": ""}, {}, hermes_providers=providers),
            [("model", "/model z-ai/glm --provider custom:near-ai")],
        )
        self.assertEqual(
            hermes.preludes({"model": "group/lvmh", "effort": ""}, {}, hermes_providers=providers),
            [("model", "/model group/lvmh")],
        )

    def test_format_inventory_models_prioritizes_current_and_default(self):
        data = {
            "default_provider": "sibyl",
            "default_model": "group/lvmh",
            "providers": [
                {"slug": "openai-codex", "is_current": False, "is_user_defined": False, "models": ["gpt-6.2-astra"], "aliases": []},
                {"slug": "magpie", "is_current": False, "is_user_defined": True, "models": ["group/vvx"], "aliases": ["custom:magpie"]},
                {"slug": "sibyl", "is_current": True, "is_user_defined": True, "models": ["group/yvng", "group/lvmh", "bad model"], "aliases": ["custom:sibyl"]},
            ],
        }
        models, providers = bridge._format_inventory_models(data)
        self.assertEqual(models, ["sibyl:group/lvmh", "sibyl:group/yvng", "magpie:group/vvx", "openai-codex:gpt-6.2-astra"])
        self.assertIn("sibyl", providers)
        self.assertIn("custom:magpie", providers)

    def test_config_fallback_reads_providers_and_default(self):
        yaml_text = (
            "model:\n"
            "  default: group/lvmh\n"
            "  provider: sibyl\n"
            "providers:\n"
            "  sibyl:\n"
            "    default_model: group/yvng\n"
            "    models:\n"
            "      group/yvng:\n"
            "        context_length: 1000000\n"
            "      group/lvmh:\n"
            "        context_length: 1048576\n"
            "  magpie:\n"
            "    models:\n"
            "      - group/vvx\n"
        )
        with tempfile.TemporaryDirectory() as td:
            cfg_path = Path(td) / "config.yaml"
            cfg_path.write_text(yaml_text, encoding="utf-8")
            models, providers = bridge._discover_hermes_models_from_config(cfg_path)
        self.assertEqual(models[:3], ["sibyl:group/lvmh", "sibyl:group/yvng", "magpie:group/vvx"])
        self.assertEqual(providers, {"sibyl", "magpie"})

    def test_node_card_includes_models_without_breaking_sigs(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        hermes = next(h for h in bridge.HARNESSES if h.id == "hermes")
        card_without = bridge.node_card(secret, "chrome", [hermes], 1700000000.0, "/tmp")
        card_with = bridge.node_card(
            secret, "chrome", [hermes], 1700000000.0, "/tmp",
            models={"hermes": ["sibyl:group/lvmh", "sibyl:group/yvng"]},
        )
        self.assertEqual(card_with["sig"], card_without["sig"])
        self.assertEqual(card_with["options_sig"], card_without["options_sig"])
        self.assertEqual(card_with["cwd_sig"], card_without["cwd_sig"])
        self.assertEqual(card_with["caps_sig"], card_without["caps_sig"])
        self.assertEqual(card_with["harnesses"][0]["models"], ["sibyl:group/lvmh", "sibyl:group/yvng"])

    def test_node_card_signs_protocol_and_capabilities(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        hermes = next(h for h in bridge.HARNESSES if h.id == "hermes")
        card = bridge.node_card(secret, "chrome", [hermes], 1700000000.0, "/tmp")
        self.assertEqual(card["proto"], bridge.PROTOCOL_VERSION)
        self.assertTrue(card["bridge_version"])
        self.assertIn("ed25519", card["capabilities"])
        self.assertIn("model_menu", card["capabilities"])
        self.assertIn("multi_pubkey", card["capabilities"])
        self.assertTrue(
            bridge.verify(
                secret,
                bridge.caps_text(card["proto"], card["bridge_version"], card["capabilities"]),
                bridge.caps_label("chrome"),
                card["ts"],
                card["caps_sig"],
            )
        )


class TestBridgeResilience(unittest.TestCase):
    def test_serve_once_restores_pending_on_transient_read_error(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg("mirai", Path(td), secret)
            cfg.state_dir.mkdir(parents=True)
            store = Store(cfg.store_path)

            class _FlakyApi:
                def __init__(self):
                    self.meta_writes: list[dict] = []

                def set_session_metadata(self, sid, metadata):
                    self.meta_writes.append(metadata)

                def messages(self, sid):
                    raise bridge.MailboxError("Honcho POST answered HTTP 502")

            api = _FlakyApi()
            br = bridge.Bridge(cfg, store, api)
            session = {"id": "geminus-mirai-20261126-test", "metadata": {"kind": "geminus", "geminus": {"persona": "mirai", "pending": True}}}
            with self.assertRaises(bridge.MailboxError):
                br._serve_once(session)
            self.assertEqual(len(api.meta_writes), 2)
            self.assertFalse(api.meta_writes[0]["geminus"]["pending"])
            self.assertTrue(api.meta_writes[1]["geminus"]["pending"])

    def test_turn_records_failure_on_unexpected_runner_exception(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg("mirai", root, secret)
            cfg.state_dir.mkdir(parents=True)
            store = Store(cfg.store_path)

            class _FakeApi:
                def __init__(self):
                    self.posted: list[dict] = []
                    self.states: list[dict] = []

                def post(self, sid, peer, content, metadata):
                    rec = {"id": f"m-{len(self.posted)+1}", "peer_id": peer, "content": content, "metadata": metadata}
                    self.posted.append(rec)
                    return rec

                def set_message_metadata(self, sid, mid, metadata):
                    self.states.append(metadata)

            def _boom(*args, **kwargs):
                raise RuntimeError("synthetic crash")

            api = _FakeApi()
            br = bridge.Bridge(cfg, store, api, find=lambda _b, _c: "/bin/echo", run=_boom)
            sid = "geminus-mirai-20261126-boom"
            info = {"persona": "mirai", "human": "h1karu", "harness": "claude", "cwd": str(root)}
            msg = {"id": "p-1", "peer_id": "h1karu", "content": "hi", "metadata": {"geminus": {"role": "prompt", "nonce": "n1", "state": "queued"}}}
            br._turn(sid, info, msg, [msg])
            self.assertTrue(api.posted)
            last_out = api.posted[-1]
            self.assertFalse(last_out["metadata"]["geminus"]["ok"])
            self.assertTrue(last_out["metadata"]["geminus"]["final"])
            self.assertIn("synthetic crash", last_out["content"])
            self.assertEqual(api.states[-1]["geminus"]["state"], "failed")

    def test_kill_tree_calls_kill(self):
        killed = []

        class _Proc:
            pid = 999999

            def kill(self):
                killed.append(True)

        bridge._kill_tree(_Proc())
        self.assertEqual(killed, [True])

    def test_turn_retries_session_lock_when_zero_output_emitted(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg("mirai", root, secret)
            cfg.state_dir.mkdir(parents=True)
            store = Store(cfg.store_path)

            class _FakeApi:
                def __init__(self):
                    self.posted: list[dict] = []
                    self.states: list[dict] = []

                def post(self, sid, peer, content, metadata):
                    rec = {"id": f"m-{len(self.posted)+1}", "peer_id": peer, "content": content, "metadata": metadata}
                    self.posted.append(rec)
                    return rec

                def set_message_metadata(self, sid, mid, metadata):
                    self.states.append(metadata)

            calls = 0
            sleeps: list[float] = []

            def _flaky_run(harness, binary, sid, known, text, *, cwd, emit, extra_args, timeout, tune):
                nonlocal calls
                calls += 1
                if calls == 1:
                    return bridge.Result(False, "", "Hermes Agent exited with status 1: hermes-refusal-reason: SESSION_NOT_OWNED")
                if calls == 2:
                    return bridge.Result(False, "", "Hermes Agent exited with status 1: MAX_CONCURRENT_SESSIONS")
                emit("recovered ok")
                return bridge.Result(True, sid)

            api = _FakeApi()
            br = bridge.Bridge(
                cfg, store, api,
                find=lambda _b, _c: "/bin/echo",
                run=_flaky_run,
                sleep=sleeps.append,
                session_lock_retry_delays=(1.0, 2.0, 4.0),
            )
            sid = "geminus-mirai-20261201-lock"
            info = {"persona": "mirai", "human": "h1karu", "harness": "hermes", "cwd": str(root)}
            msg = {"id": "p-lock", "peer_id": "h1karu", "content": "hi", "metadata": {"geminus": {"role": "prompt", "nonce": "n-lock", "state": "queued"}}}
            br._turn(sid, info, msg, [msg])

            self.assertEqual(calls, 3)
            self.assertEqual(sleeps, [1.0, 2.0])
            self.assertTrue(api.posted[-1]["metadata"]["geminus"]["ok"])
            self.assertTrue(api.posted[-1]["metadata"]["geminus"]["final"])
            self.assertEqual(api.posted[-1]["content"], "recovered ok")
            self.assertEqual(api.states[-1]["geminus"]["state"], "done")

    def test_turn_does_not_retry_session_lock_after_output_emitted(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg("mirai", root, secret)
            cfg.state_dir.mkdir(parents=True)
            store = Store(cfg.store_path)

            class _FakeApi:
                def __init__(self):
                    self.posted: list[dict] = []
                    self.states: list[dict] = []

                def post(self, sid, peer, content, metadata):
                    rec = {"id": f"m-{len(self.posted)+1}", "peer_id": peer, "content": content, "metadata": metadata}
                    self.posted.append(rec)
                    return rec

                def set_message_metadata(self, sid, mid, metadata):
                    self.states.append(metadata)

            calls = 0
            sleeps: list[float] = []

            def _partial_then_fail(harness, binary, sid, known, text, *, cwd, emit, extra_args, timeout, tune):
                nonlocal calls
                calls += 1
                emit("partial output ")
                return bridge.Result(False, "", "hermes-refusal-reason: SESSION_NOT_OWNED")

            api = _FakeApi()
            br = bridge.Bridge(
                cfg, store, api,
                find=lambda _b, _c: "/bin/echo",
                run=_partial_then_fail,
                sleep=sleeps.append,
                session_lock_retry_delays=(1.0, 2.0),
            )
            sid = "geminus-mirai-20261201-partial"
            info = {"persona": "mirai", "human": "h1karu", "harness": "hermes", "cwd": str(root)}
            msg = {"id": "p-partial", "peer_id": "h1karu", "content": "hi", "metadata": {"geminus": {"role": "prompt", "nonce": "n-partial", "state": "queued"}}}
            br._turn(sid, info, msg, [msg])

            self.assertEqual(calls, 1)
            self.assertEqual(sleeps, [])
            self.assertFalse(api.posted[-1]["metadata"]["geminus"]["ok"])
            self.assertEqual(api.states[-1]["geminus"]["state"], "failed")

    def test_reconcile_orphaned_running_closes_seen_prompts_and_preserves_unseen(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg("mirai", root, secret)
            cfg.state_dir.mkdir(parents=True)
            store = Store(cfg.store_path)
            store.mark_seen("geminus:n-orphan")
            store.mark_seen("geminus:n-done")
            store.mark_seen("geminus:n-failed")

            sid = "geminus-mirai-20261201-orphan"
            stamp = 1700000100
            done_text = "already finished"
            done_out = {
                "id": "o-done",
                "peer_id": "mirai",
                "content": done_text,
                "metadata": {"geminus": {
                    "v": 1, "role": "output", "turn": "p-done", "seq": 1, "final": True, "ok": True,
                    "ts": stamp,
                    "sig": bridge.sign(secret, done_text, bridge.output_label(sid, "p-done", 1, True, True, ""), stamp),
                }},
            }
            fail_text = "earlier error"
            fail_out = {
                "id": "o-failed",
                "peer_id": "mirai",
                "content": fail_text,
                "metadata": {"geminus": {
                    "v": 1, "role": "output", "turn": "p-failed", "seq": 1, "final": True, "ok": False,
                    "ts": stamp,
                    "sig": bridge.sign(secret, fail_text, bridge.output_label(sid, "p-failed", 1, True, False, ""), stamp),
                }},
            }
            messages = [
                {"id": "p-orphan", "peer_id": "h1karu", "content": "q1", "metadata": {"geminus": {"role": "prompt", "nonce": "n-orphan", "state": "running"}}},
                {"id": "p-done", "peer_id": "h1karu", "content": "q2", "metadata": {"geminus": {"role": "prompt", "nonce": "n-done", "state": "running"}}},
                done_out,
                {"id": "p-failed", "peer_id": "h1karu", "content": "q3", "metadata": {"geminus": {"role": "prompt", "nonce": "n-failed", "state": "running"}}},
                fail_out,
                {"id": "p-unseen", "peer_id": "h1karu", "content": "q4", "metadata": {"geminus": {"role": "prompt", "nonce": "n-unseen", "state": "running"}}},
            ]

            class _FakeApi:
                def __init__(self):
                    self.posted: list[dict] = []
                    self.states: dict[str, dict] = {}
                    self.session_meta: list[dict] = []

                def set_session_metadata(self, _sid, metadata):
                    self.session_meta.append(metadata)

                def messages(self, _sid):
                    return messages

                def post(self, _sid, peer, content, metadata):
                    rec = {"id": f"m-{len(self.posted)+1}", "peer_id": peer, "content": content, "metadata": metadata}
                    self.posted.append(rec)
                    return rec

                def set_message_metadata(self, _sid, mid, metadata):
                    self.states[mid] = metadata

            api = _FakeApi()
            br = bridge.Bridge(cfg, store, api, clock=lambda: float(stamp + 10))
            session = {"id": sid, "metadata": {"kind": "geminus", "geminus": {"persona": "mirai", "pending": True}}}
            ran = br._serve_once(session)
            self.assertFalse(ran)

            # Orphan without final output gets signed final=True, ok=False recovery output + failed state.
            self.assertEqual(len(api.posted), 1)
            rec = api.posted[0]
            om = rec["metadata"]["geminus"]
            self.assertEqual(om["turn"], "p-orphan")
            self.assertTrue(om["final"])
            self.assertFalse(om["ok"])
            self.assertTrue(bridge.verify(
                secret, rec["content"],
                bridge.output_label(sid, "p-orphan", om["seq"], True, False, ""),
                om["ts"], om["sig"],
            ))
            self.assertEqual(api.states["p-orphan"]["geminus"]["state"], "failed")
            # Existing final outputs only update prompt state without posting duplicates.
            self.assertEqual(api.states["p-done"]["geminus"]["state"], "done")
            self.assertEqual(api.states["p-failed"]["geminus"]["state"], "failed")
            # Unseen prompt is left untouched.
            self.assertNotIn("p-unseen", api.states)

    def test_client_execute_hermes_retries_session_lock_only_when_zero_output(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg("mirai", root, secret)
            cfg.state_dir.mkdir(parents=True)
            env = protocol.Envelope(
                metadata=(
                    ("id", "msg-lock-1"), ("from", "@chrome"), ("to", "@mirai"), ("kind", "report"),
                    ("stage", "done"), ("expects_reply", "none"), ("notify", "mention"),
                    ("status", "open"), ("session", "geminise-main"), ("ref", "ref-lock-1"),
                ),
                text="ping",
            )
            wake = client.Wake(env, delegated=False)

            class _Done:
                def __init__(self, returncode: int, stdout: str = "", stderr: str = ""):
                    self.returncode = returncode
                    self.stdout = stdout
                    self.stderr = stderr

            # Retries on SESSION_NOT_OWNED with empty stdout and succeeds on attempt 2.
            sleeps: list[float] = []
            seq = [
                _Done(1, "", "hermes-refusal-reason: SESSION_NOT_OWNED"),
                _Done(0, "all good\nsession_id: abc\n", ""),
            ]
            ok, detail, out = client._execute_hermes(
                cfg, wake,
                run=lambda *a, **kw: seq.pop(0),
                sleep=sleeps.append,
                retry_delays=(0.5, 1.0),
            )
            self.assertTrue(ok, detail)
            self.assertEqual(out, "all good")
            self.assertEqual(sleeps, [0.5])

            # Does NOT retry when real output was already emitted on stdout.
            sleeps2: list[float] = []
            calls2 = 0

            def _run_with_stdout(*a, **kw):
                nonlocal calls2
                calls2 += 1
                return _Done(1, "already produced answer", "hermes-refusal-reason: SESSION_NOT_OWNED")

            ok2, detail2, out2 = client._execute_hermes(
                cfg, wake,
                run=_run_with_stdout,
                sleep=sleeps2.append,
                retry_delays=(0.5, 1.0),
            )
            self.assertFalse(ok2)
            self.assertIn("SESSION_NOT_OWNED", detail2)
            self.assertEqual(out2, "already produced answer")
            self.assertEqual(calls2, 1)
            self.assertEqual(sleeps2, [])

    def test_ota_pending_restart_drains_workers_and_delegates(self):
        from geminish import cli
        import threading

        restarts: list[bool] = []
        state = {"workers": 1, "delegates": 1}

        class _Owner:
            def active_workers(self) -> int:
                return state["workers"]

        owner = _Owner()
        # Both active -> do not restart.
        self.assertFalse(cli._maybe_restart_after_drain(
            owner, restart_fn=lambda: restarts.append(True), active_delegates_fn=lambda: state["delegates"],
        ))
        self.assertEqual(restarts, [])

        # Worker finished, delegate still active -> do not restart.
        state["workers"] = 0
        self.assertFalse(cli._maybe_restart_after_drain(
            owner, restart_fn=lambda: restarts.append(True), active_delegates_fn=lambda: state["delegates"],
        ))
        self.assertEqual(restarts, [])

        # Both drained to zero -> restart triggers.
        state["delegates"] = 0
        self.assertTrue(cli._maybe_restart_after_drain(
            owner, restart_fn=lambda: restarts.append(True), active_delegates_fn=lambda: state["delegates"],
        ))
        self.assertEqual(restarts, [True])

        # Verify client.deliver tracks background delegate threads in active_delegates().
        secret = hashlib.sha256(b"test-group-secret").digest()
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg("mirai", root, secret)
            cfg.state_dir.mkdir(parents=True)
            store = Store(cfg.store_path)
            mb = _FakeMailbox()
            started = threading.Event()
            release = threading.Event()
            orig_run_delegated = client.run_delegated_turn

            def _blocking_delegate(*a, **kw):
                started.set()
                release.wait()
                return True, "done"

            env = protocol.Envelope(
                metadata=(
                    ("id", "msg-del-track"), ("from", "@chrome"), ("to", "@mirai"), ("kind", client.DELEGATE_KIND),
                    ("stage", "decided"), ("expects_reply", "requested"), ("notify", "mention"),
                    ("status", "open"), ("session", "geminise-main"), ("ref", "ref-del-track"),
                ),
                text="wait task",
            )
            store.settle(env.id, "chrome", "wake", "delegated", ref=env.ref, kind=client.DELEGATE_KIND,
                         wire=protocol.serialize(env))
            wake = client.Wake(env, delegated=True)
            client.run_delegated_turn = _blocking_delegate
            try:
                client.deliver(cfg, store, [wake], mailbox=mb, background=True)  # type: ignore[arg-type]
                self.assertTrue(started.wait(5.0))
                self.assertGreaterEqual(client.active_delegates(), 1)
                self.assertIn(env.id, client.active_delegate_ids())
                # Active delegate must NOT be abandoned by Store.recover even past wake_timeout.
                self.assertEqual(store.recover(0.0, now=time.time() + 9999, active_ids=client.active_delegate_ids()), 0)
                release.set()
                client.wait_delegates(5.0)
                self.assertEqual(client.active_delegates(), 0)
            finally:
                release.set()
                client.wait_delegates(5.0)
                client.run_delegated_turn = orig_run_delegated

    def test_non_hermes_harness_does_not_retry_session_lock_and_prose_mention_not_retried(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg("mirai", root, secret)
            cfg.state_dir.mkdir(parents=True)
            store = Store(cfg.store_path)

            class _FakeApi:
                def __init__(self):
                    self.posted: list[dict] = []
                    self.states: list[dict] = []

                def post(self, sid, peer, content, metadata):
                    rec = {"id": f"m-{len(self.posted)+1}", "peer_id": peer, "content": content, "metadata": metadata}
                    self.posted.append(rec)
                    return rec

                def set_message_metadata(self, sid, mid, metadata):
                    self.states.append(metadata)

            calls = 0
            sleeps: list[float] = []

            def _codex_fail(*args, **kwargs):
                nonlocal calls
                calls += 1
                return bridge.Result(False, "", "SESSION_NOT_OWNED")

            api = _FakeApi()
            br = bridge.Bridge(
                cfg, store, api,  # type: ignore[arg-type]
                find=lambda _b, _c: "/bin/echo",
                run=_codex_fail,
                sleep=sleeps.append,
                session_lock_retry_delays=(1.0, 2.0),
            )
            sid = "geminus-mirai-20261201-codex"
            info = {"persona": "mirai", "human": "h1karu", "harness": "codex", "cwd": str(root)}
            msg = {"id": "p-codex", "peer_id": "h1karu", "content": "hi", "metadata": {"geminus": {"role": "prompt", "nonce": "n-codex", "state": "queued"}}}
            br._turn(sid, info, msg, [msg])
            self.assertEqual(calls, 1)
            self.assertEqual(sleeps, [])

            # Answer prose mentioning SESSION_NOT_OWNED on stdout (empty stderr) must NOT retry.
            env = protocol.Envelope(
                metadata=(
                    ("id", "msg-prose-1"), ("from", "@chrome"), ("to", "@mirai"), ("kind", "report"),
                    ("stage", "done"), ("expects_reply", "none"), ("notify", "mention"),
                    ("status", "open"), ("session", "geminise-main"), ("ref", "ref-prose-1"),
                ),
                text="ping",
            )
            wake = client.Wake(env, delegated=False)

            class _Done:
                def __init__(self, returncode: int, stdout: str = "", stderr: str = ""):
                    self.returncode = returncode
                    self.stdout = stdout
                    self.stderr = stderr

            prose_calls = 0
            prose_sleeps: list[float] = []

            def _prose_run(*a, **kw):
                nonlocal prose_calls
                prose_calls += 1
                return _Done(1, "I recorded the result.\nThe status was SESSION_NOT_OWNED.", "")

            ok, _detail, out = client._execute_hermes(
                cfg, wake, run=_prose_run, sleep=prose_sleeps.append, retry_delays=(0.5, 1.0),
            )
            self.assertFalse(ok)
            self.assertEqual(prose_calls, 1)
            self.assertEqual(prose_sleeps, [])
            self.assertIn("I recorded the result.", out)

    def test_durable_orphan_recovery_on_quiet_session_and_write_failure_retry(self):
        secret = hashlib.sha256(b"test-group-secret").digest()
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg("mirai", root, secret)
            cfg.state_dir.mkdir(parents=True)
            store = Store(cfg.store_path)
            sid = "geminus-mirai-20261201-quiet"
            store.mark_seen("geminus:n-quiet")
            store.set_meta(bridge._RUNNING_SESSIONS_META, json.dumps([sid]))

            messages = [
                {"id": "p-quiet", "peer_id": "h1karu", "content": "q", "metadata": {"geminus": {"role": "prompt", "nonce": "n-quiet", "state": "running"}}},
            ]

            class _FlakyReconcileApi:
                def __init__(self):
                    self.posted: list[dict] = []
                    self.states: dict[str, dict] = {}
                    self.fail_state = True

                def pending_sessions(self, _persona):
                    return []  # Quiet conversation: pending=False

                def set_peer_metadata(self, *a, **kw):
                    pass

                def messages(self, _sid):
                    return messages

                def post(self, _sid, peer, content, metadata):
                    rec = {"id": f"m-{len(self.posted)+1}", "peer_id": peer, "content": content, "metadata": metadata}
                    self.posted.append(rec)
                    return rec

                def set_message_metadata(self, _sid, mid, metadata):
                    if self.fail_state:
                        raise bridge.MailboxError("Honcho PUT 502")
                    self.states[mid] = metadata

            api = _FlakyReconcileApi()
            br = bridge.Bridge(cfg, store, api, find=lambda _b, _c: "", clock=lambda: 1700000200.0)  # type: ignore[arg-type]
            # First poll: POST succeeds, PUT fails -> durable marker stays scheduled.
            self.assertEqual(br.poll(), 1)
            br.wait(5.0)
            self.assertEqual(len(api.posted), 1)
            self.assertIsNotNone(store.get_meta(bridge._RUNNING_SESSIONS_META))

            # Second poll: PUT now succeeds; reuses already-posted final output (no duplicate POST) and clears marker.
            api.fail_state = False
            self.assertEqual(br.poll(), 1)
            br.wait(5.0)
            self.assertEqual(len(api.posted), 1)
            self.assertEqual(api.states["p-quiet"]["geminus"]["state"], "failed")
            self.assertIsNone(store.get_meta(bridge._RUNNING_SESSIONS_META))

    def test_restart_failure_handled_without_raising(self):
        from geminish import cli

        class _Owner:
            def active_workers(self) -> int:
                return 0

        def _boom():
            raise OSError("exec failed")

        self.assertFalse(cli._maybe_restart_after_drain(_Owner(), restart_fn=_boom, active_delegates_fn=lambda: 0))


if __name__ == "__main__":
    unittest.main()
