# geminus P2P Privacy-Specialized Certification Contract (P-CERT v1 & I-SPEC v1)

Status: Frozen Specification (P-CERT v1 / I-SPEC v1 — frozen prior to implementation; audited against target commits under `verification/pcert/<sha>/`)
Specification: [docs/p2p-privacy-spec.md](p2p-privacy-spec.md)
Governance: Independent Certifier (separate subagent / separate session, never the implementer)

## Part 1: Certification Definition (P-CERT v1)

### 1.1 Adversary Classes

| Class | Name | Capabilities |
|---|---|---|
| **A1** | Passive Local / ISP Observer | Records all packets on LAN/WAN links (timing, sizes, IPs, ports, handshakes, DNS). Cannot modify packets. |
| **A2** | Active Network Attacker / Modern DPI | Injects, replays, reorders, drops, or MITMs packets; performs active port probing, TCP stream reassembly, JA4/JA4+ fingerprinting, flow correlation, and SNI A-record verification. |
| **A3** | Malicious / Compromised Blind Relay | Controls one relay (or all single-hop relays), logs all forwarded frames, timestamps, and source IPs, and attempts frame injection, replay, or correlation. |
| **A4** | Compromised Sibling Peer | Holds valid keys for Peer B (a legitimate fleet peer) and attempts to decrypt, impersonate, forge, or redirect traffic between Owner and Peer A. |
| **A5** | Post-Compromise & HNDL Quantum Adversary | Records historical ciphertext today and later steals live keys at time `t` or breaks classical ECDH with a quantum computer. |
| **A6** | Global Passive Adversary (GPA) | Observes ingress and egress traffic simultaneously across multiple ASes. |

### 1.2 Honest Certification Tiers

- **Tier 1 (`P-CERT-Core`)**: Full defense against **A1, A2, A3 (content/integrity; plus IP-unlinkability in 2-hop relay mode), A4, and A5**. Does not claim IP anonymity against **A6 (GPA)** or against a direct UDP peer.
- **Tier 2 (`P-CERT-Anon`)**: All Tier 1 guarantees plus IP-level unlinkability against **A1, single A3, and remote peer IP concealment** via mandatory Tor v3 Onion Service bearer (`SOCKS5 ATYP=0x03`).

### 1.3 Instant-FAIL Disqualifiers (IF-1 through IF-10)

Any single hit triggers an immediate **FAILED** verdict:

- **IF-1**: Shared group key used for encryption, authentication, or relay authorization across multiple peers.
- **IF-2**: Relay possessing decryption keys, long-term peer secrets, or plaintext routing identifiers.
- **IF-3**: Cleartext protocol identifier on the wire (`geminise-node`, `X-Geminise-*`, `/geminise/relay`, `User-Agent: geminus`, static custom ALPN, or cleartext PeerID).
- **IF-4**: Non-zero byte response to an unauthenticated UDP probe (Silent Drop violation).
- **IF-5**: Silent fallback to unencrypted transport, central Honcho, or third-party push while in P2P Privacy mode.
- **IF-6**: Unpadded streaming frames violating declared size buckets (`256B`/`1024B`/`4096B`/multiples of `4096B`).
- **IF-7**: Cross-peer prompt redirection success (Peer B replaying a valid Owner-signed prompt addressed to Peer B against Peer A).
- **IF-8**: Private keys, session keys, or raw prompts written to logs, errors, or files with mode != `0600`/`0700`.
- **IF-9**: Any third-party network call (DNS, STUN, Honcho, Mozilla Push, OTA) during an offline LAN P2P session.
- **IF-10**: Any certification claim backed only by implementer prose without raw, independently re-runnable artifacts.

## Part 2: Inspection & Evidence Protocol (I-SPEC v1)

### 2.1 Certifier Independence Charter

1. Certifier runs in a separate cold-context session that did not author the design or implementation.
2. Certifier verifies directly from the clean target Git commit SHA (`git status --porcelain` empty) and re-runs all stages independently.
3. Immutable evidence bundle stored under `verification/pcert/<commit-sha>/` with raw logs, tool versions, `pcap` SHA-256, and formal prover outputs.
4. Every PASS verdict explicitly discloses the proved properties, formal assumptions, and empirical boundaries.

### 2.2 Five-Stage Verification Pipeline

- **Stage 1 (Formal & Symbolic Proofs)**:
  - ProVerif 2.05 symbolic verification (`verification/pcert/proverif/*.pv`): secrecy, mutual auth, PFS, PCS, HNDL quantum resistance, and owner-prompt non-redirectability.
  - Lean 4 proofs (`verification/pcert/lean/P2PInvariants.lean`): fail-closed policy, monotonic replay window, bucket padding invariants, and pairwise domain isolation (`0 sorry`, standard axioms only).
- **Stage 2 (Static, Dependency & Boundary Audit)**:
  - Zero third-party Go deps, `CGO_ENABLED=0` cross-compile across `darwin/arm64`, `linux/amd64`, `windows/amd64`, static wire-string & boundary audit, `birkin check --run-verify`, and `birkin prove`.
- **Stage 3 (Deterministic Adversarial Test Suite)**:
  - `go test -race -count=1 ./...` and Python `unittest`/`pytest` covering A2 tamper/replay/reorder, A3 malicious single/2-hop relay, A4 compromised sibling peer, A5 PFS/PCS snapshot tests, and cross-language Go/Python Layer 3 verification.
- **Stage 4 (Live Network Capture & Empirical Privacy Lab)**:
  - `python3 scripts/pcert_lab.py --repo . --out-dir <bundle>` capturing real `tcpdump -i lo0` traffic from compiled `geminised` binaries, sending 1,000 UDP probes + 100 HTTP probes, verifying 0 forbidden wire strings, 0 probe reply bytes, 100% bucket alignment, 0 DNS queries, and `0600` encrypted local store.
- **Stage 5 (Independent Verdict)**:
  - Signed verdict (`CERTIFIED (Tier 1 / Tier 2)`, `CONDITIONAL / BLOCKED`, or `FAILED`) referencing exact commit SHA and raw evidence hashes.
