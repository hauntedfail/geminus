import tempfile
import unittest
from pathlib import Path

from plugin.geminish.p2p_bridge import ReplayGuard


class TestReplayGuardCompaction(unittest.TestCase):
    def test_compacts_disk_log_atomically_preserving_recent_entries(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            state_path = Path(td) / "replay.jsonl"
            guard = ReplayGuard(max_entries=5, state_path=state_path)
            for i in range(12):
                self.assertTrue(guard.check_and_mark("aa" * 32, "sess-1", f"nonce-{i}"))
            # After 12 entries (> 2 * max_entries = 10), disk log must be compacted.
            lines = [ln for ln in state_path.read_text(encoding="utf-8").splitlines() if ln.strip()]
            self.assertLessEqual(len(lines), 6)

            # Reloading from disk must still reject the most recent 5 nonces.
            reloaded = ReplayGuard(max_entries=5, state_path=state_path)
            for i in range(7, 12):
                self.assertFalse(reloaded.check_and_mark("aa" * 32, "sess-1", f"nonce-{i}"))
            self.assertTrue(reloaded.check_and_mark("aa" * 32, "sess-1", "nonce-fresh"))


if __name__ == "__main__":
    unittest.main()
