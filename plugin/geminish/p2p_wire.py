"""Layer 3 transport-neutral P2P envelope verification for geminish.

Matches Go `internal/p2pwire/wire.go` byte-for-byte with zero external
dependencies. Enforces canonical Ed25519 owner-authority signatures bound
strictly to `target_peer_pubkey` so compromised sibling peers cannot redirect
owner prompts (P-CERT v1 G4 / IF-7).
"""
from __future__ import annotations

import hashlib
from typing import Any, Sequence

from .ed25519_verify import verify_ed25519

OWNER_PROMPT_DOMAIN = b"geminus-p2p-owner-prompt-v1:"
OWNER_ANSWER_DOMAIN = b"geminus-p2p-owner-answer-v1:"
PEER_RECORD_DOMAIN = b"geminus-p2p-peer-record-v1:"


def _digest_hex(value: str) -> str:
    return hashlib.sha256(value.encode("utf-8")).hexdigest()


def prompt_signing_input(envelope: dict[str, Any]) -> bytes:
    """Build the canonical SHA-256 signing digest matching Go `promptSigningInput`."""
    tuning = envelope.get("tuning") or {}
    if not isinstance(tuning, dict):
        tuning = {}
    parts = [
        str(int(envelope.get("v", 0))),
        str(envelope.get("target_peer_pubkey", "")).strip().lower(),
        _digest_hex(str(envelope.get("session_id", ""))),
        _digest_hex(str(envelope.get("turn_nonce", ""))),
        _digest_hex(str(envelope.get("runtime", ""))),
        _digest_hex(str(envelope.get("cwd", ""))),
        _digest_hex(str(tuning.get("model", ""))),
        _digest_hex(str(tuning.get("effort", ""))),
        _digest_hex(str(tuning.get("mode", ""))),
        _digest_hex(str(envelope.get("payload", ""))),
        str(int(envelope.get("ts", 0))),
    ]
    h = hashlib.sha256()
    h.update(OWNER_PROMPT_DOMAIN)
    h.update("|".join(parts).encode("utf-8"))
    return h.digest()


def verify_prompt_for_target(
    envelope: dict[str, Any],
    local_peer_pub: bytes,
    owner_pubs: Sequence[bytes],
) -> tuple[bool, str]:
    """Verify owner Ed25519 signature AND strict target_peer_pubkey binding.

    Returns (True, "") only when the prompt is canonically signed by an
    authorized owner key specifically for `local_peer_pub`.
    """
    if not isinstance(envelope, dict) or envelope.get("v") != 1:
        return False, "invalid envelope version"
    if len(local_peer_pub) != 32 or not owner_pubs:
        return False, "invalid key material"
    session_id = str(envelope.get("session_id", "")).strip()
    turn_nonce = str(envelope.get("turn_nonce", "")).strip()
    if not session_id or not turn_nonce:
        return False, "missing session_id or turn_nonce"
    target_hex = str(envelope.get("target_peer_pubkey", "")).strip().lower()
    try:
        target_bytes = bytes.fromhex(target_hex)
    except ValueError:
        return False, "invalid target_peer_pubkey hex"
    if len(target_bytes) != 32:
        return False, "invalid target_peer_pubkey length"
    if target_bytes != local_peer_pub:
        return False, "target_peer_pubkey mismatch (cross-peer redirection blocked)"
    sig_hex = str(envelope.get("owner_sig", "")).strip()
    try:
        sig_bytes = bytes.fromhex(sig_hex)
    except ValueError:
        return False, "invalid signature hex"
    if len(sig_bytes) != 64:
        return False, "invalid signature length"
    msg = prompt_signing_input(envelope)
    for pub in owner_pubs:
        if len(pub) == 32 and verify_ed25519(pub, msg, sig_bytes):
            return True, ""
    return False, "ed25519 signature verification failed"


def answer_signing_input(envelope: dict[str, Any]) -> bytes:
    """Build the canonical SHA-256 signing digest matching Go `answerSigningInput`."""
    parts = [
        str(int(envelope.get("v", 0))),
        str(envelope.get("target_peer_pubkey", "")).strip().lower(),
        _digest_hex(str(envelope.get("session_id", ""))),
        _digest_hex(str(envelope.get("turn_nonce", ""))),
        _digest_hex(str(envelope.get("request_id", ""))),
        _digest_hex(str(envelope.get("decision", ""))),
        str(int(envelope.get("ts", 0))),
    ]
    h = hashlib.sha256()
    h.update(OWNER_ANSWER_DOMAIN)
    h.update("|".join(parts).encode("utf-8"))
    return h.digest()


def verify_answer_for_target(
    envelope: dict[str, Any],
    local_peer_pub: bytes,
    owner_pubs: Sequence[bytes],
) -> tuple[bool, str]:
    """Verify owner Ed25519 signature AND target_peer_pubkey binding on AnswerEnvelope."""
    if not isinstance(envelope, dict) or envelope.get("v") != 1:
        return False, "invalid answer envelope version"
    if len(local_peer_pub) != 32 or not owner_pubs:
        return False, "invalid key material"
    session_id = str(envelope.get("session_id", "")).strip()
    request_id = str(envelope.get("request_id", "")).strip()
    if not session_id or not request_id:
        return False, "missing session_id or request_id"
    target_hex = str(envelope.get("target_peer_pubkey", "")).strip().lower()
    try:
        target_bytes = bytes.fromhex(target_hex)
    except ValueError:
        return False, "invalid target_peer_pubkey hex"
    if len(target_bytes) != 32:
        return False, "invalid target_peer_pubkey length"
    if target_bytes != local_peer_pub:
        return False, "target_peer_pubkey mismatch (cross-peer redirection blocked)"
    sig_hex = str(envelope.get("owner_sig", "")).strip()
    try:
        sig_bytes = bytes.fromhex(sig_hex)
    except ValueError:
        return False, "invalid signature hex"
    if len(sig_bytes) != 64:
        return False, "invalid signature length"
    msg = answer_signing_input(envelope)
    for pub in owner_pubs:
        if len(pub) == 32 and verify_ed25519(pub, msg, sig_bytes):
            return True, ""
    return False, "ed25519 signature verification failed"
