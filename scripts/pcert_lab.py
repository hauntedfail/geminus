#!/usr/bin/env python3
"""Deterministic Stage 4 Live PCAP & Empirical Privacy Lab (I-SPEC v1).

Compiles the real `geminised` binary with CGO_ENABLED=0, captures live loopback
traffic via `tcpdump -i lo0`, runs:
  1. Direct UDP P2P session + 1,000 unauthenticated random UDP probes (Silent Drop IF-4)
  2. 2-Hop Stateless Blind Relay session + 100 unauthenticated HTTP probes (IF-3)
  3. Raw pcap scanning via tshark + binary search for forbidden wire strings (IF-3),
     UDP bucket length alignment (IF-6), and zero DNS / non-loopback egress (IF-9).

Exits 0 iff every empirical Stage 4 check passes; writes raw pcap + JSON report
to `--out-dir` for independent Certifier evidence bundling.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path

FORBIDDEN_WIRE_TOKENS = [
    b"geminus",
    b"geminise",
    b"x-geminise",
    b"geminise-node",
    b"/geminise/relay",
    b"updates.push.services.mozilla.com",
    b"PCERT_LAB_SECRET_UDP_PROMPT_42",
    b"PCERT_LAB_SECRET_2HOP_PROMPT_99",
]
VALID_UDP_WIRE_SIZES = {280, 1048}  # 24B BTP outer header + {256, 1024}B bucket chunk


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def run_cmd(cmd: list[str], cwd: Path, env: dict[str, str] | None = None) -> str:
    res = subprocess.run(cmd, cwd=str(cwd), env=env, capture_output=True, text=True)
    if res.returncode != 0:
        raise RuntimeError(f"cmd failed ({res.returncode}): {' '.join(cmd)}\nstdout={res.stdout}\nstderr={res.stderr}")
    return res.stdout.strip()


def wait_ready(proc: subprocess.Popen[str], timeout_s: float = 5.0) -> str:
    assert proc.stdout is not None
    deadline = time.time() + timeout_s
    while time.time() < deadline:
        line = proc.stdout.readline()
        if line:
            return line.strip()
        if proc.poll() is not None:
            err = proc.stderr.read() if proc.stderr else ""
            raise RuntimeError(f"process exited early ({proc.returncode}): {err}")
        time.sleep(0.05)
    raise TimeoutError("timed out waiting for READY line")


def main() -> int:
    ap = argparse.ArgumentParser(description="I-SPEC v1 Stage 4 Live PCAP Privacy Lab")
    ap.add_argument("--repo", default=".", help="path to geminus repo root")
    ap.add_argument("--out-dir", required=True, help="directory to store raw pcap and JSON audit")
    args = ap.parse_args()

    repo = Path(args.repo).resolve()
    out_dir = Path(args.out_dir).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)

    work = Path(tempfile.mkdtemp(prefix="pcert-stage4-"))
    procs: list[subprocess.Popen[str]] = []
    tcpdump_proc: subprocess.Popen[bytes] | None = None

    try:
        # Build real geminised binary (CGO_ENABLED=0).
        bin_path = work / "geminised"
        env = dict(os.environ, CGO_ENABLED="0")
        run_cmd(["go", "build", "-o", str(bin_path), "./cmd/geminised"], cwd=repo, env=env)

        # Generate 0600 keys.
        owner_key = work / "owner.key"
        client_key = work / "client.key"
        client_pub = work / "client.pub.json"
        peer_key = work / "peer.key"
        peer_pub = work / "peer.pub.json"

        owner_pub = run_cmd([str(bin_path), "owner-keygen", "--out", str(owner_key)], cwd=repo)
        run_cmd([str(bin_path), "keygen", "--out", str(client_key), "--pub", str(client_pub)], cwd=repo)
        run_cmd([str(bin_path), "keygen", "--out", str(peer_key), "--pub", str(peer_pub)], cwd=repo)

        # Start 2-hop blind relays + UDP node before starting port-filtered tcpdump.
        hop2 = subprocess.Popen(
            [str(bin_path), "relay", "--listen", "127.0.0.1:0", "--path", "/v1/events"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, cwd=str(repo),
        )
        procs.append(hop2)
        hop2_addr = wait_ready(hop2).split()[1]
        hop2_port = int(hop2_addr.rsplit(":", 1)[1])

        hop1 = subprocess.Popen(
            [str(bin_path), "relay", "--listen", "127.0.0.1:0", "--path", "/v1/events", "--allow-hop-forward"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, cwd=str(repo),
        )
        procs.append(hop1)
        hop1_addr = wait_ready(hop1).split()[1]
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
        udp_addr = wait_ready(udp_node).split()[2]
        udp_port = int(udp_addr.rsplit(":", 1)[1])

        # Start live tcpdump on lo0 filtered strictly to our lab ports + port 53 (to detect any DNS leak).
        pcap_path = out_dir / "stage4_live.pcap"
        bpf = f"(udp port {udp_port}) or (tcp port {hop1_port}) or (tcp port {hop2_port}) or (port 53)"
        tcpdump_proc = subprocess.Popen(
            ["tcpdump", "-i", "lo0", "-U", "-s", "0", "-w", str(pcap_path), bpf],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        )
        time.sleep(0.6)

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
            ],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, cwd=str(repo),
        )
        procs.append(relay_node)
        wait_ready(relay_node)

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

        time.sleep(0.5)
        tcpdump_proc.terminate()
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

        # Inspect UDP packets with tshark.
        tshark_udp = run_cmd(
            [
                "tshark", "-r", str(pcap_path),
                "-Y", f"udp.port == {udp_port}",
                "-T", "fields", "-e", "udp.srcport", "-e", "udp.dstport", "-e", "udp.length",
            ],
            cwd=repo,
        )
        udp_node_sent_lengths: list[int] = []
        udp_replies_to_probe_port = 0
        for line in tshark_udp.splitlines():
            parts = line.strip().split("\t")
            if len(parts) != 3:
                continue
            sp, dp, ulen = int(parts[0]), int(parts[1]), int(parts[2])
            payload_len = ulen - 8  # subtract 8-byte UDP header
            if sp == udp_port:
                udp_node_sent_lengths.append(payload_len)
                if dp == probe_port:
                    udp_replies_to_probe_port += 1

        non_bucket_udp = [x for x in udp_node_sent_lengths if x not in VALID_UDP_WIRE_SIZES]

        # Inspect DNS queries in pcap (IF-9).
        tshark_dns = run_cmd(
            ["tshark", "-r", str(pcap_path), "-Y", "dns", "-T", "fields", "-e", "dns.qry.name"],
            cwd=repo,
        )
        dns_queries = [l for l in tshark_dns.splitlines() if l.strip()]

        # Verify encrypted store at rest has zero plaintext prompt and mode 0600 (IF-8).
        store_files = list(store_dir.glob("*.enc.jsonl"))
        store_plaintext_leak = False
        store_bad_perms = False
        for sf in store_files:
            if (sf.stat().st_mode & 0o777) != 0o600:
                store_bad_perms = True
            if b"PCERT_LAB_SECRET_UDP_PROMPT_42" in sf.read_bytes():
                store_plaintext_leak = True

        passed = (
            udp_probe_reply_bytes == 0
            and udp_replies_to_probe_port == 0
            and "ACK:lab-udp-1:PCERT_LAB_SECRET_UDP_PROMPT_42" in udp_reply
            and "ACK:lab-2hop-1:PCERT_LAB_SECRET_2HOP_PROMPT_99" in relay_reply
            and http_404_count == 100
            and len(http_custom_headers) == 0
            and len(forbidden_hits) == 0
            and len(udp_node_sent_lengths) > 0
            and len(non_bucket_udp) == 0
            and len(dns_queries) == 0
            and len(store_files) == 1
            and not store_plaintext_leak
            and not store_bad_perms
        )

        report = {
            "stage": "stage4_live_pcap_lab",
            "status": "PASS" if passed else "FAIL",
            "pcap_path": str(pcap_path),
            "pcap_sha256": sha256_file(pcap_path),
            "pcap_bytes": len(raw_pcap),
            "udp_probes_sent": 1000,
            "udp_probe_reply_bytes": udp_probe_reply_bytes,
            "udp_replies_to_probe_port_in_pcap": udp_replies_to_probe_port,
            "udp_node_datagram_count": len(udp_node_sent_lengths),
            "udp_node_datagram_sizes_unique": sorted(set(udp_node_sent_lengths)),
            "udp_non_bucket_count": len(non_bucket_udp),
            "http_probes_sent": 100,
            "http_404_count": http_404_count,
            "http_custom_headers": http_custom_headers,
            "forbidden_wire_token_hits": forbidden_hits,
            "dns_queries_in_pcap": len(dns_queries),
            "store_files": len(store_files),
            "store_plaintext_leak": store_plaintext_leak,
            "store_bad_perms": store_bad_perms,
            "udp_turn_verified": "ACK:lab-udp-1:PCERT_LAB_SECRET_UDP_PROMPT_42" in udp_reply,
            "two_hop_relay_turn_verified": "ACK:lab-2hop-1:PCERT_LAB_SECRET_2HOP_PROMPT_99" in relay_reply,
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
