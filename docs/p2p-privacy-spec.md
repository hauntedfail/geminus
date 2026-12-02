# geminus P2P Privacy-Specialized Architecture Specification

Status: Implemented on `feat/p2p-privacy-v1` (zero third-party Go dependencies, zero CGo)
Contract: [docs/p2p-certification-contract.md](p2p-certification-contract.md)
Audit Baseline: [VERDICT.md](../verification/pcert/97d30f02f79bd268bf47491f8ec4e5c21dcb2103/VERDICT.md) (Round 3: Tier 1 CERTIFIED, Tier 2 CERTIFIED)

## 1. Overview

`geminus` provides a genuine, central-server-free P2P Privacy transport alongside its optional central Honcho channel. No mandatory central directory, relay, or Honcho server is required for peer-to-peer operation.

The P2P Privacy stack enforces strict three-layer separation:

```text
Layer 3: internal/p2pwire + plugin/geminish/p2p_wire.py & p2p_bridge.py
  - Canonical Ed25519 owner prompts bound to target_peer_pubkey (blocks A4 redirection)
  - Peer-signed outputs, stream deltas, and node cards (zero shared HMAC)
  - Fail-closed transport policy (zero silent fallback to Honcho/plaintext/push)
  - Profile-scoped ChaCha20-Poly1305 encrypted LocalStore (0700/0600 on Unix; owner-only ACLs on Windows)
          |
Layer 2: internal/p2pcrypto (End-to-End Post-Quantum Session)
  - Hybrid PQ Noise_IK handshake (X25519 + Go stdlib crypto/mlkem ML-KEM-768)
  - Signal-style Double Ratchet + periodic ML-KEM-768 re-encapsulation
    (1-RTT / 2 half-steps for full PCS recovery after live responder DH+KEM compromise;
     re-attached transition headers + crossed-ratchet resilience)
  - Strict bucket padding (256B / 1024B / 4096B / k*4096B) + 40-80ms stream coalescing
    (encrypted inner frame kind; no outer flagCover bit)
  - Briar/Bramble BTP rotating ephemeral demux tags (O(1) lookup, zero cleartext PeerID,
    cross-endpoint CSPRNG intro-slot randomization, pre-session epoch refresh)
          |
Layer 1: internal/p2p (Pluggable Outer Bearers — Zero Static IDs / Zero Group Keys)
  - Tier 1 Base Bearer: TLS 1.3 / RFC 6455 WSS over TCP/443 to zero-ID stateless blind relays
    (1-hop or distinct-operator 2-hop splicing; opaque 32B unidirectional slots; plain 404 on probes)
  - Tier 1 Direct Promotion: Direct UDP with BTP rotating tags, masked chunk headers,
    <=1048B datagrams (below 1280B IPv6 MTU), and true Silent Drop (0 bytes on tag miss)
  - Tier 2 High-Anonymity Bearer: Pure-Go SOCKS5 (RFC 1928 ATYP=0x03) for Tor v3 .onion
    circuits with zero local DNS queries (--tier 2 rejects --udp-listen and enforces
    loopback-only --tcp-listen)
```

## 2. Cryptographic & Wire Hygiene Guarantees

1. **Zero shared group keys & randomized BTP intro slots (IF-1)**: Every peer pair `(A, B)` has independent static identities (`Ed25519` + `X25519` + `ML-KEM-768`), independent pairwise BTP intro secrets, and independent ephemeral handshake/ratchet keys. Handshake introduction tags use CSPRNG-randomized starting slot blocks (`IntroSlotBlockSize=8` across `IntroWindowSlots=1024`) via `RandomIntroSlotStart` so fresh endpoint instances within the same 5-minute epoch do not collide on slot `0`, and listener intro tag windows refresh proactively across epochs before a session exists.
2. **Zero-ID stateless relays (IF-2)**: `geminised relay` holds no accounts, no peer names, no static public keys, no decryption keys, and no disk logs. Non-loopback relays enforce TLS 1.3; in 2-hop mode (`--allow-hop-forward` on hop 1), hop 1 never observes peer B's endpoint, hop 2 never observes peer A's origin IP, and `ValidateHopTarget` blocks plaintext/private/loopback targets by default (with optional `--hop-allowlist`).
3. **Zero protocol fingerprint strings on the wire (IF-3)**: Neutral WebSocket path (`/v1/events`), standard RFC 6455 headers only, zero custom `X-*` headers, plain `404 Not Found` on non-WebSocket HTTP probes, and pseudorandom BTP-tagged UDP datagrams.
4. **True Silent Drop (IF-4)**: Any UDP datagram failing O(1) `TagTable` lookup is discarded immediately with zero bytes returned.
5. **Fail-closed privacy policy & Tier 2 CLI guardrails (IF-5)**: `ModeP2PPrivacyTier1` and `ModeP2PPrivacyTier2` never fall back automatically to plaintext, central Honcho, or third-party push services. The CLI accepts only `--tier 1` or `--tier 2`; `--tier 2` explicitly rejects `--udp-listen` (preventing direct UDP IP exposure) and enforces loopback-only `--tcp-listen` (for local Tor v3 `HiddenServicePort` forwarding).
6. **Qualified PCS healing & traffic-analysis shaping (IF-6)**:
   - **PCS recovery scope**: A single outgoing X25519 + ML-KEM-768 ratchet step heals immediately against compromise of symmetric root/chain keys or prior sender ephemeral keys. However, if an adversary holds the responder's **live** X25519 + ML-KEM-768 private keys together with the root key, that adversary can still derive the shared secrets for an initiator-only first half-step encapsulated to those compromised public keys. Full PCS recovery after live responder DH+KEM key compromise therefore requires **1-RTT (two half-steps, one in each direction)** so the compromised peer rotates its own DH + ML-KEM-768 keypairs and mixes fresh uncompromised entropy into the root key. Unacknowledged transition headers are re-attached so lost/reordered UDP datagrams and crossed bidirectional ratchet steps recover without wedging the session.
   - **Bucket padding & cover-traffic indistinguishability**: Every Layer 2 handshake and session frame is padded strictly into `{256, 1024, 4096}` or exact multiples of `4096` bytes; streaming deltas are coalesced on a clamped `40-80ms` micro-cadence with optional cover ticks. The unencrypted outer header carries **no** `flagCover` bit — frame kind (`FrameKindData` vs. `FrameKindCover`) is stored exclusively inside the AEAD-encrypted inner prefix so idle cover ticks and data ticks in the same bucket are indistinguishable on the wire.
7. **Target-bound owner authority & IF-7 verification scope (IF-7)**:
   - **Runtime enforcement**: Both Go (`internal/p2pwire`) and Python (`plugin/geminish/p2p_wire.py` + `plugin/geminish/p2p_bridge.py`) enforce canonical Ed25519 owner signature verification bound to `target_peer_pubkey`, rejecting cross-peer prompt redirection; `p2p_bridge.py` also enforces bounded `(target_peer, session_id, turn_nonce)` replay rejection.
   - **Formal verification scope**: ProVerif models (`verification/pcert/proverif/01_handshake_auth_and_nonredirect.pv`) verify the symbolic target-binding discipline (`not event(PeerAAcceptedPromptForB)`) under a Dolev-Yao adversary and ideal cryptographic primitives (uninterpreted AEAD, HKDF, DH, IND-CCA2 ML-KEM, and Ed25519 constructors). The proof establishes the modeled target-binding protocol discipline rather than a mechanical extraction from Go or Python source code.
8. **At-rest hygiene on Unix and Windows (IF-8)**: Private key files (`peer.key` and `owner.key`) and encrypted `LocalStore` directories/files enforce handle-based permission and owner checks (`ReadPrivateFileChecked` / `WritePrivateFileAtomic`). On Unix, the open file handle is verified via `f.Stat()` for regular file type, `0600` mode (`mode & 0o077 == 0`), and owner UID matching `os.Geteuid()`. On Windows (`internal/p2pcrypto/identity_windows.go`), staging files are created directly with a protected owner-only security descriptor (`O:<ownerSID>D:P(A;;GA;;;<ownerSID>)`) via `CreateFileW`, and loaded handles are verified via `GetSecurityInfo(f.Fd(), ...)` to reject any non-owner allow ACE or unprotected DACL.

## 3. CLI, Interactive TUI & Python Bridge Integration

### 3.1 Interactive TUI Mode (`geminus --p2p`)

`geminus --p2p` starts `internal/chat` in opt-in P2P Privacy mode without connecting to Honcho or Mozilla Push. It dials the configured peer over Tier 1 (direct UDP, 1-hop WSS relay, or 2-hop blind relay) or Tier 2 (Tor v3 SOCKS5 `.onion` validated as a 56-char base32 `.onion:<port>` destination), signs each turn with the local owner Ed25519 key bound to the remote peer's `target_peer_pubkey`, and renders coalesced peer-signed output deltas directly inside the interactive prompt-box TUI.

### 3.2 Standalone Daemon & Subcommand CLI (`geminus p2p` / `geminised`)

Both `geminus p2p ...` and standalone `geminised ...` expose the same pure-Go CLI:

- `geminus p2p keygen --out <peer.key> --pub <peer.pub.json>`
- `geminus p2p owner-keygen --out <owner.key>`
- `geminus p2p relay --listen <addr> [--tls-cert ... --tls-key ...] [--allow-hop-forward] [--hop-allowlist <hosts>]`
- `geminus p2p node --identity <peer.key> --peer-pub <client.pub.json> --owner-pub <hex> [--tier 1|2] (--udp-listen <addr> | --tcp-listen <loopback:port> | --relay <url> --slot-in <hex> --slot-out <hex>) [--store-dir <dir>] [--cover] [--serve] [--conn-timeout <dur>] [--bridge-cmd <cmd> | --exec <cmd>]`
- `geminus p2p dial --identity <client.key> --peer-pub <peer.pub.json> --owner-key <owner.key> (--udp <addr> | --relay <url> | --hop1 <url> --hop2 <url> | --tor-socks5 <addr> --onion <v3-onion:port>) --prompt <text>`

### 3.3 Fail-Closed Python Agent Runtime Bridge (`plugin/geminish/p2p_bridge.py`)

To execute real local agent runtimes (`hermes`, `claude`, `codex`, etc.) on the remote peer without Honcho, `geminised node --bridge-cmd` spawns the fail-closed stdio worker `plugin/geminish/cli.py p2p-exec` (backed by `plugin/geminish/p2p_bridge.py`):

- Command: `python3 plugin/geminish/cli.py p2p-exec --local-peer-pub <hex> --owner-pub <hex> [--cwd <dir>] [--replay-state <path>] [--timeout <sec>]`
- Wire protocol: `geminised` writes one signed JSON `PromptEnvelope` per stdin line; `p2p_bridge.py` independently re-verifies the canonical Ed25519 signature and `target_peer_pubkey` via `p2p_wire.verify_prompt_for_target`, rejects unsupported `tuning.mode` combinations for the selected runtime before execution, enforces fail-closed `(target_peer, session_id, turn_nonce)` replay rejection (persisted across worker restarts in both Go and Python), dispatches to the local agent runtime, and streams JSONL `delta` and final `output` objects back on stdout.
- Isolation: `cli.py p2p-exec` fast-paths directly into `p2p_bridge.py` with zero Honcho, central relay, OTA, or third-party push imports or network calls (IF-5 / IF-7 / IF-9).

## 4. Certification Status & Known Boundaries

See the independent Gate 4 Round 3 audit record in [VERDICT.md](../verification/pcert/97d30f02f79bd268bf47491f8ec4e5c21dcb2103/VERDICT.md) (audited against signed commit `97d30f0`, followed by post-Round-3 hardening commits verified against Stage 4 `--live-tor require` including external-interface DNS monitoring):

- **Tier 1 (`P-CERT-Core`)**: **CERTIFIED (`PASS`)** on ProVerif 2.05, Lean 4 (`0 sorry`), race-enabled Go/Python adversarial test suites, and Stage 4 live PCAP forensics. Does not claim IP anonymity against A6 (Global Passive Adversary) or against a direct UDP peer.
- **Tier 2 (`P-CERT-Anon`)**: **CERTIFIED (`PASS`)** with strict `--tier 2` CLI guardrails (`--udp-listen` rejected, literal loopback `--tcp-listen` enforced before and after `net.Listen`, strict 56-char Tor v3 `.onion:<port>` destination validation) and real public Tor v3 Onion Service circuit capture (`Tor 0.4.9.17`, `0` DNS queries on both loopback and default-route external interface, `0` forbidden wire strings, `100%` L2 bucket alignment). Does not claim anonymity against A6 (Global Passive Adversary).
- **Formal model & platform boundaries**: ProVerif and Lean 4 models prove symbolic/mathematical invariants under ideal cryptographic assumptions and are correlated with the Go/Python implementation via code audit and adversarial test suites rather than automated AST extraction. Windows creation-time DACL enforcement (`identity_windows.go`) is audited statically and cross-compiled (`GOOS=windows GOARCH=amd64`, including `identity_windows_test.go`), pending live Windows kernel test execution.
