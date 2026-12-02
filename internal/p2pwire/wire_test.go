package p2pwire

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func genEd25519(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func TestA4OwnerPromptBindingAndNonRedirectability(t *testing.T) {
	ownerPub, ownerPriv := genEd25519(t)
	peerAPub, _ := genEd25519(t)
	peerBPub, peerBPriv := genEd25519(t)

	// Genuine owner prompt addressed to Peer B.
	promptForB, err := SignPrompt(ownerPriv, peerBPub, PromptEnvelope{
		SessionID: "sess-1",
		TurnNonce: "nonce-1",
		Runtime:   "hermes",
		CWD:       "/work",
		Tuning:    Tuning{Model: "m1", Effort: "high", Mode: "auto"},
		Payload:   "run diagnostics on peer B",
		Timestamp: 1796200000,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Peer B accepts its own prompt.
	if err := VerifyPromptForTarget(promptForB, peerBPub, []ed25519.PublicKey{ownerPub}); err != nil {
		t.Fatalf("Peer B rejected its own valid prompt: %v", err)
	}

	// IF-7 / A4: Compromised Peer B replays that exact Owner-signed prompt against Peer A.
	if err := VerifyPromptForTarget(promptForB, peerAPub, []ed25519.PublicKey{ownerPub}); err != ErrTargetPeerMismatch {
		t.Fatalf("IF-7 violation: Peer A did not reject redirected prompt for Peer B (got %v)", err)
	}

	// Peer B rewrites target_peer_pubkey to Peer A while keeping Owner's signature -> must fail.
	tampered := promptForB
	tampered.TargetPeerPub = SignMustHex(peerAPub)
	if err := VerifyPromptForTarget(tampered, peerAPub, []ed25519.PublicKey{ownerPub}); err != ErrBadSignature {
		t.Fatalf("rewritten target_peer_pubkey must fail Ed25519 verify, got %v", err)
	}

	// Peer B tries to forge an Owner prompt directly using Peer B's own private key -> must fail.
	forged, err := SignPrompt(peerBPriv, peerAPub, PromptEnvelope{
		SessionID: "sess-forged",
		TurnNonce: "nonce-forged",
		Payload:   "forged by peer B",
		Timestamp: 1796200001,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyPromptForTarget(forged, peerAPub, []ed25519.PublicKey{ownerPub}); err != ErrBadSignature {
		t.Fatalf("A4 violation: Peer B forged owner prompt accepted (got %v)", err)
	}

	// Mutating CWD / Model / Payload invalidates signature.
	badCWD := promptForB
	badCWD.CWD = "/etc"
	if err := VerifyPromptForTarget(badCWD, peerBPub, []ed25519.PublicKey{ownerPub}); err != ErrBadSignature {
		t.Fatalf("mutated CWD unexpectedly accepted: %v", err)
	}
}

func SignMustHex(pub ed25519.PublicKey) string {
	// Helper mirroring hex encoding of target pubkey.
	const hexdigits = "0123456789abcdef"
	out := make([]byte, len(pub)*2)
	for i, b := range pub {
		out[i*2] = hexdigits[b>>4]
		out[i*2+1] = hexdigits[b&0x0f]
	}
	return string(out)
}

func TestA4PeerRecordForgeryRejected(t *testing.T) {
	peerAPub, peerAPriv := genEd25519(t)
	_, peerBPriv := genEd25519(t)

	recA, err := SignPeerRecord(peerAPriv, PeerRecord{
		Kind:      "output",
		SessionID: "sess-1",
		TurnNonce: "n1",
		Seq:       1,
		Final:     true,
		OK:        true,
		Body:      json.RawMessage(`{"text":"hello"}`),
		Timestamp: 1796200005,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyPeerRecord(recA, peerAPub); err != nil {
		t.Fatalf("valid Peer A output rejected: %v", err)
	}
	// Compromised Peer B tries to forge Peer A's output / node card.
	forgedByB, err := SignPeerRecord(peerBPriv, PeerRecord{
		Kind:      "node_card",
		Body:      json.RawMessage(`{"runtimes":["hermes"]}`),
		Timestamp: 1796200006,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyPeerRecord(forgedByB, peerAPub); err != ErrBadSignature {
		t.Fatalf("A4 violation: Peer B forged Peer A node_card accepted: %v", err)
	}
}

func TestFailClosedPolicyNoSilentFallback(t *testing.T) {
	for _, initial := range []TransportMode{ModeP2PPrivacyTier1, ModeP2PPrivacyTier2} {
		pol := NewPolicy(initial)
		for _, ev := range []TransportEvent{
			EventNetworkDrop,
			EventRelayUnreachable,
			EventDirectTimeout,
			EventProbeMismatch,
			EventDowngradeHint,
		} {
			if err := pol.ApplyAutomatic(ev); err != ErrFailClosed {
				t.Fatalf("mode %v event %v: expected ErrFailClosed, got %v", initial, ev, err)
			}
			if !pol.Mode().IsPrivacyP2P() || pol.Mode().IsForbiddenFallback() {
				t.Fatalf("IF-5 violation: silent fallback occurred to %v", pol.Mode())
			}
			if pol.AllowsCentralHoncho() || pol.AllowsThirdPartyPush() {
				t.Fatalf("IF-5 violation: Honcho or third-party push enabled in P2P privacy mode")
			}
		}
		pol.OperatorSwitch(ModeCentralHoncho)
		if !pol.AllowsCentralHoncho() {
			t.Fatalf("explicit operator switch did not take effect")
		}
	}
}

func TestEncryptedLocalStoreAtRestAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	key := make([]byte, 32)
	_, _ = rand.Read(key)

	st, err := OpenLocalStore(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	secret := "SUPER_SENSITIVE_OWNER_PROMPT_TEXT"
	if err := st.Append("sess-alpha", map[string]string{"text": secret}); err != nil {
		t.Fatal(err)
	}

	// Verify ciphertext at rest contains zero plaintext secret bytes and mode is 0600.
	p := filepath.Join(dir, "sess-alpha.enc.jsonl")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatalf("IF-8 violation: plaintext secret stored on disk")
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("IF-8 violation: store file mode = %o, want 0600", info.Mode().Perm())
	}

	recs, err := st.ReadAll("sess-alpha")
	if err != nil || len(recs) != 1 || !bytes.Contains(recs[0], []byte(secret)) {
		t.Fatalf("ReadAll mismatch: len=%d err=%v", len(recs), err)
	}

	// Wrong key must fail AEAD authentication.
	wrongKey := make([]byte, 32)
	_, _ = rand.Read(wrongKey)
	st2, err := OpenLocalStore(dir, wrongKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.ReadAll("sess-alpha"); err != ErrStoreCorrupt {
		t.Fatalf("wrong key must fail with ErrStoreCorrupt, got %v", err)
	}

	// Permissive file mode must be rejected.
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReadAll("sess-alpha"); err != ErrStorePermission {
		t.Fatalf("permissive store file must fail with ErrStorePermission, got %v", err)
	}
}

func TestLocalStoreTruncatesPartialWriteFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions-partial")
	key := make([]byte, 32)
	_, _ = rand.Read(key)

	st, err := OpenLocalStore(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Append("sess-partial", map[string]string{"seq": "1"}); err != nil {
		t.Fatalf("first Append failed: %v", err)
	}

	// Simulate a partial write (e.g., ENOSPC mid-line) leaving a truncated JSON prefix.
	st.writeFn = func(f *os.File, b []byte) (int, error) {
		partial := b
		if len(partial) > 12 {
			partial = b[:12]
		}
		n, _ := f.Write(partial)
		return n, errors.New("simulated ENOSPC")
	}
	if err := st.Append("sess-partial", map[string]string{"seq": "2"}); err == nil {
		t.Fatalf("expected Append error on simulated partial write")
	}

	// Existing records must remain intact and readable (not ErrStoreCorrupt).
	recs, err := st.ReadAll("sess-partial")
	if err != nil {
		t.Fatalf("ReadAll after partial write failed: %v", err)
	}
	if len(recs) != 1 || !bytes.Contains(recs[0], []byte(`"1"`)) {
		t.Fatalf("unexpected records after rollback: len=%d recs=%q", len(recs), recs)
	}

	// After space recovers, subsequent Append and ReadAll must succeed cleanly.
	st.writeFn = nil
	if err := st.Append("sess-partial", map[string]string{"seq": "2"}); err != nil {
		t.Fatalf("retry Append failed: %v", err)
	}
	recs, err = st.ReadAll("sess-partial")
	if err != nil {
		t.Fatalf("ReadAll after retry Append failed: %v", err)
	}
	if len(recs) != 2 || !bytes.Contains(recs[0], []byte(`"1"`)) || !bytes.Contains(recs[1], []byte(`"2"`)) {
		t.Fatalf("unexpected records after retry: len=%d", len(recs))
	}
}

func TestLocalStoreNormalizesSessionIDForFileAndAAD(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions-norm")
	key := make([]byte, 32)
	_, _ = rand.Read(key)

	st, err := OpenLocalStore(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Append("sess", map[string]string{"n": "first"}); err != nil {
		t.Fatalf("Append(sess): %v", err)
	}
	if err := st.Append(" sess ", map[string]string{"n": "second"}); err != nil {
		t.Fatalf("Append(' sess '): %v", err)
	}

	for _, id := range []string{"sess", " sess ", "	sess\n"} {
		recs, err := st.ReadAll(id)
		if err != nil {
			t.Fatalf("ReadAll(%q) failed: %v", id, err)
		}
		if len(recs) != 2 || !bytes.Contains(recs[0], []byte("first")) || !bytes.Contains(recs[1], []byte("second")) {
			t.Fatalf("ReadAll(%q) mismatch: len=%d", id, len(recs))
		}
	}
}

func TestCrossLanguageVectorEmit(t *testing.T) {
	ownerPub, ownerPriv := genEd25519(t)
	peerAPub, _ := genEd25519(t)
	peerBPub, _ := genEd25519(t)
	env, err := SignPrompt(ownerPriv, peerBPub, PromptEnvelope{
		SessionID: "cross-lang-1",
		TurnNonce: "nonce-99",
		Runtime:   "hermes",
		CWD:       "/work",
		Tuning:    Tuning{Model: "m1", Effort: "high", Mode: "auto"},
		Payload:   "verify cross-language binding",
		Timestamp: 1796200123,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]any{
		"owner_pub":  SignMustHex(ownerPub),
		"peer_a_pub": SignMustHex(peerAPub),
		"peer_b_pub": SignMustHex(peerBPub),
		"envelope":   env,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("P2P_VECTOR_JSON:%s", string(b))
}
