"""Tests for Layer 3 canonical P2P prompt verification (cross-language Go parity)."""
from __future__ import annotations

import json
import subprocess
import sys
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(REPO_ROOT / "plugin"))

from geminish.p2p_wire import verify_prompt_for_target  # noqa: E402


class TestP2PWireCrossLanguage(unittest.TestCase):
    def test_go_signed_prompt_verified_and_redirection_blocked(self) -> None:
        cmd = [
            "go",
            "test",
            "-v",
            "./internal/p2pwire",
            "-run",
            "TestCrossLanguageVectorEmit",
        ]
        res = subprocess.run(cmd, cwd=str(REPO_ROOT), capture_output=True, text=True)
        marker = "P2P_VECTOR_JSON:"
        vec_line = ""
        for line in res.stdout.splitlines():
            if marker in line:
                vec_line = line.split(marker, 1)[1].strip()
                break
        self.assertTrue(vec_line, f"Go vector test did not emit vector: stdout={res.stdout} stderr={res.stderr}")
        data = json.loads(vec_line)
        owner_pub = bytes.fromhex(data["owner_pub"])
        peer_a_pub = bytes.fromhex(data["peer_a_pub"])
        peer_b_pub = bytes.fromhex(data["peer_b_pub"])
        env = data["envelope"]

        ok_b, reason_b = verify_prompt_for_target(env, peer_b_pub, [owner_pub])
        self.assertTrue(ok_b, f"Peer B should accept its own Go-signed prompt: {reason_b}")

        # IF-7: Peer A must strictly reject Peer B's genuine Owner-signed prompt.
        ok_a, reason_a = verify_prompt_for_target(env, peer_a_pub, [owner_pub])
        self.assertFalse(ok_a)
        self.assertIn("target_peer_pubkey mismatch", reason_a)

        # Mutated payload must fail Ed25519 verification.
        bad = dict(env)
        bad["payload"] = "tampered"
        ok_bad, _ = verify_prompt_for_target(bad, peer_b_pub, [owner_pub])
        self.assertFalse(ok_bad)


if __name__ == "__main__":
    unittest.main()
