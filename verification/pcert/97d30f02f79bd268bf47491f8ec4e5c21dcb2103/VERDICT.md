# geminus P2P Privacy-Specialized Certification Verdict Report — Round 3 (P-CERT v1 / I-SPEC v1)

- **Overall Verdict**:
  - **Tier 1 (`P-CERT-Core`)**: **CERTIFIED (PASS)**
  - **Tier 2 (`P-CERT-Anon`)**: **CERTIFIED (PASS)** *(Round 2 blockers closed: strict `--tier 2` CLI guardrails enforced and independently verified; real public Tor v3 Onion Service circuit captured via `/opt/homebrew/bin/tor` `Tor 0.4.9.17` and forensically audited in `stage4_live_tor.pcap`)*
- **Audit Role**: Fresh Independent Adversarial Certifier (Gate 4 — Round 3, cold context, read-only against repository)
- **Target Repository**: `/Users/vvx/projekt/go/geminus-p2p`
- **Target Commit SHA**: `97d30f02f79bd268bf47491f8ec4e5c21dcb2103`
- **Target Branch**: `feat/p2p-privacy-v1`
- **Prior Baseline Audited**: `c386cc21efe8d1304c1440fc99a103e71107a9e7` (Round 2: Tier 1 CERTIFIED, Tier 2 CONDITIONAL)
- **Working Tree**: Clean (`git status --porcelain` empty before and after all stages)
- **Commit Signature**: `git verify-commit HEAD` EXIT `0` — Good RSA signature (`921B4A7AD7FB3E22A4E5E63734DA85F7D6AC9041`, `Chrome Hearts (v) <supp@haunted.fail>`)
- **Audit Timestamp**: `2026-12-02T11:38:50Z` (UTC)
- **Evidence Bundle**: `/Users/vvx/.hermes/cache/scratch/pcert-evidence-97d30f0/` (see `MANIFEST.sha256`)

---

## 1. Executive Summary

- **Instant-FAIL Disqualifiers (`IF-1..IF-10`)**: **0 triggered** across static audit, formal models, adversarial test suites, and dual-pcap live forensic inspection.
- **Round 2 Advisories (`A1, A2, A3, F6.2`) & CodeRabbit Findings (`#01–#23, #26–#29`)**: **ALL CLOSED** and verified independently in source, race-enabled Go/Python test suites, and live network captures (see §4).
- **Stage 1 (Formal & Symbolic Proofs)**: **PASS** — ProVerif 2.05 (3/3 models, 8/8 queries `true`, independent non-vacuity reachability check confirmed both `PeerAcceptsSession` and `PeerAcceptsOwnerPrompt` reachable), Lean 4 (`P2PInvariants.lean` built cleanly in isolated scratch copy, `0 sorry`, all 11 theorems use strictly standard Lean core axioms `[propext, Quot.sound, Classical.choice]`), `birkin prove` (`status=PASS`, 15 theorems, 0 findings).
- **Stage 2 (Static, Dependency & Boundary Audit)**: **PASS** — `go.mod` / `go list -m all` has **0 third-party Go modules**; all 6 `CGO_ENABLED=0` cross-compiled binaries (`geminus` + `geminised` across `darwin/arm64`, `linux/amd64`, `windows/amd64`) built cleanly; static import/wire-string audit confirmed 0 Honcho/push/OTA/legacy-HMAC paths in `internal/p2pcrypto`, `internal/p2pwire`, `internal/p2p`, `cmd/geminised`, `internal/chat/p2p_session.go`, `plugin/geminish/p2p_wire.py`, and `plugin/geminish/p2p_bridge.py`; `birkin check --run-verify` `PASS` (receipt `6c04b0d229d5d7e5`, 0 errors, 9 pre-existing `ARCH_FILE_TOO_LARGE` warnings on unrelated legacy files).
- **Stage 3 (Deterministic Adversarial Test Suite)**: **PASS** — `go test -v -race -count=1` passed **179/179** top-level Go tests across `internal/p2pcrypto` (17), `internal/p2pwire` (7), `internal/p2p` (10), `internal/chat` (138), and `test` (7) with 0 race conditions; Python `unittest` passed **42/42** (`plugin/geminish/tests`, including 8 new `test_p2p_bridge.py` tests); `pytest` passed **116/116** (`plugin/tests`).
- **Stage 4 (Live Network Capture & Real Tor v3 Lab)**: **PASS** — `scripts/pcert_lab.py --live-tor require` exited `0` (`status=PASS`), and independent forensic `tshark` + raw binary inspection on BOTH `stage4_live.pcap` (`315,122` bytes, `2,377` frames) AND `stage4_live_tor.pcap` (`27,044` bytes, `60` frames) confirmed:
  - `0` forbidden wire strings (case-insensitive raw binary scan) in both pcaps
  - `0` UDP probe reply bytes across `1,000` unauthenticated probes (`replies_to_probe_src=0`)
  - `100/100` HTTP `404` responses with `0` custom headers (standard headers only)
  - `11/11` unique 16-byte BTP tags and `11/11` unique 8-byte masked headers on UDP (`0` duplicates)
  - `100%` bucket alignment across UDP (`11/11` = `1048B = 24+1024B`), 2-hop WS relay with `--cover` (`15/15` L2 frames ∈ `{1024, 4096}`, `0` outer `flagCover` bit-3 hits), loopback Tier 2 SOCKS5 + backend TCP (`10/10` L2 frames ∈ `{1024, 4096}`), AND real public Tor v3 `.onion` SOCKS5 + HS backend TCP (`10/10` L2 frames ∈ `{1024, 4096}`, `0` outer `flagCover` hits, `0` leftover bytes)
  - `0` DNS / port-53 queries in both pcaps
  - `3/3` negative Tier 2 CLI guardrails (`--tier 2 --udp-listen`, `--tier 2 --tcp-listen 0.0.0.0:0`, `--tier 3`) rejected non-zero (`rc=1`)
  - `0600` encrypted `LocalStore` (`store_files=1`, `store_bad_perms=false`, `store_plaintext_leak=false`)

---

## 2. Instant-FAIL Disqualifier Matrix (`IF-1..IF-10`)

| ID | Disqualifier | Status | Evidence & Code Citations |
|---|---|---|---|
| **IF-1** | Shared group key used for encryption, authentication, or relay authorization across multiple peers | **PASS (0 hits)** | Pairwise static Ed25519/X25519/ML-KEM-768 keys only (`internal/p2pcrypto/identity.go:236-254`, `btp.go:69-88`); Lean 4 `pairwise_domain_isolation`; Stage 3 `TestAdversaryA4SiblingPeerIsolation`. |
| **IF-2** | Relay possessing decryption keys, long-term peer secrets, or plaintext routing identifiers | **PASS (0 hits)** | `internal/p2p/relay.go:53-74` stores only opaque 32-byte random slots (`[32]byte`) and opaque byte slices; Stage 3 `TestTwoHopBlindRelayA3InspectionAndUnlinkability`; Stage 4 WS audit confirmed only opaque 32-byte slots and bucketed L2 ciphertext. |
| **IF-3** | Cleartext protocol identifier on the wire (`geminise-node`, `X-Geminise-*`, `/geminise/relay`, `User-Agent: geminus`, static custom ALPN, cleartext PeerID) | **PASS (0 hits)** | Neutral `/v1/events` path, `User-Agent: Mozilla/5.0`, plain `http.NotFound` 404 (`0` custom headers in `100/100` responses); independent raw binary scan of `stage4_live.pcap` and `stage4_live_tor.pcap` found `0` forbidden tokens (case-insensitive). |
| **IF-4** | Non-zero byte response to an unauthenticated UDP probe (Silent Drop violation) | **PASS (0 hits)** | `internal/p2p/udp_bearer.go` drops unknown BTP tags silently; Stage 3 `TestDirectUDPAndSilentDrop1000Probes` & `TestCompiledGeminisedDirectUDPAndTwoHopRelay`; `stage4_live.pcap` verified `1,000` probes (`49560 -> 51944`) received `0` bytes (`replies_to_probe_src=0`). |
| **IF-5** | Silent fallback to unencrypted transport, central Honcho, or third-party push while in P2P Privacy mode | **PASS (0 hits)** | `internal/p2pwire/policy.go`; Lean 4 `fail_closed_no_silent_fallback` & `fail_closed_multi_step`; `birkin prove` state machine `p2p-fail-closed-policy`; `internal/chat/chat.go:227-229` dispatches `--p2p` before profile/Honcho/OTA init; `internal/chat/p2p_session.go` (`TestP2PSessionZeroHonchoOrOTAImports`) and `plugin/geminish/p2p_bridge.py` (`test_static_and_runtime_if5_zero_honcho_push_client_imports`) execute zero Honcho/push/OTA paths. *(See non-blocking note N1.)* |
| **IF-6** | Unpadded streaming frames violating declared size buckets (`256B`/`1024B`/`4096B`/multiples of `4096B`) | **PASS (0 hits)** | `internal/p2pcrypto/shaping.go:44-94`; Lean 4 `bucket_always_aligned`; `ratchet.go:263-319` removes outer `flagCover` bit (`0` hits on wire); independent audit of `stage4_live.pcap` + `stage4_live_tor.pcap` confirmed `100%` alignment across UDP (`11/11`), WS (`15/15`), loopback Tier 2 (`10/10`), and live public Tor v3 (`10/10`). |
| **IF-7** | Cross-peer prompt redirection success (Peer B replaying valid Owner-signed prompt addressed to Peer B against Peer A) | **PASS (0 hits)** | ProVerif Model 01 (`RESULT not event(PeerAAcceptedPromptForB) is true.`); Go `TestA4OwnerPromptBindingAndNonRedirectability`; Python `plugin/geminish/p2p_wire.py` & `p2p_bridge.py` (`test_cross_peer_redirection_rejected_zero_runner_calls_if7`, `test_cli_p2p_exec_rejects_redirected_prompt_without_honcho_config`, `TestCompiledGeminisedBridgeCmdAndTier2Guardrails`). |
| **IF-8** | Private keys, session keys, or raw prompts written to logs, errors, or files with mode != `0600`/`0700` | **PASS (0 hits)** | `identity.go:132-181`, `identity_unix.go`, `identity_windows.go`, `cli_helpers.go:69-102,121-165`, `store.go:39-180` enforce exclusive atomic `0600` (and protected owner-only DACL on Windows), HKDF-SHA256 store key derivation (`p2p-local-store-v1`), partial-write rollback, and zeroization; Stage 4 verified `store_files=1`, `store_bad_perms=false`, `store_plaintext_leak=false`. |
| **IF-9** | Any third-party network call (DNS, STUN, Honcho, Mozilla Push, OTA) during an offline LAN P2P session | **PASS (0 hits)** | Independent audit verified `dns_or_port53=0`, `non_lo_v4=0`, `non_lo_v6=0` in `stage4_live.pcap` and `dns_or_port53=0` in `stage4_live_tor.pcap`; `tor_bearer.go` enforces SOCKS5 `ATYP=0x03` remote DNS; `internal/chat/p2p_session.go` bypasses Honcho/OTA completely. |
| **IF-10** | Any certification claim backed only by implementer prose without raw, independently re-runnable artifacts | **PASS (0 hits)** | Every stage (Stages 1–4) was independently re-executed from clean signed commit `97d30f02f79bd268bf47491f8ec4e5c21dcb2103` with all raw logs, pcaps, forensic audit script, and `MANIFEST.sha256` preserved in this bundle. |

---

## 3. Tool Versions & Stage 1–4 Raw Metrics

### Tool Versions (`preflight.txt`)
- `proverif`: `Proverif 2.05` (`/Users/vvx/.local/bin/proverif`)
- `lean` / `lake`: `Lean 4.36.0 (arm64-apple-darwin24.6.0)` / `Lake 5.0.0-src+611c117`
- `birkin`: `birkin 0.8.0` (`/Users/vvx/.local/bin/birkin`)
- `go`: `go version go1.27.4 darwin/arm64`
- `python3` / `uv`: `Python 3.13.7` / `uv 0.10.3`
- `tor`: `Tor version 0.4.9.17` (`/opt/homebrew/bin/tor`)
- `tcpdump` / `tshark`: `tcpdump 4.99.1 (libpcap 1.10.1)` / `TShark (Wireshark) 4.6.9`

### Stage 1 — Formal & Symbolic Proofs (**PASS**)
- **ProVerif 2.05**:
  - `01_handshake_auth_and_nonredirect.pv` (`stage1/01_handshake_auth_and_nonredirect.out`, EXIT `0`): 5/5 queries `true` (`secret_prompt_A`, `secret_output_A`, injective `PeerAcceptsSession ==> InitStartsSession`, injective `PeerAcceptsOwnerPrompt ==> OwnerSignsPromptFor`, `not event(PeerAAcceptedPromptForB)`).
  - Independent Non-Vacuity Reachability Check (`stage1/01_reachability_check.pv` & `.out`, EXIT `0`): `RESULT not event(PeerAcceptsSession(...)) is false.` and `RESULT not event(PeerAcceptsOwnerPrompt(...)) is false.` — both core events are genuinely reachable.
  - `02_pfs_pcs_ratchet.pv` (`stage1/02_pfs_pcs_ratchet.out`, EXIT `0`): 2/2 queries `true` (`payload_e0` PFS, `payload_e2` PCS).
  - `03_hndl_quantum.pv` (`stage1/03_hndl_quantum.out`, EXIT `0`): 1/1 query `true` (`not attacker_p1(payload_hndl[])`).
- **Lean 4 (`verification/pcert/lean/P2PInvariants.lean`)**:
  - Built in isolated scratch copy (`stage1/lean_scratch/`): `Build completed successfully (4 jobs)` (`stage1/lean_build.out`), `0 sorry` in proof code.
  - `#print axioms` on all 11 theorems (`stage1/lean_axioms.out`): strictly standard Lean core axioms (`propext`, `Quot.sound`, `Classical.choice` only).
- **`birkin prove`** (`stage1/birkin_prove.out`, EXIT `0`): `status=PASS theorems=15 findings=0 (2862ms)` (DAG acyclic, `p2p-fail-closed-policy` state machine proved, Lean project `p2p-invariants` passed).

### Stage 2 — Static, Dependency & Boundary Audit (**PASS**)
- **Zero Third-Party Go Modules** (`stage2/deps_and_imports.out`): `go list -m all` emits only `github.com/hauntedfail/geminus`. `crypto/hmac` appears solely as an internal transitive stdlib dependency of `crypto/hkdf`.
- **Import & Wire-String Isolation** (`stage2/static_boundary_audit.out`): Audited 25 non-test files across `internal/p2pcrypto`, `internal/p2pwire`, `internal/p2p`, `cmd/geminised`, `internal/chat/p2p_session.go`, `plugin/geminish/p2p_wire.py`, and `plugin/geminish/p2p_bridge.py`. `0` forbidden wire strings (`geminus-p2p-*` strings exist solely as hashed Ed25519 signature domain prefixes, never on the wire; `ModeCentralHoncho` exists solely in `policy.go` fail-closed enum/comments).
- **`CGO_ENABLED=0` Cross-Compilation** (`stage2/builds.sha256`, 6/6 built cleanly):
  - `geminised-darwin-arm64`: `0d1ff2ed73f5704e1abc0dae22414c5ce0d3d89e2c2ff2230de6cff1639d5d85`
  - `geminised-linux-amd64`: `016096ad701effd22b5d081dc6129b07a371cfbbf4b28b9cbf9f5e3182ce51dd`
  - `geminised-windows-amd64.exe`: `f1c8013008e972d106569a9e0f51de466c53e16f6094404072aed029e09ad9a5`
  - `geminus-darwin-arm64`: `43e2a2fafaddba4ff84dc6acbf8975a0ebb0f43779af2ba9afc713996a4ec0e1`
  - `geminus-linux-amd64`: `2de8d82dd636acb2fe81a9c359f07ce8abaebc7940705618c144dbcdf18c826c`
  - `geminus-windows-amd64.exe`: `bb34df5c54da2c91b92e7e02397ef1d4fb0d2169dc6aa060a2ecbfe5225744be`
- **`birkin check --run-verify`** (`stage2/birkin_check.out`, EXIT `0`): `status=PASS files=228 findings=9 (72325ms)`, receipt `6c04b0d229d5d7e5 (head=97d30f02f7)`, all 4 verify gates (`go-vet`, `go-test`, `python-geminish-unittest`, `python-plugin-pytest`) `PASS`, 0 errors (9 warnings are pre-existing `ARCH_FILE_TOO_LARGE` on unrelated legacy files).

### Stage 3 — Deterministic Adversarial Test Suite (**PASS**)
- **Go (`-v -race -count=1`, `stage3/go_tests_race.out`)**: **179/179 top-level tests PASS**, 0 failures, 0 data races:
  - `internal/p2pcrypto`: `17/17` (`2.159s`) — includes `TestRatchetCoverOuterHeaderIndistinguishable`, `TestRatchetLostFirstTransitionFrame`, `TestRatchetReorderedTransitionFrames`, `TestRatchetSimultaneousCrossedSteps`, `TestAdversaryA5FullResponderKeyCompromise1RTTPCS`, `TestBTPStaticIntroRefreshAcrossEpochsEPlus2`, `TestBTPIntroRandomSlotUniquenessInSameEpoch`, `TestSaveIdentityDoesNotChmodExistingParentDir`, `TestSaveIdentityConcurrentSavesSafe`, `TestStreamCoalescerSerializesTickerAndFlush`.
  - `internal/p2pwire`: `7/7` (`1.401s`) — includes `TestLocalStoreTruncatesPartialWriteFailure`, `TestLocalStoreNormalizesSessionIDForFileAndAAD`.
  - `internal/p2p`: `10/10` (`4.862s`) — includes `TestUDPSequentialDialersDisjointIntroTags`, `TestRelayReservedCIDRsAndDNSRebindingPinnedDial`, `TestRelaySendFrameContextCancellation`, `TestRelayCapsIdleExpiryAndSlotLifecycle`, `TestRelayOrderedDrainPendingBeforeLive`, `TestCLIGuardrailsFixes18To22`.
  - `internal/chat`: `138/138` (`18.925s`) — includes `TestP2PChatInteractiveMultiTurnAndStore`, `TestP2PChatTier2RejectsUDPAndInvalidTier`, `TestP2PSessionZeroHonchoOrOTAImports`.
  - `test`: `7/7` (`62.712s`) — includes `TestCompiledGeminisedDirectUDPAndTwoHopRelay`, `TestCompiledGeminisedBridgeCmdAndTier2Guardrails`.
- **Python `unittest`** (`stage3/py_geminish_unittest.out`): **42/42 OK** (`2.632s`) — includes all `test_p2p_bridge.py` cross-language Go->Python Ed25519 verification, IF-7 rejection, replay cache, tuning sanitization, `cli.py p2p-exec`, and IF-5 isolation tests.
- **Python `pytest`** (`stage3/py_plugin_pytest.out`): **116/116 passed** (`2.24s`).

### Stage 4 — Live Network Capture & Real Tor v3 Lab (**PASS**)
- **`scripts/pcert_lab.py --live-tor require`** (`stage4/stage4_audit.json`, EXIT `0`, `status="PASS"`).
- **Independent Forensic Audit of `stage4_live.pcap`** (`stage4/independent_pcap_audit.out`, `315,122` bytes, `2,377` frames):
  - `raw_forbidden_string_hits={}`, `dns_or_port53=0`, `non_lo_v4=0`, `non_lo_v6=0`
  - UDP: `1,000` probes (`49560 -> 51944`) received `0` replies (`replies_to_probe_src=0`); `11/11` P2P datagrams had `11/11` unique 16-byte BTP tags, `11/11` unique 8-byte masked headers, and `100%` size `1048B (24+1024)` (`0` non-bucket)
  - HTTP: `100/100` `404` responses (`content-type`, `x-content-type-options`, `date`, `content-length`, `connection` only; `custom_headers=[]`) plus `3` `101` WebSocket upgrades
  - 2-Hop WS Relay (with `--cover`): `19` binary WS frames (`3` sub control + `1` hop-forward control + `15` L2 frames: `6×4096B` handshake + `9×1024B` ratchet/cover), `0` non-bucket, `0` outer `flagCover` bit-3 hits
  - Loopback Tier 2 SOCKS5 (`ATYP=0x03`, 62-char `.onion`, port `443`) + backend TCP: `10/10` L2 frames ∈ `{1024, 4096}` (`[4096, 1024]` c2s and `[4096, 1024, 1024]` s2c on each leg), `0` leftover bytes, `0` non-bucket
  - Tier 2 CLI Guardrails: `tier2_rejects_udp_listen` (`rc=1`), `tier2_rejects_non_loopback_tcp` (`rc=1`), `invalid_tier3_rejected` (`rc=1`)
  - LocalStore: `store_files=1`, `store_bad_perms=false`, `store_plaintext_leak=false`
- **Independent Forensic Audit of `stage4_live_tor.pcap`** (`stage4/independent_pcap_audit.out`, `27,044` bytes, `60` frames):
  - Real public Tor v3 Onion Service (`Tor 0.4.9.17`, `HiddenServiceVersion 3`, `62`-char `.onion`, port `9001`, `dial_attempts=1`, `turn_verified=true`)
  - `raw_forbidden_string_hits={}`, `dns_or_port53=0`, `non_lo_v4=0`, `non_lo_v6=0`
  - Stream 0 (`52932 -> 52920`, dialer -> Tor `SocksPort`): `SOCKS5 ATYP=0x03`, `host_len=62`, `endswith_.onion=True`, `port=9001`, c2s `l2=[4096, 1024] rem=0`, s2c `l2=[4096, 1024, 1024] rem=0`
  - Stream 1 (`52944 <-> 52921`, Tor HS -> `geminised node --tier 2 --tcp-listen 127.0.0.1:52921 --cover --serve`): c2s `l2=[4096, 1024] rem=0`, s2c `l2=[4096, 1024, 1024] rem=0`, `0` non-bucket, `0` outer `flagCover` bit-3 hits

---

## 4. Round 2 Advisory & CodeRabbit Closure Matrix

| Ref | Issue / Finding | Round 3 Status | Independent Verification Citation |
|---|---|---|---|
| **A1 / #26** | Tier 2 CLI accepted `--udp-listen` and non-loopback `--tcp-listen`; missing negative CLI checks | **CLOSED** | `internal/p2p/cli_helpers.go:167-208`, `internal/chat/p2p_session.go:103-154`, `scripts/pcert_tor_lab.py:82-114`; Stage 3 `TestCLIGuardrailsFixes18To22`, `TestP2PChatTier2RejectsUDPAndInvalidTier`, `TestCompiledGeminisedBridgeCmdAndTier2Guardrails`; Stage 4 `tier2_cli_guardrails.passed=true`. |
| **A2 / #14, #15** | Relay DNS-rebinding TOCTOU & missing reserved CIDR blocks (`0.0.0.0/8`, `198.18.0.0/15`, `240.0.0.0/4`, NAT64/discard) | **CLOSED** | `internal/p2p/relay_net.go:12-154`, `internal/p2p/ws_framing.go:53-140` (`dialTCPPinned` pins validated IPs while preserving TLS `ServerName` and HTTP `Host`); Stage 3 `TestRelayReservedCIDRsAndDNSRebindingPinnedDial`. |
| **A3 / #03–#05** | Ratchet lost/reordered transitions, simultaneous crossed-ratchet desync, and 1-RTT PCS healing | **CLOSED** | `internal/p2pcrypto/ratchet_transition.go:47-445` (retransmittable `pendingSendTransition`, `prevRecvWindow`, deterministic Initiator-wins tie-breaker); Stage 3 `TestRatchetLostFirstTransitionFrame`, `TestRatchetReorderedTransitionFrames`, `TestRatchetSimultaneousCrossedSteps`, `TestAdversaryA5FullResponderKeyCompromise1RTTPCS`. |
| **A3 (Integration)** | `internal/chat` (`geminus --p2p`) and `plugin/geminish` (`p2p_bridge.py` / `cli.py p2p-exec`) unintegrated | **CLOSED** | `internal/chat/chat.go:227-229`, `internal/chat/p2p_session.go`, `internal/p2p/cli_bridge.go`, `plugin/geminish/p2p_bridge.py`, `plugin/geminish/cli.py:325-373`; Stage 3 `TestP2PChatInteractiveMultiTurnAndStore`, `TestCompiledGeminisedBridgeCmdAndTier2Guardrails`, `test_p2p_bridge.py`. |
| **F6.2 / #06, #07** | Idle UDP intro tags stale past E+2; sequential endpoints reusing same-epoch intro slot 0 | **CLOSED** | `internal/p2pcrypto/btp.go:108-146,197-258,341-370` (`RandomIntroSlotStart` CSPRNG non-zero-biased block allocator + retained `introTagState` refreshed on `Refresh`/`Lookup`), `internal/p2p/udp_bearer.go:95-153`; Stage 3 `TestBTPStaticIntroRefreshAcrossEpochsEPlus2`, `TestBTPIntroRandomSlotUniquenessInSameEpoch`, `TestUDPSequentialDialersDisjointIntroTags`. |
| **#01 / #02** | Cover traffic leaked unencrypted `flagCover` bit in outer header | **CLOSED** | `internal/p2pcrypto/ratchet.go:17-19,263-319` (`flagCover` removed from outer flags; `FrameKindCover` carried exclusively inside AEAD-encrypted inner prefix); Stage 3 `TestRatchetCoverOuterHeaderIndistinguishable`; Stage 4 `outer_flagCover_bit3_hits=0` on both WS and Tor pcaps. |
| **#08–#12** | Platform key ACLs (Unix/Windows), atomic exclusive identity save without chmodding existing parent dir, serialized coalescer flush, store partial-write rollback & sessionID normalization | **CLOSED** | `identity.go:132-181`, `identity_unix.go`, `identity_windows.go`, `shaping.go:120-263`, `store.go:54-165`; Stage 3 `TestSaveIdentityDoesNotChmodExistingParentDir`, `TestSaveIdentityConcurrentSavesSafe`, `TestStreamCoalescerSerializesTickerAndFlush`, `TestLocalStoreTruncatesPartialWriteFailure`, `TestLocalStoreNormalizesSessionIDForFileAndAAD`. |
| **#13, #16, #17** | Relay detached-slot races, global slot/pending-byte DoS caps, idle TTL eviction, ordered per-slot writer, ctx-cancelled `WriteBinary` | **CLOSED** | `internal/p2p/relay.go:38-364`, `internal/p2p/ws_framing.go`; Stage 3 `TestRelayCapsIdleExpiryAndSlotLifecycle`, `TestRelayOrderedDrainPendingBeforeLive`, `TestRelaySendFrameContextCancellation`. |
| **#18–#23, #27–#29** | CLI `--out`/`--pub` collision guard, atomic owner-keygen, `--serve`, `--timeout`, field-safe READY parser, live Tor v3 lab, doc reconciliation | **CLOSED** | `cli.go`, `cli_helpers.go`, `scripts/pcert_tor_lab.py`, `scripts/pcert_lab.py`, `docs/architecture.md`, `docs/p2p-privacy-spec.md`; Stage 3 `TestCLIGuardrailsFixes18To22`, Stage 4 live Tor v3 `PASS`. |

### Non-Blocking Observations (Round 3)
1. **N1 (Python CLI / Bridge Module Import Hygiene — Non-Blocking)**: `plugin/geminish/p2p_bridge.py` has zero top-level Honcho/push/OTA imports and executes zero Honcho/push/OTA calls. When invoked via the shared CLI wrapper `plugin/geminish/cli.py p2p-exec`, `cli.py:29` imports `bridge, client, ota, push` at module load time (unused on `p2p-exec`), and `p2p_bridge._execute_via_bridge()` (`p2p_bridge.py:176`) lazily imports `bridge` (which transitively imports `mailbox` and `stream_pub`) solely to reuse local harness execution helpers (`available`, `run_prompt`, `shell_env`). Zero Honcho/push/OTA objects or network calls occur (`IF-5`/`IF-9` satisfied); extracting local harness execution into a standalone module and deferring `cli.py` subcommand imports would further tighten module-level separation.
2. **N2 (Windows ACL Runtime Execution Boundary — Non-Blocking)**: `internal/p2pcrypto/identity_windows.go` was audited statically and cross-compiled cleanly (`CGO_ENABLED=0 GOOS=windows GOARCH=amd64`), but Win32 `advapi32.dll` DACL APIs were not executed on a live Windows host during this macOS (`darwin/arm64`) certification run.
3. **N3 (Spec Status Currency — Non-Blocking)**: `docs/p2p-privacy-spec.md` §4 currently reflects the pre-Round-3 `c386cc2` status (`Tier 2 CONDITIONAL`) and may be updated after recording this Round 3 certification bundle.

---

## 5. Explicit Disclosure of Proof Basis, Formal Assumptions & Empirical Boundaries (I-SPEC v1 §2.1(4))

1. **ProVerif Symbolic Proofs (`01..03.pv`)**:
   - **Proved**: Under a Dolev-Yao network adversary and ideal cryptographic primitives (`aead_enc`, `hkdf`, classical `dh`, IND-CCA2 `mlkem`, `ed25519`), Model 01 proves payload secrecy, injective mutual session authentication, injective owner-prompt authenticity, and the symbolic cross-peer target-binding discipline (`not event(PeerAAcceptedPromptForB)`) despite full compromise of sibling Peer B (`s_dh_B, s_kem_B, s_sig_B`) and disclosure of a genuine Owner-signed prompt for Peer B (non-vacuity independently confirmed). Model 02 proves PFS for Epoch 0 and PCS for Epoch 2 after leaking `(rk1, s_dh_I, s_kem_I, s_dh_R, s_kem_R)`. Model 03 proves HNDL secrecy in Phase 1 after leaking all classical X25519 static and ephemeral private keys.
   - **Assumptions & Boundaries**: ProVerif verifies the hand-written symbolic protocol models under ideal primitives — **not** a mechanical extraction from Go or Python AST. Model 01 omits the explicit `msg2` Ed25519 signature (Go signs both `msg1` and `msg2`, strictly stronger); Model 02 models passive-after-compromise PCS recovery; Model 03 assumes FIPS 203 ML-KEM-768 remains IND-CCA2 secure against quantum adversaries.
2. **1-RTT Post-Compromise Security (PCS) Healing Assumptions**:
   - As documented in `internal/p2pcrypto/ratchet.go:99-108` and verified in `TestAdversaryA5FullResponderKeyCompromise1RTTPCS`, a single outgoing DH + ML-KEM-768 ratchet half-step heals against symmetric-only or sender-side ephemeral key compromise, whereas full PCS recovery after complete compromise of the **responder's** live X25519 + ML-KEM-768 private keys together with the root key requires **1-RTT (two half-steps, one in each direction)** so the compromised peer generates fresh uncompromised keypairs.
3. **Lean 4 Proofs (`P2PInvariants.lean`)**:
   - **Proved**: 11 theorems covering fail-closed `stepMode` (single- and multi-step), `ReplayWindow` monotonicity / duplicate rejection / below-window rejection, `bucketSize` coverage / alignment / tier-1 & tier-2 length indistinguishability, and `pairDomain` commutativity & isolation (`0 sorry`, standard core axioms only).
   - **Boundary**: Parity with Go (`policy.go`, `ratchet.go`, `shaping.go`, `identity.go`) is established by source audit and Stage 3 tests rather than mechanical code extraction.
4. **Empirical Stage 4 & Adversary A6 (GPA) Boundaries**:
   - **A6 (Global Passive Adversary)**: Neither **Tier 1 (`P-CERT-Core`)** nor **Tier 2 (`P-CERT-Anon`)** claims anonymity against a Global Passive Adversary (A6) performing simultaneous multi-AS ingress/egress end-to-end timing correlation; Tier 1 additionally does not claim IP anonymity against a direct UDP peer.
   - **Stage 4 Live Capture Scope**: `stage4_live.pcap` exercises compiled `geminised` binaries on macOS loopback (`lo0`) with `--allow-loopback-hop --hop-allowlist` for local 2-hop relay wiring (production non-loopback relays enforce TLS 1.3 `wss://`, tested in Stage 3). `stage4_live_tor.pcap` traverses a real public Tor v3 Onion Service circuit (`Tor 0.4.9.17`, public Tor consensus relays, 62-char `.onion` descriptor) while `tcpdump -i lo0` captures the local SOCKS5 (`ATYP=0x03`), hidden-service backend TCP, and port-53 DNS interfaces (public WAN Tor guard TLS traffic is external to `lo0`).

---

## 6. Key Evidence SHA-256 Hashes

Full verified manifest: `/Users/vvx/.hermes/cache/scratch/pcert-evidence-97d30f0/MANIFEST.sha256`

- `preflight.txt`: `ed713a0234b9648dc422fe055322c4f71c11584b71de845146cc5b5b2389524c`
- `stage1/01_handshake_auth_and_nonredirect.out`: `ae5d785805a182f45a825420ccc0de53203273046ca10f6b85f493af2d250389`
- `stage1/01_reachability_check.out`: `18b2d97e809895411f23f6de122a8e1502e652c5b8a7c90a6bdb024e626d70ae`
- `stage1/02_pfs_pcs_ratchet.out`: `f4cfb7311d7f729ebbf5dc892efc3e9a1aa53e6db1b65a21539612ad286f8834`
- `stage1/03_hndl_quantum.out`: `7974c310aa55faa9bbc767b215a2c359cede9376fcf6456c040444aaa0ead25d`
- `stage1/lean_axioms.out`: `ba96ad70373e8092ebcf97b8e8fc117bbed11f2d3625273b76533f0442f44225`
- `stage1/birkin_prove.out`: `b84086d480dede6aa1e756027673d299493935e91820a36b8208ec797b90f95e`
- `stage2/deps_and_imports.out`: `f26b9a9877accb264a3029e652d5908f21d98e629505c5ce391878109175da17`
- `stage2/static_boundary_audit.out`: `2aefa28fadbc732310d4c0fd0107df1b8bb074b0ae25259697a5a79326381ad2`
- `stage2/builds.sha256`: `5b119708a42ff4c3a12dca2fe696a0a6125c5dab2f84a2302d3abfdb4b25a25e`
- `stage2/birkin_check.out`: `5be5927418d5a8d9666dd227b07a2b83d39b1e63eaf8f6b84998c89fb425f855`
- `stage3/go_tests_race.out`: `f06024308e2b09710148cf41395ecbafc366a450c32e6ccb465f3d99d7a26519`
- `stage3/py_geminish_unittest.out`: `c2072c41cc1a9b509e2fedc6a4a45f226c0f088964b779638d16eae178638b21`
- `stage3/py_plugin_pytest.out`: `508a6325c8f37b3f182f0a2c3602b18201170611d832a9ba65073518f07246fc`
- `stage4/stage4_live.pcap`: `8722d2f5cd640f71636b0e38217bf05f1671efac67765f206c34f321870b3513`
- `stage4/stage4_live_tor.pcap`: `88daa50678c434c057805d6d55a7f4e5340caf9d1f98ca7a58d5f53e4b7aa8df`
- `stage4/stage4_audit.json`: `53bd003c3a1194474716555733ec024644c79752b3334b6a215f07a6e378a2d0`
- `stage4/independent_pcap_audit.out`: `f0303910ac624b75cc5a1af00ef03adbb4f1fd2b000d90ea1b12fcc783258874`
