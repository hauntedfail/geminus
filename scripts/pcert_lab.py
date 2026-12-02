#!/usr/bin/env python3
"""Deterministic Stage 4 Live PCAP & Empirical Privacy Lab (I-SPEC v1).

Compiles the real `geminised` binary with CGO_ENABLED=0, captures live loopback
traffic via `tcpdump --immediate-mode -B 8192 -i lo0`, runs:
  1. Direct UDP P2P session + 1,000 unauthenticated random UDP probes (Silent Drop IF-4)
     + F2 check asserting zero 16-byte BTP tag reuse across all UDP datagrams
  2. 2-Hop Stateless Blind Relay session + 100 unauthenticated HTTP probes (IF-3)
     + explicit tshark audit asserting TCP/HTTP/WS frames were captured and
       100% of WebSocket-carried Layer 2 frames align to declared size buckets (IF-6)
  3. Tier 2 High-Anonymity SOCKS5 (.onion ATYP=0x03) session against compiled
     `geminised node --tcp-listen --tier 2` (F5)
  4. Raw pcap scanning via tshark + binary search for forbidden wire strings (IF-3),
     0 DNS queries / 0 non-loopback packets (IF-9), and 0600 encrypted LocalStore (IF-8).
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import secrets
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from pcert_tor_lab import (  # noqa: E402
    check_tier2_cli_guardrails,
    find_tor_binary,
    is_valid_l2_bucket,
    run_live_tor_v3_test,
    sha256_file,
    wait_ready_parsed,
)

FORBIDDEN_WIRE_TOKENS = [
    b"geminus",
    b"geminise",
    b"x-geminise",
    b"geminise-node",
    b"/geminise/relay",
    b"updates.push.services.mozilla.com",
    b"PCERT_LAB_SECRET_UDP_PROMPT_42",
    b"PCERT_LAB_SECRET_2HOP_PROMPT_99",
    b"PCERT_LAB_SECRET_TIER2_ONION_77",
]
VALID_UDP_WIRE_SIZES = {280, 1048}  # 24B BTP outer header + {256, 1024}B bucket chunk


def run_cmd(cmd: list[str], cwd: Path, env: dict[str, str] | None = None) -> str:
    res = subprocess.run(cmd, cwd=str(cwd), env=env, capture_output=True, text=True)
    if res.returncode != 0:
        raise RuntimeError(f"cmd failed ({res.returncode}): {' '.join(cmd)}\nstdout={res.stdout}\nstderr={res.stderr}")
    return res.stdout.strip()


def start_local_socks5(target_host: str, target_port: int) -> tuple[socket.socket, int, dict[str, object]]:
    """Minimal RFC 1928 SOCKS5 proxy verifying ATYP=0x03 (.onion) remote resolution."""
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", 0))
    srv.listen(4)
    port = srv.getsockname()[1]
    state: dict[str, object] = {"atyp": None, "domain": None}

    def recv_exact(sock: socket.socket, n: int) -> bytes:
        buf = bytearray()
        while len(buf) < n:
            chunk = sock.recv(n - len(buf))
            if not chunk:
                raise EOFError("short read")
            buf.extend(chunk)
        return bytes(buf)

    def pipe(src: socket.socket, dst: socket.socket) -> None:
        try:
            while True:
                data = src.recv(8192)
                if not data:
                    break
                dst.sendall(data)
        except OSError:
            pass
        finally:
            try:
                dst.shutdown(socket.SHUT_WR)
            except OSError:
                pass

    def serve() -> None:
        try:
            cli, _ = srv.accept()
        except OSError:
            return
        try:
            hdr = recv_exact(cli, 2)
            nmethods = hdr[1]
            recv_exact(cli, nmethods)
            cli.sendall(b"\x05\x00")
            req = recv_exact(cli, 4)
            atyp = req[3]
            state["atyp"] = atyp
            if atyp == 0x03:
                dlen = recv_exact(cli, 1)[0]
                dom = recv_exact(cli, dlen).decode("utf-8", "replace")
                state["domain"] = dom
            elif atyp == 0x01:
                recv_exact(cli, 4)
            elif atyp == 0x04:
                recv_exact(cli, 16)
            recv_exact(cli, 2)
            up = socket.create_connection((target_host, target_port), timeout=5)
            cli.sendall(b"\x05\x00\x00\x01\x7f\x00\x00\x01\x00\x00")
            t1 = threading.Thread(target=pipe, args=(cli, up), daemon=True)
            t2 = threading.Thread(target=pipe, args=(up, cli), daemon=True)
            t1.start()
            t2.start()
            t1.join(timeout=10)
            t2.join(timeout=10)
            up.close()
        except Exception:
            pass
        finally:
            cli.close()
            srv.close()

    threading.Thread(target=serve, daemon=True).start()
    return srv, port, state


def main() -> int:
    ap = argparse.ArgumentParser(description="I-SPEC v1 Stage 4 Live PCAP Privacy Lab")
    ap.add_argument("--repo", default=".", help="path to geminus repo root")
    ap.add_argument("--out-dir", required=True, help="directory to store raw pcap and JSON audit")
    ap.add_argument(
        "--live-tor",
        choices=("auto", "require", "skip"),
        default="auto",
        help="run real Tor v3 Onion Service circuit capture (default: auto when tor is installed)",
    )
    args = ap.parse_args()

    repo = Path(args.repo).resolve()
    out_dir = Path(args.out_dir).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)

    work = Path(tempfile.mkdtemp(prefix="pcert-stage4-"))
    procs: list[subprocess.Popen[str]] = []
    tcpdump_proc: subprocess.Popen[bytes] | None = None

    try:
        bin_path = work / "geminised"
        env = dict(os.environ, CGO_ENABLED="0")
        run_cmd(["go", "build", "-o", str(bin_path), "./cmd/geminised"], cwd=repo, env=env)

        owner_key = work / "owner.key"
        client_key = work / "client.key"
        client_pub = work / "client.pub.json"
        peer_key = work / "peer.key"
        peer_pub = work / "peer.pub.json"

        owner_pub = run_cmd([str(bin_path), "owner-keygen", "--out", str(owner_key)], cwd=repo)
        run_cmd([str(bin_path), "keygen", "--out", str(client_key), "--pub", str(client_pub)], cwd=repo)
        run_cmd([str(bin_path), "keygen", "--out", str(peer_key), "--pub", str(peer_pub)], cwd=repo)

        tier2_guardrails = check_tier2_cli_guardrails(bin_path, repo, peer_key, client_pub, owner_pub)

        hop2 = subprocess.Popen(
            [str(bin_path), "relay", "--listen", "127.0.0.1:0", "--path", "/v1/events"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, cwd=str(repo),
        )
        procs.append(hop2)
        hop2_addr = wait_ready_parsed(hop2, "hop2_relay")["addr"]
        hop2_port = int(hop2_addr.rsplit(":", 1)[1])

        hop1 = subprocess.Popen(
            [
                str(bin_path), "relay",
                "--listen", "127.0.0.1:0",
                "--path", "/v1/events",
                "--allow-hop-forward",
                "--allow-loopback-hop",
                "--hop-allowlist", hop2_addr,
            ],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, cwd=str(repo),
        )
        procs.append(hop1)
        hop1_addr = wait_ready_parsed(hop1, "hop1_relay")["addr"]
        hop1_port = int(hop1_addr.rsplit(":", 1)[1])

        store_dir = work / "store"
        udp_node = subprocess.Popen(
            [
                str(bin_path), "node",
                "--identity", str(peer_key),
                "--peer-pub", str(client_pub),
                "--owner-pub", owner_pub,
                "--udp-listen", "127.0.0.1:0",
                "--store-dir", str(store_dir),
                "--cover",
            ],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, cwd=str(repo),
        )
        procs.append(udp_node)
        udp_addr = wait_ready_parsed(udp_node, "udp_node")["addr"]
        udp_port = int(udp_addr.rsplit(":", 1)[1])

        tier2_node = subprocess.Popen(
            [
                str(bin_path), "node",
                "--identity", str(peer_key),
                "--peer-pub", str(client_pub),
                "--owner-pub", owner_pub,
                "--tcp-listen", "127.0.0.1:0",
                "--tier", "2",
                "--cover",
            ],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, cwd=str(repo),
        )
        procs.append(tier2_node)
        tier2_addr = wait_ready_parsed(tier2_node, "tier2_node")["addr"]
        tier2_host, tier2_port_str = tier2_addr.rsplit(":", 1)
        tier2_port = int(tier2_port_str)
        _, socks_port, socks_state = start_local_socks5(tier2_host, tier2_port)

        pcap_path = out_dir / "stage4_live.pcap"
        bpf = (
            f"(udp port {udp_port}) or (tcp port {hop1_port}) or (tcp port {hop2_port}) "
            f"or (tcp port {tier2_port}) or (tcp port {socks_port}) or (port 53)"
        )
        tcpdump_proc = subprocess.Popen(
            ["tcpdump", "--immediate-mode", "-B", "8192", "-i", "lo0", "-U", "-s", "0", "-w", str(pcap_path), bpf],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        )
        time.sleep(0.8)

        # 1. Active Probing / Silent Drop: 1,000 random UDP probes -> MUST get 0 bytes back.
        probe_sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        probe_sock.bind(("127.0.0.1", 0))
        probe_port = probe_sock.getsockname()[1]
        probe_sock.settimeout(0.15)
        for _ in range(1000):
            probe_sock.sendto(secrets.token_bytes(64), ("127.0.0.1", udp_port))
        udp_probe_reply_bytes = 0
        try:
            data, _ = probe_sock.recvfrom(2048)
            udp_probe_reply_bytes = len(data)
        except socket.timeout:
            pass
        probe_sock.close()

        # 2. Direct UDP P2P Live Session.
        udp_reply = run_cmd(
            [
                str(bin_path), "dial",
                "--identity", str(client_key),
                "--peer-pub", str(peer_pub),
                "--owner-key", str(owner_key),
                "--udp", udp_addr,
                "--session", "lab-udp-1",
                "--prompt", "PCERT_LAB_SECRET_UDP_PROMPT_42",
            ],
            cwd=repo,
        )
        udp_node.wait(timeout=5)

        # 3. 100 Unauthenticated HTTP probes to Relay 2 -> plain 404, zero custom headers.
        http_404_count = 0
        http_custom_headers: list[str] = []
        for _ in range(100):
            req = urllib.request.Request(f"http://{hop2_addr}/v1/events", method="GET")
            try:
                with urllib.request.urlopen(req, timeout=2) as resp:
                    status = resp.status
                    headers = dict(resp.headers)
            except urllib.error.HTTPError as e:
                status = e.code
                headers = dict(e.headers)
            if status == 404:
                http_404_count += 1
            for hk in headers:
                if "gemin" in hk.lower():
                    http_custom_headers.append(hk)

        # 4. 2-Hop Stateless Blind Relay Live Session.
        slot_c2p = secrets.token_hex(32)
        slot_p2c = secrets.token_hex(32)
        relay_node = subprocess.Popen(
            [
                str(bin_path), "node",
                "--identity", str(peer_key),
                "--peer-pub", str(client_pub),
                "--owner-pub", owner_pub,
                "--relay", f"ws://{hop2_addr}/v1/events",
                "--slot-in", slot_c2p,
                "--slot-out", slot_p2c,
                "--cover",
            ],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, cwd=str(repo),
        )
        procs.append(relay_node)
        wait_ready_parsed(relay_node, "relay_node")

        relay_reply = run_cmd(
            [
                str(bin_path), "dial",
                "--identity", str(client_key),
                "--peer-pub", str(peer_pub),
                "--owner-key", str(owner_key),
                "--hop1", f"ws://{hop1_addr}/v1/events",
                "--hop2", f"ws://{hop2_addr}/v1/events",
                "--slot-in", slot_p2c,
                "--slot-out", slot_c2p,
                "--session", "lab-2hop-1",
                "--prompt", "PCERT_LAB_SECRET_2HOP_PROMPT_99",
            ],
            cwd=repo,
        )
        relay_node.wait(timeout=5)

        # 5. Tier 2 Live SOCKS5 (.onion ATYP=0x03) Session against compiled `geminised node --tcp-listen --tier 2`.
        fake_onion = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.onion:443"
        tier2_reply = run_cmd(
            [
                str(bin_path), "dial",
                "--identity", str(client_key),
                "--peer-pub", str(peer_pub),
                "--owner-key", str(owner_key),
                "--tor-socks5", f"127.0.0.1:{socks_port}",
                "--onion", fake_onion,
                "--session", "lab-tier2-1",
                "--prompt", "PCERT_LAB_SECRET_TIER2_ONION_77",
            ],
            cwd=repo,
        )
        tier2_node.wait(timeout=5)

        time.sleep(1.0)
        tcpdump_proc.send_signal(signal.SIGINT)
        tcpdump_proc.wait(timeout=5)
        tcpdump_proc = None

        # --- Deterministic PCAP Audit ---
        raw_pcap = pcap_path.read_bytes()
        lower_pcap = raw_pcap.lower()
        forbidden_hits: dict[str, int] = {}
        for tok in FORBIDDEN_WIRE_TOKENS:
            cnt = lower_pcap.count(tok.lower())
            if cnt > 0:
                forbidden_hits[tok.decode("utf-8", "replace")] = cnt

        tshark_udp = run_cmd(
            [
                "tshark", "-r", str(pcap_path),
                "-Y", f"udp.port == {udp_port}",
                "-T", "fields", "-e", "udp.srcport", "-e", "udp.dstport", "-e", "udp.length", "-e", "udp.payload",
            ],
            cwd=repo,
        )
        udp_node_sent_lengths: list[int] = []
        udp_session_tags: list[str] = []
        udp_replies_to_probe_port = 0
        for line in tshark_udp.splitlines():
            parts = line.strip().split("\t")
            if len(parts) < 3:
                continue
            sp, dp, ulen = int(parts[0]), int(parts[1]), int(parts[2])
            payload_len = ulen - 8
            payload_hex = parts[3].replace(":", "") if len(parts) >= 4 else ""
            if sp == udp_port:
                udp_node_sent_lengths.append(payload_len)
                if dp == probe_port:
                    udp_replies_to_probe_port += 1
            if sp != probe_port and dp != probe_port and len(payload_hex) >= 32:
                udp_session_tags.append(payload_hex[:32])

        non_bucket_udp = [x for x in udp_node_sent_lengths if x not in VALID_UDP_WIRE_SIZES]
        udp_duplicate_tag_count = len(udp_session_tags) - len(set(udp_session_tags))

        tcp_lines = [
            l for l in run_cmd(
                ["tshark", "-r", str(pcap_path), "-Y", "tcp", "-T", "fields", "-e", "frame.number"],
                cwd=repo,
            ).splitlines()
            if l.strip()
        ]
        http_lines = [
            l for l in run_cmd(
                ["tshark", "-r", str(pcap_path), "-Y", "http", "-T", "fields", "-e", "frame.number"],
                cwd=repo,
            ).splitlines()
            if l.strip()
        ]
        ws_payload_lines = [
            l.strip() for l in run_cmd(
                ["tshark", "-r", str(pcap_path), "-Y", "websocket", "-T", "fields", "-e", "data.len", "-e", "data.data"],
                cwd=repo,
            ).splitlines()
            if l.strip()
        ]
        ws_l2_sizes: list[int] = []
        for line in ws_payload_lines:
            parts = line.split("\t")
            if not parts[0]:
                continue
            plen = int(parts[0])
            raw_hex = parts[1].replace(":", "") if len(parts) >= 2 else ""
            if plen >= 256:
                if raw_hex.startswith("02") and plen > 33 and is_valid_l2_bucket(plen - 33):
                    ws_l2_sizes.append(plen - 33)
                else:
                    ws_l2_sizes.append(plen)
        ws_non_bucket = [x for x in ws_l2_sizes if not is_valid_l2_bucket(x)]

        dns_queries = [
            l for l in run_cmd(
                ["tshark", "-r", str(pcap_path), "-Y", "dns", "-T", "fields", "-e", "dns.qry.name"],
                cwd=repo,
            ).splitlines()
            if l.strip()
        ]
        non_loopback = [
            l for l in run_cmd(
                ["tshark", "-r", str(pcap_path), "-Y", "ip && (ip.src != 127.0.0.1 || ip.dst != 127.0.0.1)", "-T", "fields", "-e", "ip.dst"],
                cwd=repo,
            ).splitlines()
            if l.strip()
        ]

        store_files = list(store_dir.glob("*.enc.jsonl"))
        store_plaintext_leak = False
        store_bad_perms = False
        for sf in store_files:
            if (sf.stat().st_mode & 0o777) != 0o600:
                store_bad_perms = True
            if b"PCERT_LAB_SECRET_UDP_PROMPT_42" in sf.read_bytes():
                store_plaintext_leak = True

        # 6. Optional/Required Real Public Tor v3 Onion Service Circuit Capture.
        tor_bin = find_tor_binary()
        if args.live_tor == "skip":
            live_tor_report: dict[str, object] = {"enabled": False, "passed": True, "skipped": True}
        elif tor_bin is None:
            if args.live_tor == "require":
                raise RuntimeError("tor binary not found on PATH or /opt/homebrew/bin/tor (--live-tor require)")
            live_tor_report = {"enabled": False, "passed": True, "skipped": True, "reason": "tor binary not installed"}
        else:
            live_tor_report = run_live_tor_v3_test(
                bin_path, repo, work, out_dir,
                client_key, client_pub, peer_key, peer_pub, owner_key, owner_pub,
                tor_bin, FORBIDDEN_WIRE_TOKENS,
            )

        passed = (
            udp_probe_reply_bytes == 0
            and udp_replies_to_probe_port == 0
            and len(udp_node_sent_lengths) >= 5
            and len(non_bucket_udp) == 0
            and len(udp_session_tags) >= 8
            and udp_duplicate_tag_count == 0
            and len(tcp_lines) > 0
            and len(http_lines) >= 200
            and len(ws_payload_lines) >= 10
            and len(ws_l2_sizes) >= 8
            and len(ws_non_bucket) == 0
            and http_404_count == 100
            and len(http_custom_headers) == 0
            and len(forbidden_hits) == 0
            and len(dns_queries) == 0
            and len(non_loopback) == 0
            and len(store_files) == 1
            and not store_plaintext_leak
            and not store_bad_perms
            and "ACK:lab-udp-1:PCERT_LAB_SECRET_UDP_PROMPT_42" in udp_reply
            and "ACK:lab-2hop-1:PCERT_LAB_SECRET_2HOP_PROMPT_99" in relay_reply
            and "ACK:lab-tier2-1:PCERT_LAB_SECRET_TIER2_ONION_77" in tier2_reply
            and socks_state["atyp"] == 0x03
            and str(socks_state["domain"]).endswith(".onion")
            and bool(tier2_guardrails["passed"])
            and bool(live_tor_report["passed"])
        )

        report = {
            "stage": "stage4_live_pcap_lab",
            "status": "PASS" if passed else "FAIL",
            "pcap_path": str(pcap_path),
            "pcap_sha256": sha256_file(pcap_path),
            "pcap_bytes": len(raw_pcap),
            "tcp_frame_count": len(tcp_lines),
            "http_frame_count": len(http_lines),
            "ws_frame_count": len(ws_payload_lines),
            "ws_l2_frame_count": len(ws_l2_sizes),
            "ws_l2_sizes_unique": sorted(set(ws_l2_sizes)),
            "ws_non_bucket_count": len(ws_non_bucket),
            "udp_probes_sent": 1000,
            "udp_probe_reply_bytes": udp_probe_reply_bytes,
            "udp_replies_to_probe_port_in_pcap": udp_replies_to_probe_port,
            "udp_node_datagram_count": len(udp_node_sent_lengths),
            "udp_node_datagram_sizes_unique": sorted(set(udp_node_sent_lengths)),
            "udp_non_bucket_count": len(non_bucket_udp),
            "udp_session_tag_count": len(udp_session_tags),
            "udp_duplicate_tag_count": udp_duplicate_tag_count,
            "http_probes_sent": 100,
            "http_404_count": http_404_count,
            "http_custom_headers": http_custom_headers,
            "forbidden_wire_token_hits": forbidden_hits,
            "dns_queries_in_pcap": len(dns_queries),
            "non_loopback_packets": len(non_loopback),
            "store_files": len(store_files),
            "store_plaintext_leak": store_plaintext_leak,
            "store_bad_perms": store_bad_perms,
            "udp_turn_verified": "ACK:lab-udp-1:PCERT_LAB_SECRET_UDP_PROMPT_42" in udp_reply,
            "two_hop_relay_turn_verified": "ACK:lab-2hop-1:PCERT_LAB_SECRET_2HOP_PROMPT_99" in relay_reply,
            "tier2_turn_verified": "ACK:lab-tier2-1:PCERT_LAB_SECRET_TIER2_ONION_77" in tier2_reply,
            "tier2_socks5_atyp_domain": socks_state["atyp"] == 0x03,
            "tier2_cli_guardrails": tier2_guardrails,
            "live_tor_v3": live_tor_report,
        }
        report_path = out_dir / "stage4_audit.json"
        report_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
        print(json.dumps(report, indent=2))
        return 0 if passed else 1
    finally:
        if tcpdump_proc is not None:
            tcpdump_proc.terminate()
            try:
                tcpdump_proc.wait(timeout=3)
            except Exception:
                tcpdump_proc.kill()
        for p in procs:
            if p.poll() is None:
                p.kill()
                p.wait()
        shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
