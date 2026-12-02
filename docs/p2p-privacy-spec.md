# geminus P2P Privacy-Specialized Architecture Specification

Status: Implemented on `feat/p2p-privacy-v1` (zero third-party Go dependencies, zero CGo)
Contract: [docs/p2p-certification-contract.md](p2p-certification-contract.md)

## 1. Overview

`geminus` provides a genuine, central-server-free P2P Privacy transport alongside its optional central Honcho channel. No mandatory central directory, relay, or Honcho server is required for peer-to-peer operation.

The P2P Privacy stack enforces strict three-layer separation:

```text
Layer 3: internal/p2pwire (Signed Authority & Encrypted Local State)
  - Canonical Ed25519 owner prompts bound to target_peer_pubkey (blocks A4 redirection)
  - Peer-signed outputs, stream deltas, and node cards (zero shared HMAC)
  - Fail-closed transport policy (zero silent fallback to Honcho/plaintext/push)
  - Profile-scoped ChaCha20-Poly1305 encrypted LocalStore (0700/0600)
          |
Layer 2: internal/p2pcrypto (End-to-End Post-Quantum Session)
  - Hybrid PQ Noise_IK handshake (X25519 + Go stdlib crypto/mlkem ML-KEM-768)
  - Signal-style Double Ratchet + periodic ML-KEM-768 re-encapsulation (PFS + PCS + HNDL)
  - Strict bucket padding (256B / 1024B / 4096B / k*4096B) + 40-80ms stream coalescing
  - Briar/Bramble BTP rotating ephemeral demux tags (O(1) lookup, zero cleartext PeerID)
          |
Layer 1: internal/p2p (Pluggable Outer Bearers — Zero Static IDs / Zero Group Keys)
  - Tier 1 Base Bearer: TLS 1.3 / RFC 6455 WSS over TCP/443 to zero-ID stateless blind relays
    (1-hop or distinct-operator 2-hop splicing; opaque 32B unidirectional slots; plain 404 on probes)
  - Tier 1 Direct Promotion: Direct UDP with BTP rotating tags, masked chunk headers,
    <=1048B datagrams (below 1280B IPv6 MTU), and true Silent Drop (0 bytes on tag miss)
  - Tier 2 High-Anonymity Bearer: Pure-Go SOCKS5 (RFC 1928 ATYP=0x03) for Tor v3 .onion
    circuits with zero local DNS queries
```

## 2. Cryptographic & Wire Hygiene Guarantees

1. **Zero shared group keys (IF-1)**: Every peer pair `(A, B)` has independent static identities (`Ed25519` + `X25519` + `ML-KEM-768`), independent pairwise BTP intro secrets, and independent ephemeral handshake/ratchet keys.
2. **Zero-ID stateless relays (IF-2)**: `geminised relay` holds no accounts, no peer names, no static public keys, no decryption keys, and no disk logs. In 2-hop mode (`--allow-hop-forward` on hop 1), hop 1 never observes peer B's endpoint and hop 2 never observes peer A's origin IP.
3. **Zero protocol fingerprint strings on the wire (IF-3)**: Neutral WebSocket path (`/v1/events`), standard RFC 6455 headers only, zero custom `X-*` headers, plain `404 Not Found` on non-WebSocket HTTP probes, and pseudorandom BTP-tagged UDP datagrams.
4. **True Silent Drop (IF-4)**: Any UDP datagram failing O(1) `TagTable` lookup is discarded immediately with zero bytes returned.
5. **Fail-closed privacy policy (IF-5)**: `ModeP2PPrivacyTier1` and `ModeP2PPrivacyTier2` never fall back automatically to plaintext, central Honcho, or third-party push services.
6. **Traffic-analysis shaping (IF-6)**: Every Layer 2 handshake and session frame is padded strictly into `{256, 1024, 4096}` or exact multiples of `4096` bytes; streaming deltas are coalesced on a clamped `40-80ms` micro-cadence with optional cover ticks.
7. **Target-bound owner authority (IF-7)**: Both Go (`internal/p2pwire`) and Python (`plugin/geminish/p2p_wire.py`) verify canonical Ed25519 owner signatures bound to `target_peer_pubkey`.
8. **At-rest hygiene (IF-8)**: Private key files and encrypted local session stores enforce `0700` directories and `0600` files, refusing permissive modes on load.

## 3. CLI Entry Points

Both `geminus p2p ...` and standalone `geminised ...` expose the same pure-Go CLI:

- `geminus p2p keygen --out <peer.key> --pub <peer.pub.json>`
- `geminus p2p owner-keygen --out <owner.key>`
- `geminus p2p relay --listen <addr> [--tls-cert ... --tls-key ...] [--allow-hop-forward]`
- `geminus p2p node --identity <peer.key> --peer-pub <client.pub.json> --owner-pub <hex> (--udp-listen <addr> | --relay <url> --slot-in <hex> --slot-out <hex>)`
- `geminus p2p dial --identity <client.key> --peer-pub <peer.pub.json> --owner-key <owner.key> (--udp <addr> | --relay <url> | --hop1 <url> --hop2 <url> | --tor-socks5 <addr> --onion <host:port>) --prompt <text>`
