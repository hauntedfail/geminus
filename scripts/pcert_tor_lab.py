#!/usr/bin/env python3
"""Helper routines for Stage 4 Live PCAP & Real Tor v3 Privacy Lab (I-SPEC v1).

Provides:
  - Field-safe READY line parsing with per-process diagnostics (#27)
  - Negative CLI guardrail verification (--tier 2 + --udp-listen, invalid --tier, non-loopback --tcp-listen) (#26)
  - Real public Tor v3 Onion Service end-to-end circuit runner + loopback pcap audit
"""
from __future__ import annotations

import hashlib
import os
import select
import shutil
import signal
import socket
import struct
import subprocess
import sys
import time
from pathlib import Path
from typing import IO

LIVE_TOR_SECRET = "PCERT_LAB_SECRET_LIVE_TOR_V3_88"


def is_valid_l2_bucket(n: int) -> bool:
    return n in (256, 1024, 4096) or (n > 4096 and n % 4096 == 0)


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def reserve_loopback_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def _readline_bounded(
    stream: IO[str],
    buf: bytearray,
    deadline: float,
) -> tuple[str | None, bool]:
    """Read one newline-terminated line before `deadline` without blocking mid-line."""
    fd = stream.fileno()
    while True:
        nl = buf.find(b"\n")
        if nl != -1:
            raw_line = bytes(buf[:nl + 1])
            del buf[:nl + 1]
            return raw_line.decode("utf-8", errors="replace"), False
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            return None, False
        ready, _, _ = select.select([stream], [], [], remaining)
        if not ready:
            return None, False
        chunk = os.read(fd, 4096)
        if not chunk:
            if buf:
                raw_line = bytes(buf)
                buf.clear()
                return raw_line.decode("utf-8", errors="replace"), True
            return None, True
        buf.extend(chunk)


def wait_ready_parsed(
    proc: subprocess.Popen[str],
    proc_name: str,
    expected_prefix: str = "READY",
    timeout_s: float = 10.0,
) -> dict[str, str]:
    """Read stdout lines until a READY line appears and parse labelled fields safely."""
    assert proc.stdout is not None
    deadline = time.monotonic() + timeout_s
    seen: list[str] = []
    buf = bytearray()
    while time.monotonic() < deadline:
        line, eof = _readline_bounded(proc.stdout, buf, deadline)
        if line:
            stripped = line.strip()
            seen.append(stripped)
            tokens = stripped.split()
            if tokens and tokens[0] == expected_prefix:
                result: dict[str, str] = {"raw": stripped, "prefix": tokens[0]}
                positional: list[str] = []
                for tok in tokens[1:]:
                    if "=" in tok:
                        k, v = tok.split("=", 1)
                        result[k] = v
                    else:
                        positional.append(tok)
                if len(positional) == 1:
                    result.setdefault("addr", positional[0])
                elif len(positional) >= 2:
                    result.setdefault("mode", positional[0])
                    result.setdefault("addr", positional[1])
                return result
        if proc.poll() is not None and (eof or not line):
            err = proc.stderr.read() if proc.stderr else ""
            raise RuntimeError(
                f"{proc_name} exited early (rc={proc.returncode}); seen={seen!r}; stderr={err.strip()!r}"
            )
        if eof:
            time.sleep(0.05)
    if buf:
        seen.append(buf.decode("utf-8", errors="replace").strip())
    raise TimeoutError(f"timed out waiting for {expected_prefix} from {proc_name}; seen={seen!r}")


def check_tier2_cli_guardrails(
    bin_path: Path,
    repo: Path,
    peer_key: Path,
    client_pub: Path,
    owner_pub: str,
) -> dict[str, object]:
    """Verify negative CLI guardrails: --tier 2 rejects --udp-listen, non-loopback TCP, and invalid --tier."""
    base = [
        str(bin_path), "node",
        "--identity", str(peer_key),
        "--peer-pub", str(client_pub),
        "--owner-pub", owner_pub,
    ]
    cases = [
        ("tier2_rejects_udp_listen", base + ["--tier", "2", "--udp-listen", "127.0.0.1:0"]),
        ("tier2_rejects_non_loopback_tcp", base + ["--tier", "2", "--tcp-listen", "0.0.0.0:0"]),
        ("invalid_tier3_rejected", base + ["--tier", "3", "--udp-listen", "127.0.0.1:0"]),
    ]
    results: dict[str, object] = {}
    all_ok = True
    for name, cmd in cases:
        res = subprocess.run(cmd, cwd=str(repo), capture_output=True, text=True, timeout=10)
        rejected = res.returncode != 0
        results[name] = {
            "rejected": rejected,
            "returncode": res.returncode,
            "stderr": res.stderr.strip()[:200],
        }
        if not rejected:
            all_ok = False
    results["passed"] = all_ok
    return results


def find_tor_binary() -> str | None:
    found = shutil.which("tor")
    if found:
        return found
    for candidate in ("/opt/homebrew/bin/tor", "/usr/local/bin/tor", "/usr/bin/tor"):
        if os.path.isfile(candidate) and os.access(candidate, os.X_OK):
            return candidate
    return None


def discover_default_route_interface() -> str | None:
    """Return the active non-loopback default-route network interface name, or None."""
    if sys.platform == "darwin":
        try:
            res = subprocess.run(
                ["route", "-n", "get", "default"],
                capture_output=True, text=True, timeout=5, check=False,
            )
        except OSError:
            return None
        if res.returncode == 0:
            for line in res.stdout.splitlines():
                stripped = line.strip()
                if stripped.startswith("interface:"):
                    iface = stripped.split(":", 1)[1].strip()
                    if iface and not iface.startswith("lo"):
                        return iface
        return None
    try:
        res = subprocess.run(
            ["ip", "route", "get", "1.1.1.1"],
            capture_output=True, text=True, timeout=5, check=False,
        )
    except OSError:
        return None
    if res.returncode == 0:
        tokens = res.stdout.split()
        for idx, tok in enumerate(tokens[:-1]):
            if tok == "dev":
                iface = tokens[idx + 1].strip()
                if iface and not iface.startswith("lo"):
                    return iface
    return None


def audit_onion_dns_queries(pcap_path: Path, onion_host: str, repo: Path) -> list[str]:
    """Extract DNS queries from pcap and return any targeting `.onion` or containing `onion_host`."""
    res = subprocess.run(
        ["tshark", "-r", str(pcap_path), "-Y", "dns", "-T", "fields", "-e", "dns.qry.name"],
        cwd=str(repo), capture_output=True, text=True, check=True,
    )
    host_lc = onion_host.strip().rstrip(".").lower()
    onion_label = host_lc[:-6] if host_lc.endswith(".onion") else host_lc
    leaked: list[str] = []
    for raw_line in res.stdout.splitlines():
        for part in raw_line.split(","):
            name = part.strip().rstrip(".").lower()
            if not name:
                continue
            if name.endswith(".onion") or (host_lc and host_lc in name) or (onion_label and onion_label in name):
                leaked.append(name)
    return leaked


def _stop_tcpdump(proc: subprocess.Popen[bytes] | subprocess.Popen[str] | None) -> None:
    if proc is None:
        return
    if proc.poll() is None:
        proc.send_signal(signal.SIGINT)
        try:
            proc.wait(timeout=5)
        except Exception:
            proc.terminate()
            try:
                proc.wait(timeout=3)
            except Exception:
                proc.kill()
                proc.wait()


def _audit_stream_frame_buckets(pcap_path: Path, target_port: int, repo: Path) -> tuple[list[int], list[int]]:
    """Extract TCP stream payloads on target_port and verify [4B len][L2 bucket frame] framing."""
    res = subprocess.run(
        [
            "tshark", "-r", str(pcap_path),
            "-Y", f"tcp.port == {target_port} && tcp.len > 0",
            "-T", "fields", "-e", "tcp.stream", "-e", "tcp.srcport", "-e", "tcp.payload",
        ],
        cwd=str(repo), capture_output=True, text=True, check=True,
    )
    streams: dict[tuple[str, str], bytearray] = {}
    for line in res.stdout.splitlines():
        parts = line.strip().split("\t")
        if len(parts) < 3 or not parts[2]:
            continue
        key = (parts[0], parts[1])
        streams.setdefault(key, bytearray()).extend(bytes.fromhex(parts[2].replace(":", "")))

    sizes: list[int] = []
    bad: list[int] = []
    for buf in streams.values():
        off = 0
        while off + 4 <= len(buf):
            flen = struct.unpack(">I", buf[off:off + 4])[0]
            off += 4
            if flen == 0 or off + flen > len(buf):
                bad.append(flen)
                break
            sizes.append(flen)
            if not is_valid_l2_bucket(flen):
                bad.append(flen)
            off += flen
    return sizes, bad


def run_live_tor_v3_test(
    bin_path: Path,
    repo: Path,
    work: Path,
    out_dir: Path,
    client_key: Path,
    client_pub: Path,
    peer_key: Path,
    peer_pub: Path,
    owner_key: Path,
    owner_pub: str,
    tor_bin: str,
    forbidden_tokens: list[bytes],
) -> dict[str, object]:
    """Run a real Tor v3 Onion Service circuit with compiled geminised node + dial and audit pcap."""
    socks_port = reserve_loopback_port()
    hs_backend_port = reserve_loopback_port()
    tor_data = work / "tor-data"
    tor_hs = work / "tor-hs"
    tor_data.mkdir(mode=0o700, parents=True, exist_ok=True)
    tor_hs.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.chmod(tor_data, 0o700)
    os.chmod(tor_hs, 0o700)

    torrc = work / "torrc"
    torrc.write_text(
        "\n".join([
            f"DataDirectory {tor_data}",
            f"SocksPort 127.0.0.1:{socks_port}",
            f"HiddenServiceDir {tor_hs}",
            "HiddenServiceVersion 3",
            f"HiddenServicePort 9001 127.0.0.1:{hs_backend_port}",
            "Log notice stdout",
        ]) + "\n",
        encoding="utf-8",
    )

    tor_proc: subprocess.Popen[str] | None = None
    node_proc: subprocess.Popen[str] | None = None
    tcpdump_proc: subprocess.Popen[str] | None = None
    ext_tcpdump_proc: subprocess.Popen[str] | None = None
    tor_pcap = out_dir / "stage4_live_tor.pcap"
    ext_dns_pcap = out_dir / "stage4_live_tor_ext_dns.pcap"

    ext_iface = discover_default_route_interface()
    if not ext_iface:
        raise RuntimeError("could not discover active non-loopback default-route interface for external DNS audit")
    loopback_iface = "lo0" if sys.platform == "darwin" else "lo"

    try:
        node_proc = subprocess.Popen(
            [
                str(bin_path), "node",
                "--identity", str(peer_key),
                "--peer-pub", str(client_pub),
                "--owner-pub", owner_pub,
                "--tcp-listen", f"127.0.0.1:{hs_backend_port}",
                "--tier", "2",
                "--cover",
                "--serve",
            ],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, cwd=str(repo),
        )
        ready = wait_ready_parsed(node_proc, "tor_tier2_node")

        tor_proc = subprocess.Popen(
            [tor_bin, "-f", str(torrc)],
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, cwd=str(work),
        )
        assert tor_proc.stdout is not None
        bootstrapped = False
        onion_host = ""
        bootstrap_deadline = time.monotonic() + 120.0
        tor_log_tail: list[str] = []
        tor_buf = bytearray()
        while time.monotonic() < bootstrap_deadline:
            step_deadline = min(bootstrap_deadline, time.monotonic() + 0.5) if bootstrapped else bootstrap_deadline
            line, eof = _readline_bounded(tor_proc.stdout, tor_buf, step_deadline)
            if line:
                s = line.strip()
                tor_log_tail.append(s)
                if len(tor_log_tail) > 20:
                    tor_log_tail.pop(0)
                if "Bootstrapped 100%" in s:
                    bootstrapped = True
            if bootstrapped and (tor_hs / "hostname").is_file():
                onion_host = (tor_hs / "hostname").read_text(encoding="utf-8").strip()
                if onion_host.endswith(".onion") and len(onion_host) == 62:
                    break
            if tor_proc.poll() is not None and (eof or not line):
                raise RuntimeError(f"tor exited early ({tor_proc.returncode}): {tor_log_tail}")
            if eof:
                time.sleep(0.1)

        if not bootstrapped or not onion_host:
            if tor_buf:
                tor_log_tail.append(tor_buf.decode("utf-8", errors="replace").strip())
            raise TimeoutError(f"tor bootstrap/onion timeout: bootstrapped={bootstrapped} tail={tor_log_tail}")

        # Start loopback capture on Tor SOCKS5 + HS backend + DNS port 53 AND external-interface DNS capture.
        bpf = f"port {socks_port} or port {hs_backend_port} or port 53"
        tcpdump_proc = subprocess.Popen(
            ["tcpdump", "--immediate-mode", "-B", "8192", "-i", loopback_iface, "-U", "-w", str(tor_pcap), bpf],
            stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True,
        )
        ext_tcpdump_proc = subprocess.Popen(
            ["tcpdump", "--immediate-mode", "-B", "8192", "-i", ext_iface, "-U", "-w", str(ext_dns_pcap), "port 53"],
            stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True,
        )
        time.sleep(1.0)
        if tcpdump_proc.poll() is not None:
            err = tcpdump_proc.stderr.read() if tcpdump_proc.stderr else ""
            raise RuntimeError(f"loopback tcpdump on {loopback_iface} exited early ({tcpdump_proc.returncode}): {err.strip()!r}")
        if ext_tcpdump_proc.poll() is not None:
            err = ext_tcpdump_proc.stderr.read() if ext_tcpdump_proc.stderr else ""
            raise RuntimeError(f"external DNS tcpdump on {ext_iface} exited early ({ext_tcpdump_proc.returncode}): {err.strip()!r}")

        # New v3 onion descriptors can take ~15-60s to propagate to HSDirs; retry cleanly.
        dial_reply = ""
        attempts = 0
        last_err = ""
        for attempt in range(1, 5):
            attempts = attempt
            res = subprocess.run(
                [
                    str(bin_path), "dial",
                    "--identity", str(client_key),
                    "--peer-pub", str(peer_pub),
                    "--owner-key", str(owner_key),
                    "--tor-socks5", f"127.0.0.1:{socks_port}",
                    "--onion", f"{onion_host}:9001",
                    "--session", "lab-tor-v3-live",
                    "--prompt", LIVE_TOR_SECRET,
                    "--timeout", "45s",
                ],
                cwd=str(repo), capture_output=True, text=True, timeout=60,
            )
            if res.returncode == 0 and f"ACK:lab-tor-v3-live:{LIVE_TOR_SECRET}" in res.stdout:
                dial_reply = res.stdout.strip()
                break
            last_err = (res.stderr or res.stdout).strip()[:300]
            time.sleep(10.0)

        time.sleep(1.0)
        _stop_tcpdump(tcpdump_proc)
        tcpdump_proc = None
        _stop_tcpdump(ext_tcpdump_proc)
        ext_tcpdump_proc = None

        raw = tor_pcap.read_bytes()
        lower = raw.lower()
        tokens = list(forbidden_tokens) + [LIVE_TOR_SECRET.encode("utf-8")]
        hits = {t.decode("utf-8", "replace"): lower.count(t.lower()) for t in tokens if lower.count(t.lower()) > 0}

        dns_res = subprocess.run(
            ["tshark", "-r", str(tor_pcap), "-Y", "dns", "-T", "fields", "-e", "dns.qry.name"],
            cwd=str(repo), capture_output=True, text=True, check=True,
        )
        dns_count = len([l for l in dns_res.stdout.splitlines() if l.strip()])
        ext_onion_queries = audit_onion_dns_queries(ext_dns_pcap, onion_host, repo)
        l2_sizes, l2_bad = _audit_stream_frame_buckets(tor_pcap, hs_backend_port, repo)

        turn_ok = f"ACK:lab-tor-v3-live:{LIVE_TOR_SECRET}" in dial_reply
        passed = (
            bootstrapped
            and onion_host.endswith(".onion")
            and len(onion_host) == 62
            and turn_ok
            and len(hits) == 0
            and dns_count == 0
            and len(ext_onion_queries) == 0
            and len(l2_sizes) >= 4
            and len(l2_bad) == 0
        )
        return {
            "enabled": True,
            "passed": passed,
            "tor_binary": tor_bin,
            "node_ready_addr": ready.get("addr", ""),
            "onion_host_len": len(onion_host),
            "onion_v3_suffix": onion_host.endswith(".onion"),
            "dial_attempts": attempts,
            "turn_verified": turn_ok,
            "last_error": "" if turn_ok else last_err,
            "pcap_path": str(tor_pcap),
            "pcap_sha256": sha256_file(tor_pcap),
            "pcap_bytes": len(raw),
            "forbidden_wire_token_hits": hits,
            "dns_queries_in_pcap": dns_count,
            "external_dns_iface": ext_iface,
            "external_dns_pcap_path": str(ext_dns_pcap),
            "external_dns_pcap_sha256": sha256_file(ext_dns_pcap),
            "external_onion_dns_queries": len(ext_onion_queries),
            "l2_frame_count": len(l2_sizes),
            "l2_frame_sizes_unique": sorted(set(l2_sizes)),
            "l2_non_bucket_count": len(l2_bad),
        }
    finally:
        for cap in (tcpdump_proc, ext_tcpdump_proc):
            _stop_tcpdump(cap)
        for p in (node_proc, tor_proc):
            if p is not None and p.poll() is None:
                p.terminate()
                try:
                    p.wait(timeout=5)
                except Exception:
                    p.kill()
                    p.wait()
