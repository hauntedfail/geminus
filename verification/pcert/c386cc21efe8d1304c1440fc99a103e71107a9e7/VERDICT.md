# geminus P2P Privacy-Specialized Certification Verdict Report — Round 2 (P-CERT v1 / I-SPEC v1)

- **Overall Verdict**:
  - **Tier 1 (`P-CERT-Core`)**: **CERTIFIED (PASS)**
  - **Tier 2 (`P-CERT-Anon`)**: **CONDITIONAL** *(all protocol, CLI, SOCKS5 `ATYP=0x03`, 2-hop blind relay, and bucket-alignment mechanics verified PASS in Stage 3 & Stage 4 loopback lab; bounded by loopback SOCKS5 proxy rather than live public Tor v3 circuit and missing CLI `--tier 2` rejection of `--udp-listen`)*
- **Audit Role**: Fresh Independent Adversarial Certifier (Gate 4 — Round 2, cold context, read-only against repository)
- **Target Repository**: `/Users/vvx/projekt/go/geminus-p2p`
- **Target Commit SHA**: `c386cc21efe8d1304c1440fc99a103e71107a9e7`
- **Prior Baseline Audited**: `123fa3c2bf2aee77efc10c2199cc1da14a13c414` (Round 1 FAILED)
- **Working Tree**: Clean (`git status --porcelain` empty before and after all stages)
- **Commit Signature**: `git verify-commit HEAD` EXIT `0` — Good RSA signature (`921B4A7AD7FB3E22A4E5E63734DA85F7D6AC9041`, `Chrome Hearts (v) <supp@haunted.fail>`)
- **Audit Date**: 2026-12-02 UTC
- **Evidence Bundle**: `/Users/vvx/.hermes/cache/scratch/pcert-evidence-c386cc2/` (see `MANIFEST.sha256`)

---

## 1. Executive Summary

- **Instant-FAIL Disqualifiers (`IF-1..IF-10`)**: **0 triggered** across source audit, formal models, adversarial suites, and live `pcap` forensic inspection.
- **Round 1 Blocking Findings (`F1..F5`)**:
  - **F1 (Stage 4 Capture Integrity)**: **CLOSED** — `stage4_live.pcap` (321,451 bytes, 2,393 frames) genuinely captures UDP, TCP, HTTP, WebSocket, and Tier 2 SOCKS5 traffic (`tcp_frame_count=1382`, `http_frame_count=206`, `ws_frame_count=22`), verified independently by `tshark` and raw binary scan.
  - **F2 (UDP Handshake BTP Tag & Header Mask Reuse)**: **CLOSED** — `DeriveHandshakeDemuxTag` now uses distinct directional bytes (`DirHandshakeInitToResp=0`, `DirHandshakeRespToInit=3`) and per-chunk slots (`sendIntroSlot++`); independent pcap inspection confirmed **11/11 unique 16-byte BTP tags** and **11/11 unique 8-byte masked headers** (`0` duplicates across 4 `msg1` chunks, 4 `msg2` chunks, and 3 session frames).
  - **F3 (Relay Hop-Forward SSRF)**: **CLOSED** — `BlindRelayServer.ValidateHopTarget` blocks plaintext `ws://`/`http://` and loopback/RFC1918/link-local/CGNAT/ULA/multicast/unspecified/IPv4-mapped targets by default (`AllowLoopbackHop=false`), supports `--hop-allowlist`, and `dialWS` adds a 10s dial timeout with TLS 1.3 minimum and zero HTTP redirects. *(Non-blocking DNS-rebinding TOCTOU and open-public-WSS hardening advisories noted in §4.)*
  - **F4 (LocalStore HKDF Key Separation)**: **CLOSED** — `internal/p2p/cli.go:234` derives a dedicated 32-byte key via `hkdf.Key(sha256.New, localID.SignPriv.Seed(), nil, "p2p-local-store-v1", 32)` and calls `defer p2pcrypto.Zeroize(storeKey)`; repo-wide search confirmed zero remaining raw seed reuse.
  - **F5 (Tier 2 CLI Listener & Live Capture)**: **CLOSED (Loopback Lab Scope)** — `runCLINode` exposes `--tcp-listen` + `--tier 2` (`WrapStreamFrameConn`), and Stage 4 captures a live compiled `geminised` SOCKS5 `ATYP=0x03` `.onion` session with 100% bucket-aligned L2 frames (`4096B`, `1024B`) and 0 DNS queries. Tier 2 remains **CONDITIONAL** rather than unconditionally certified due to the two honest empirical/CLI boundaries documented in §4 and §5.
- **Stage 1 (Formal & Symbolic Proofs)**: **PASS** — ProVerif 2.05 (3/3 models, 8/8 queries `true`, independent non-vacuity check confirmed both session and owner-prompt events reachable), Lean 4 (11/11 theorems built cleanly in isolated copy, `0 sorry`, standard core axioms only), `birkin prove` (`PASS`, 15 theorems, 0 findings).
- **Stage 2 (Static, Dependency & Boundary Audit)**: **PASS** — `go.mod` has 0 third-party modules, `CGO_ENABLED=0` cross-compile succeeded for `darwin/arm64`, `linux/amd64`, `windows/amd64` (`geminus` + `geminised`), static boundary audit found 0 forbidden wire strings or legacy Honcho/push/HMAC paths in P2P packages, `birkin check --run-verify` `PASS`.
- **Stage 3 (Deterministic Adversarial Test Suite)**: **PASS** — `go test -race -count=1` passed 100% across `internal/p2pcrypto` (7/7), `internal/p2pwire` (5/5), `internal/p2p` (4/4, including `TestRelayHopForwardSSRFBlockedByDefault`), `test/p2p_binary_test.go` (1/1); Python `unittest` (34/34) and `pytest` (116/116).
- **Stage 4 (Live Network Capture & Empirical Privacy Lab)**: **PASS** — `scripts/pcert_lab.py` exited `0` (`status=PASS`), and independent forensic `tshark` + raw binary audit confirmed 0 forbidden wire strings (case-insensitive), 0 UDP probe reply bytes across 1,000 probes, 100/100 HTTP 404 responses with 0 custom headers, 11/11 unique UDP BTP tags & masked headers, 100% bucket alignment across UDP (`1048B = 24+1024`), 2-hop WebSocket (`1024B`, `4096B`), and Tier 2 TCP streams (`1024B`, `4096B`), 0 DNS queries, 0 non-loopback packets, `ATYP=0x03` `.onion` resolution, and `0600` encrypted LocalStore with 0 plaintext leaks.

---

## 2. Instant-FAIL Disqualifier Matrix (IF-1 through IF-10)

| ID | Disqualifier | Status | Verification Evidence |
|---|---|---|---|
| **IF-1** | Shared group key across multiple peers | **PASS (0 hits)** | Pairwise keys & `PairDomain` (`internal/p2pcrypto/identity.go`); Lean 4 `pairwise_domain_isolation`; `TestAdversaryA4SiblingPeerIsolation`; static import & code audit. |
| **IF-2** | Relay holding decryption keys, static secrets, or plaintext routing IDs | **PASS (0 hits)** | `internal/p2p/relay.go` stores only `[32]byte` opaque slots in RAM; `TestTwoHopBlindRelayA3InspectionAndUnlinkability`; `stage4_live.pcap` 22 WS frames carry opaque slots + encrypted L2 frames only. |
| **IF-3** | Cleartext protocol ID on wire (`geminise-node`, `X-Geminise-*`, `/geminise/relay`, `User-Agent: geminus`, custom ALPN, cleartext PeerID) | **PASS (0 hits)** | Static grep (`stage2/static_boundary_audit.out`); `stage4_live.pcap` case-insensitive binary scan = `0` hits across all 13 forbidden/secret tokens; all 103 HTTP requests use `/v1/events` with `Mozilla/5.0` (3 WS) or probe UA (100), 100/100 probes got standard `404` with zero custom headers (`all_http_header_names` verified). |
| **IF-4** | Non-zero byte response to unauthenticated UDP probe (Silent Drop) | **PASS (0 hits)** | `internal/p2p/udp_bearer.go:255-264`; `TestDirectUDPAndSilentDrop1000Probes`; `stage4_live.pcap` verified `1000` UDP probes sent to node port `56839` received `0` bytes (`udp_probe_reply_bytes=0`, `replies_to_probe=0`). |
| **IF-5** | Silent fallback to unencrypted transport, central Honcho, or third-party push in P2P Privacy mode | **PASS (0 hits)** | `internal/p2pwire/policy.go`; Lean 4 `fail_closed_no_silent_fallback` & `fail_closed_multi_step`; `birkin prove` state machine `p2p-fail-closed-policy`; `TestFailClosedPolicyNoSilentFallback`; 0 Honcho/push imports in `internal/p2p*` or `cmd/geminised`. |
| **IF-6** | Unpadded streaming frames violating `{256, 1024, 4096, k*4096}` | **PASS (0 hits)** | `internal/p2pcrypto/shaping.go`; Lean 4 `bucket_always_aligned`; `TestRatchetA2TamperReplayReorderAndBuckets`; independent `stage4_live.pcap` audit verified 100% alignment: UDP `11/11` datagrams = `1048B (24+1024)`, WS `18/18` L2 frames ∈ `{1024, 4096}`, Tier 2 TCP streams `12/12` L2 frames ∈ `{1024, 4096}` with `0` leftover bytes. |
| **IF-7** | Cross-peer prompt redirection success (Peer B -> Peer A) | **PASS (0 hits)** | ProVerif Model 01 (`RESULT not event(PeerAAcceptedPromptForB) is true.`); Go `TestA4OwnerPromptBindingAndNonRedirectability`; Python `plugin/geminish/tests` cross-language test suite (`34/34 OK`). |
| **IF-8** | Private/session keys or raw prompts written to logs, errors, or files with mode != `0600`/`0700` | **PASS (0 hits)** | `identity.go` & `store.go` enforce `0700`/`0600` and refuse `&0o077 != 0`; `cli.go:234-239` derives domain-separated HKDF-SHA256 store key (`p2p-local-store-v1`) and zeroizes it; `cli.go:100-105` enforces `0600` on owner seed; Stage 4 verified `store_files=1`, `store_plaintext_leak=false`, `store_bad_perms=false`. *(Only public peer JSON `--pub` uses `0644`.)* |
| **IF-9** | Any third-party network call (DNS, STUN, Honcho, Mozilla Push, OTA) during offline LAN P2P | **PASS (0 hits)** | `stage4_live.pcap` verified `dns_or_port53=0`, `non_loopback_v4=0`, `non_loopback_v6=0`; zero third-party network imports in `internal/p2p*`; `tor_bearer.go:68-71` enforces SOCKS5 `ATYP=0x03`. |
| **IF-10** | Certification claim backed only by implementer prose without raw re-runnable artifacts | **PASS (0 hits)** | Every stage (Stages 1–4) was independently re-executed from clean signed commit `c386cc21efe8d1304c1440fc99a103e71107a9e7` with raw outputs, pcap, and `MANIFEST.sha256` preserved in the evidence bundle. |

---

## 3. Tool Versions & Stage 1–4 Raw Metrics

### Tool Versions
- `proverif`: `Proverif 2.05` (`/Users/vvx/.local/bin/proverif`)
- `lean` / `lake`: `Lean 4.36.0` / `Lake 5.0.0-src+611c117`
- `birkin`: `birkin 0.8.0`
- `go`: `go version go1.27.4 darwin/arm64`
- `python3`: `Python 3.13.7`
- `tcpdump`: `tcpdump version 4.99.1 -- Apple version 158 libpcap version 1.10.1`
- `tshark`: `TShark (Wireshark) 4.6.9`

### Stage 1 — Formal & Symbolic Proofs (**PASS**)
- **ProVerif 2.05**:
  - `01_handshake_auth_and_nonredirect.pv` (EXIT `0`, sha256 `df20d9cb490e2b2c43e4e37097305bf260c8e2d74f58169cdd7baa882d760c9a`):
    - `RESULT not attacker(secret_prompt_A[]) is true.`
    - `RESULT not attacker(secret_output_A[]) is true.`
    - `RESULT inj-event(PeerAcceptsSession(pI,kI,pR,kR,sk_2)) ==> inj-event(InitStartsSession(pI,kI,pR,kR,sk_2)) is true.`
    - `RESULT inj-event(PeerAcceptsOwnerPrompt(target,sess_1,nonce_1,p)) ==> inj-event(OwnerSignsPromptFor(target,sess_1,nonce_1,p)) is true.`
    - `RESULT not event(PeerAAcceptedPromptForB) is true.`
  - Independent Non-Vacuity Reachability Check (`stage1/01_reachability_check.out`, EXIT `0`, sha256 `18b2d97e809895411f23f6de122a8e1502e652c5b8a7c90a6bdb024e626d70ae`):
    - `RESULT not event(PeerAcceptsSession(pI,kI,pR,kR,sk_2)) is false.` (reachable)
    - `RESULT not event(PeerAcceptsOwnerPrompt(target,sess_1,nonce_1,p)) is false.` (reachable)
  - `02_pfs_pcs_ratchet.pv` (EXIT `0`, sha256 `9186990c0e20796a4fb83628e3e2f12960f7c473ec3c9426892da0b07d2b3f08`):
    - `RESULT not attacker(payload_e0[]) is true.` (PFS)
    - `RESULT not attacker(payload_e2[]) is true.` (PCS)
  - `03_hndl_quantum.pv` (EXIT `0`, sha256 `a514b10eb06badf9b2181af970cb4ed0fc3c9156c3123068a1babdf6eede8859`):
    - `RESULT not attacker_p1(payload_hndl[]) is true.` (HNDL quantum resistance)
- **Lean 4 (`verification/pcert/lean/P2PInvariants.lean`)**:
  - Built from an isolated scratch copy (`stage1/lean_build.out`, EXIT `0`, `Build completed successfully (4 jobs)`).
  - `#print axioms` on all 11 theorems (`stage1/lean_axioms.out`, sha256 `ba96ad70373e8092ebcf97b8e8fc117bbed11f2d3625273b76533f0442f44225`): **0 `sorry`** (only comment text on line 4), **only standard Lean core axioms** (`propext`, `Classical.choice`, `Quot.sound`).
- **Birkin Prove** (`stage1/birkin_prove.out`, sha256 `4d75d12cc3e6837c026c48b839716fad0017911cdd0ec236bd5602564e8be98a`):
  - `status=PASS theorems=15 findings=0 (2439ms)` (architecture DAG acyclic, `p2p-fail-closed-policy`, Lean project `p2p-invariants`).

### Stage 2 — Static, Dependency & Boundary Audit (**PASS**)
- `go.mod` / `go list -m all` (`stage2/go_modules.out`): **0 third-party dependencies** (`github.com/hauntedfail/geminus` only).
- `go list` import graph (`stage2/go_imports.out`): `internal/p2pcrypto`, `internal/p2pwire`, `internal/p2p`, and `cmd/geminised` use Go stdlib + `internal/e2ee` only; zero Honcho, push, or legacy HMAC dependencies.
- `CGO_ENABLED=0` Cross-Compile (`stage2/cross_compile.out`): **6/6 binaries built cleanly**:
  - `geminus-darwin-arm64` (`8f632461d719...`), `geminised-darwin-arm64` (`ac42db0a151d...`)
  - `geminus-linux-amd64` (`f367998fcb64...`), `geminised-linux-amd64` (`3af37fd6f9ff...`)
  - `geminus-windows-amd64.exe` (`74909c8ce6bb...`), `geminised-windows-amd64.exe` (`499f8c5e98e8...`)
- `birkin check --run-verify` (`stage2/birkin_check.out`, sha256 `fb5bde79d304b297881d4c453aa46850579054734a992bb3732961548a25d317`):
  - `status=PASS files=210 findings=9 (69073ms)` — all 4 verify gates PASS (`go vet`, `go test ./... -count=1`, `unittest`, `pytest`); the 9 findings are pre-existing non-blocking `ARCH_FILE_TOO_LARGE` warnings exclusively in legacy non-P2P files (`internal/chat/*`, `internal/tui/helix.go`, `internal/wire/wire.go`, `plugin/geminish/bridge.py`).

### Stage 3 — Deterministic Adversarial Test Suite (**PASS**)
- `go test -v -race -count=1 ./internal/p2pcrypto/... ./internal/p2pwire/... ./internal/p2p/...` (`stage3/go_p2p_race.out`, sha256 `d48e13d2f8ccee5ef28a3a2a54a79a737b47c817798cfd0e3c2f40ba8e301c42`):
  - `internal/p2pcrypto`: **7/7 PASS** (including F6.2 BTP epoch refresh test)
  - `internal/p2pwire`: **5/5 PASS**
  - `internal/p2p`: **4/4 PASS** (including new `TestRelayHopForwardSSRFBlockedByDefault`)
- `go test -v -race -count=1 ./test/p2p_binary_test.go` (`stage3/go_binary_race.out`, sha256 `be0478cf5e7ddf05deee200b3ac632de5294060d01f056e8fe90075d028d7fac`): **1/1 PASS** (`TestCompiledGeminisedDirectUDPAndTwoHopRelay`, 0.82s).
- `python3 -m unittest discover -s plugin/geminish/tests -v` (`stage3/py_geminish_unittest.out`, sha256 `bb8b0125172d8fc77159717c7053f675debe5d5e0ba2af2ee99f49f8357fdc4e`): **34/34 OK** (2.119s).
- `uv run --with pytest pytest plugin/tests -v` (`stage3/py_plugin_pytest.out`, sha256 `83646347d8ab22ffb2ab0bfdcb3f78108076d037353579fad03a79c1a053b6b2`): **116/116 passed** (2.20s).

### Stage 4 — Live Network Capture & Empirical Privacy Lab (**PASS**)
- Command: `python3 scripts/pcert_lab.py --repo /Users/vvx/projekt/go/geminus-p2p --out-dir /Users/vvx/.hermes/cache/scratch/pcert-evidence-c386cc2/stage4` -> EXIT `0`, `status="PASS"`.
- Captured PCAP: `stage4/stage4_live.pcap` (`321,451` bytes, sha256 `77ccc303b5df6e933da648f6e635e2bbd50cc7e14b2c0673b88e4ce8ce35c998`).
- Independent Certifier Forensic Verification (`stage4/independent_pcap_audit.out`, sha256 `63c846aa0f195589566784e4c006e91422ffbd9a7fb75165e24dd3a24e414489`):
  - **Total Frames**: `2,393` (`1,011` UDP + `1,382` TCP across `105` TCP streams).
  - **UDP Silent Drop & BTP Tag Uniqueness**: `1,000` random UDP probes -> `0` reply bytes (`0` packets from node port to probe port); `11/11` session UDP datagrams (`5` init->node, `6` node->init) carry **11/11 unique 16-byte BTP tags** (`dup_tags=0`), **11/11 unique 8-byte masked headers** (`dup_masked_hdrs=0`), and **100% bucket alignment** (`1048B = 24B outer header + 1024B bucket`).
  - **HTTP Probes & 2-Hop WebSocket Relay**: `206` HTTP frames (`103` requests, `103` responses: `100` x `404`, `3` x `101` WebSocket upgrades on `/v1/events`); `0` custom headers; `22` WebSocket frames (`4` control + `18` L2 frames, **100% bucket-aligned** ∈ `{1024, 4096}`).
  - **Tier 2 SOCKS5 & TCP Stream**: `2` non-HTTP TCP streams (client <-> SOCKS5 proxy and proxy <-> `geminised node --tcp-listen --tier 2`); verified RFC 1928 greeting (`05 01 00`), `CONNECT` with `ATYP=0x03` (`domain='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.onion'`, `port=443`), and **100% bucket-aligned L2 frames** (`[4096, 1024]` client->node, `[4096, 1024, 1024, 1024]` node->client, `0` leftover bytes).
  - **Wire Hygiene & Zero Egress**: `0` exact and `0` case-insensitive hits across 13 forbidden/secret strings; `0` DNS or port-53 packets; `0` non-loopback IPv4/IPv6 packets; encrypted LocalStore `store_files=1`, `store_plaintext_leak=false`, `store_bad_perms=false`.

---

## 4. Round 1 Finding Closure & Remaining Non-Blocking Advisories

### Round 1 Blocking Findings (F1–F5)
| ID | Round 1 Finding | Round 2 Status | Code & Evidence Citations |
|---|---|---|---|
| **F1** | Stage 4 `pcert_lab.py` silently dropped all TCP/HTTP/WS packets while reporting PASS | **CLOSED** | `scripts/pcert_lab.py:225-237,333-490`; `stage4_live.pcap` has `1,382` TCP, `206` HTTP, `22` WS frames; independent audit verified. |
| **F2** | UDP handshake reused 16B BTP tag and 8B header XOR mask across all 8 handshake chunks | **CLOSED** | `internal/p2pcrypto/btp.go:20-25,52-57,130-148`, `internal/p2p/udp_bearer.go:87-94,159-165`; `stage4_live.pcap` verified `11/11` unique tags & `11/11` unique masked headers. |
| **F3** | Relay `--allow-hop-forward` allowed unauthenticated SSRF to loopback/private/arbitrary targets | **CLOSED** | `internal/p2p/relay.go:144-233`, `internal/p2p/ws_framing.go:28,66-85`, `internal/p2p/cli.go:116-132`; `TestRelayHopForwardSSRFBlockedByDefault` PASS. |
| **F4** | `LocalStore` reused raw `localID.SignPriv.Seed()` directly as ChaCha20-Poly1305 key | **CLOSED** | `internal/p2p/cli.go:233-239` (HKDF-SHA256 `"p2p-local-store-v1"` + `defer p2pcrypto.Zeroize(storeKey)`). |
| **F5** | Tier 2 missing CLI hidden-service listener and Stage 4 live capture | **CLOSED (Lab Scope) / Tier 2 CONDITIONAL** | `internal/p2p/cli.go:206,245-275`, `scripts/pcert_lab.py:89-160,222-243,333-360`; live loopback SOCKS5 `ATYP=0x03` verified in `stage4_live.pcap`. |

### Round 1 Advisory Updates & New Non-Blocking Hardening Advisories (Round 2)
1. **F6.2 (Fixed for sessions; idle intro caveat)**: `internal/p2pcrypto/btp.go:186-194` now refreshes active session epochs (`refreshEpochsLocked()`). Pre-handshake static intro tags registered once via `RegisterStaticEpochTag` are not yet refreshed if a UDP responder sits idle >10 minutes before its first handshake.
2. **F6.3 (Fixed)**: `internal/p2pcrypto/shaping.go:175-184,248-255` now retains `firstErr` from background `flushTick()` and returns it from `Close()`.
3. **A1 (Tier 2 CLI Guardrail — Blocker for unconditional Tier 2 certification)**: `internal/p2p/cli.go:245-275` accepts `--tier 2` together with `--udp-listen` (direct UDP exposes peer IP, contradicting Tier 2 IP concealment) and accepts non-loopback `--tcp-listen` addresses on a single-accept loop. Enforcing `--tier 2` to reject `--udp-listen` and require loopback `--tcp-listen` (or multi-accept behind Tor `HiddenServicePort`) closes this CLI guardrail gap.
4. **A2 (Relay SSRF Defense-in-Depth — Non-Blocking Advisory)**: In `internal/p2p/relay.go:214-230`, `ValidateHopTarget` resolves hostnames via `net.LookupIP` prior to `dialWS` resolving again (DNS-rebinding TOCTOU window if `--allow-hop-forward` is run on a public relay without `--hop-allowlist`), and empty `AllowedHopHosts` permits public-IP `wss://` forwarding. Pinning IP validation inside a custom `net.Dialer.Control` / `DialContext` and rejecting `0.0.0.0/8`, `198.18.0.0/15`, and `240.0.0.0/4` (or requiring `--hop-allowlist` whenever `--allow-hop-forward` is enabled) hardens production relays.
5. **A3 (Remaining Round 1 Advisories)**: Simultaneous bidirectional PCS ratchet steps (`internal/p2pcrypto/ratchet.go`) can still desync if triggered concurrently rather than half-duplex; `internal/chat` and `plugin/geminish/bridge.py` remain unintegrated (P2P Privacy mode is invoked through `geminus p2p` / `geminised`).

---

## 5. Explicit Disclosure of Proof Basis, Formal Assumptions & Empirical Boundaries (I-SPEC v1 §2.1(4))

1. **ProVerif Symbolic Proofs (`01..03.pv`)**:
   - **Proved**: Under a Dolev-Yao network adversary with ideal cryptographic primitives (`aead_enc`, `hkdf`, `dh`, IND-CCA2 `mlkem`, `ed25519`), Model 01 proves payload secrecy, injective mutual session authentication, injective owner-prompt authenticity, and cross-peer non-redirectability despite full compromise of sibling Peer B (`s_dh_B, s_kem_B, s_sig_B`) and disclosure of a genuine Owner-signed prompt for Peer B (non-vacuity independently confirmed). Model 02 proves PFS for Epoch 0 and PCS for Epoch 2 after leaking `(rk1, s_dh_I, s_kem_I, s_dh_R, s_kem_R)`. Model 03 proves HNDL secrecy in Phase 1 after leaking all classical X25519 static and ephemeral private keys.
   - **Assumptions & Boundaries**: Models are hand-written symbolic abstractions (not mechanically extracted from Go AST); Model 01 omits the explicit `msg2` Ed25519 signature (Go adds signatures to both `msg1` and `msg2`, strictly stronger); Model 02 models passive-after-compromise PCS recovery; Model 03 assumes FIPS 203 ML-KEM-768 remains IND-CCA2 secure against quantum adversaries.
2. **Lean 4 Proofs (`P2PInvariants.lean`)**:
   - **Proved**: 11 theorems covering fail-closed `stepMode` (single- and multi-step), `ReplayWindow` monotonicity / duplicate rejection / below-window rejection, `bucketSize` coverage / alignment / tier-1 & tier-2 length indistinguishability, and `pairDomain` commutativity & isolation (`0 sorry`, standard core axioms only).
   - **Boundary**: Parity with Go (`policy.go`, `ratchet.go`, `shaping.go`, `identity.go`) is verified by code audit and Stage 3 tests rather than mechanical extraction; Go `ReplayTracker` prunes entries below `high - windowSize` while Lean models an unpruned list (semantically equivalent for all sequences).
3. **Empirical Stage 4 Lab Boundaries**:
   - **Tier 1 (`P-CERT-Core`)**: Executed on macOS loopback (`lo0`) with compiled `CGO_ENABLED=0` `geminised` binaries. Loopback 2-hop relay tests used `ws://127.0.0.1` (`--allow-loopback-hop --hop-allowlist`); production non-loopback relays enforce TLS 1.3 `wss://` (verified in Stage 3 `TestTwoHopBlindRelayA3InspectionAndUnlinkability`). Per P-CERT v1 §1.2, Tier 1 explicitly does **not** claim IP-level anonymity against **A6 (GPA)** or against a direct UDP peer.
   - **Tier 2 (`P-CERT-Anon` — CONDITIONAL)**: Stage 4 exercised compiled `geminised dial --tor-socks5 --onion` <-> compiled `geminised node --tcp-listen --tier 2` over a local loopback RFC 1928 SOCKS5 proxy (`127.0.0.1`), confirming `ATYP=0x03`, `0` DNS queries, and `100%` L2 bucket alignment. It did **not** traverse a live public Tor v3 circuit (`tor` daemon `HiddenServicePort` + public Tor consensus relays) and did not enable `--cover` ticks in the Stage 4 2-hop relay run. Full unconditional Tier 2 certification requires live Tor v3 circuit capture plus enforcing `--tier 2` CLI rejection of `--udp-listen`.

---

## 6. Key Evidence SHA-256 Hashes

Full verified manifest: `/Users/vvx/.hermes/cache/scratch/pcert-evidence-c386cc2/MANIFEST.sha256`

- `stage1/01_handshake_auth_and_nonredirect.pv.out`: `df20d9cb490e2b2c43e4e37097305bf260c8e2d74f58169cdd7baa882d760c9a`
- `stage1/01_reachability_check.out`: `18b2d97e809895411f23f6de122a8e1502e652c5b8a7c90a6bdb024e626d70ae`
- `stage1/02_pfs_pcs_ratchet.pv.out`: `9186990c0e20796a4fb83628e3e2f12960f7c473ec3c9426892da0b07d2b3f08`
- `stage1/03_hndl_quantum.pv.out`: `a514b10eb06badf9b2181af970cb4ed0fc3c9156c3123068a1babdf6eede8859`
- `stage1/lean_axioms.out`: `ba96ad70373e8092ebcf97b8e8fc117bbed11f2d3625273b76533f0442f44225`
- `stage1/birkin_prove.out`: `4d75d12cc3e6837c026c48b839716fad0017911cdd0ec236bd5602564e8be98a`
- `stage2/birkin_check.out`: `fb5bde79d304b297881d4c453aa46850579054734a992bb3732961548a25d317`
- `stage3/go_p2p_race.out`: `d48e13d2f8ccee5ef28a3a2a54a79a737b47c817798cfd0e3c2f40ba8e301c42`
- `stage3/go_binary_race.out`: `be0478cf5e7ddf05deee200b3ac632de5294060d01f056e8fe90075d028d7fac`
- `stage3/py_geminish_unittest.out`: `bb8b0125172d8fc77159717c7053f675debe5d5e0ba2af2ee99f49f8357fdc4e`
- `stage3/py_plugin_pytest.out`: `83646347d8ab22ffb2ab0bfdcb3f78108076d037353579fad03a79c1a053b6b2`
- `stage4/stage4_live.pcap`: `77ccc303b5df6e933da648f6e635e2bbd50cc7e14b2c0673b88e4ce8ce35c998`
- `stage4/stage4_audit.json`: `401374900976d5dbc59e4fa05273c77372921f316d10db903519da49c489154d`
- `stage4/independent_pcap_audit.out`: `63c846aa0f195589566784e4c006e91422ffbd9a7fb75165e24dd3a24e414489`
