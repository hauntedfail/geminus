package p2pcrypto

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/hauntedfail/geminus/internal/e2ee"
)

func mustPairSession(t *testing.T) (idI, idR *PeerIdentity, sessI, sessR *Session, keysI, keysR *SessionKeys) {
	t.Helper()
	var err error
	idI, err = GenerateIdentity()
	if err != nil {
		t.Fatalf("GenerateIdentity I: %v", err)
	}
	idR, err = GenerateIdentity()
	if err != nil {
		t.Fatalf("GenerateIdentity R: %v", err)
	}
	hsI, msg1, err := NewInitiatorHandshake(idI, idR.Public())
	if err != nil {
		t.Fatalf("NewInitiatorHandshake: %v", err)
	}
	if !IsValidBucket(len(msg1)) {
		t.Fatalf("msg1 len %d violates strict bucket padding", len(msg1))
	}
	// Passive observer check: initiator static public keys must NOT appear in msg1.
	if bytes.Contains(msg1, idI.SignPub) || bytes.Contains(msg1, idI.DHPub.Bytes()) || bytes.Contains(msg1, idI.KEMPub.Bytes()) {
		t.Fatalf("msg1 leaked initiator static identity in cleartext")
	}

	keysR, gotPeer, msg2, err := AcceptResponderHandshake(idR, []PeerPublic{idI.Public()}, msg1)
	if err != nil {
		t.Fatalf("AcceptResponderHandshake: %v", err)
	}
	if !gotPeer.Equal(idI.Public()) {
		t.Fatalf("responder got wrong initiator public key")
	}
	if !IsValidBucket(len(msg2)) {
		t.Fatalf("msg2 len %d violates strict bucket padding", len(msg2))
	}

	keysI, err = hsI.Complete(msg2)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if keysI.SessionID != keysR.SessionID || keysI.RootKey != keysR.RootKey || keysI.DemuxRoot != keysR.DemuxRoot {
		t.Fatalf("derived session keys diverged between initiator and responder")
	}
	return idI, idR, NewSession(keysI, true), NewSession(keysR, false), keysI, keysR
}

func TestHandshakeRejectsUnauthorizedAndTampered(t *testing.T) {
	idI, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idR, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idOther, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	_, msg1, err := NewInitiatorHandshake(idI, idR.Public())
	if err != nil {
		t.Fatal(err)
	}
	// Unknown peer not in allowlist must be rejected.
	if _, _, _, err := AcceptResponderHandshake(idR, []PeerPublic{idOther.Public()}, msg1); err != ErrPeerUnauthorized {
		t.Fatalf("expected ErrPeerUnauthorized, got %v", err)
	}
	// Bit-flip on msg1 must fail authentication.
	bad := append([]byte(nil), msg1...)
	bad[len(bad)-1] ^= 0x01
	if _, _, _, err := AcceptResponderHandshake(idR, []PeerPublic{idI.Public()}, bad); err == nil {
		t.Fatalf("tampered msg1 unexpectedly succeeded")
	}
}

func TestRatchetA2TamperReplayReorderAndBuckets(t *testing.T) {
	_, _, sessI, sessR, _, _ := mustPairSession(t)

	// Verify 100% bucket alignment across varied payload lengths.
	for _, n := range []int{0, 1, 13, 180, 210, 211, 900, 978, 979, 4000, 4050, 4051, 9000} {
		payload := make([]byte, n)
		_, _ = rand.Read(payload)
		frame, err := sessI.Seal(1, FrameKindData, payload)
		if err != nil {
			t.Fatalf("Seal(len=%d): %v", n, err)
		}
		if !IsValidBucket(len(frame)) {
			t.Fatalf("IF-6 violation: frame len %d for payload %d not in bucket set", len(frame), n)
		}
		// Bit-flip tamper on header, middle, and tag -> 100% rejection.
		for _, idx := range []int{0, 5, 17, FrameHeaderBytes + 2, len(frame) - 1} {
			bad := append([]byte(nil), frame...)
			bad[idx] ^= 0x80
			if _, err := sessR.Open(bad); err == nil {
				t.Fatalf("A2 tamper at byte %d unexpectedly accepted", idx)
			}
		}
		// Truncation -> 100% rejection.
		if _, err := sessR.Open(frame[:len(frame)-1]); err == nil {
			t.Fatalf("truncated frame unexpectedly accepted")
		}
		dec, err := sessR.Open(frame)
		if err != nil {
			t.Fatalf("Open(len=%d): %v", n, err)
		}
		if !bytes.Equal(dec.Payload, payload) {
			t.Fatalf("payload mismatch at len=%d", n)
		}
		// Replay of exact same frame -> 100% rejection.
		if _, err := sessR.Open(frame); err == nil {
			t.Fatalf("A2 replay at len=%d unexpectedly accepted", n)
		}
	}

	// Out-of-order beyond ReplayWindowSize -> 100% rejection.
	var queued [][]byte
	for i := 0; i < ReplayWindowSize+5; i++ {
		f, err := sessI.Seal(1, FrameKindData, []byte("seq-item"))
		if err != nil {
			t.Fatal(err)
		}
		queued = append(queued, f)
	}
	if _, err := sessR.Open(queued[len(queued)-1]); err == nil {
		t.Fatalf("out-of-window frame (+%d ahead) unexpectedly accepted", ReplayWindowSize+5)
	}
}

func TestAdversaryA4SiblingPeerIsolation(t *testing.T) {
	idOwner, idA, sessOwnerA, _, _, _ := mustPairSession(t)
	idB, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	// Establish a legitimate separate session Owner <-> Peer B.
	hsOB, msg1B, err := NewInitiatorHandshake(idOwner, idB.Public())
	if err != nil {
		t.Fatal(err)
	}
	keysB, _, msg2B, err := AcceptResponderHandshake(idB, []PeerPublic{idOwner.Public()}, msg1B)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hsOB.Complete(msg2B); err != nil {
		t.Fatal(err)
	}
	sessB := NewSession(keysB, false)

	// Owner sends secret payload to Peer A; compromised Peer B tries to open it.
	secretFrame, err := sessOwnerA.Seal(1, FrameKindData, []byte("TOP_SECRET_FOR_PEER_A"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(secretFrame, []byte("TOP_SECRET_FOR_PEER_A")) {
		t.Fatalf("plaintext leaked into encrypted frame")
	}
	if _, err := sessB.Open(secretFrame); err == nil {
		t.Fatalf("A4 violation: compromised sibling Peer B decrypted Owner<->PeerA frame")
	}

	// Verify PairDomain isolation matches Lean 4 theorem.
	domOA, err := PairDomain(idOwner.SignPub, idA.SignPub)
	if err != nil {
		t.Fatal(err)
	}
	domOB, err := PairDomain(idOwner.SignPub, idB.SignPub)
	if err != nil {
		t.Fatal(err)
	}
	domAB, err := PairDomain(idA.SignPub, idB.SignPub)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(domOA, domOB) || bytes.Equal(domOA, domAB) {
		t.Fatalf("pairwise domain collision across distinct peers")
	}
}

func TestAdversaryA5PFSAndPCSRecovery(t *testing.T) {
	_, _, sessI, sessR, _, _ := mustPairSession(t)

	// Epoch 0: send secret payload_t_minus_1.
	fPrev, err := sessI.Seal(1, FrameKindData, []byte("PAST_EPOCH_SECRET_PFS"))
	if err != nil {
		t.Fatal(err)
	}
	decPrev, err := sessR.Open(fPrev)
	if err != nil || string(decPrev.Payload) != "PAST_EPOCH_SECRET_PFS" {
		t.Fatalf("epoch 0 open failed: %v", err)
	}

	// Advance another message so chain key advances past seq 0, then snapshot live state at time t.
	fMid, err := sessI.Seal(1, FrameKindData, []byte("MID_EPOCH_FRAME"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessR.Open(fMid); err != nil {
		t.Fatal(err)
	}
	leakedAtT := sessI.SnapshotState()

	// PFS check: attacker holding live state at time t tries to decrypt fPrev (epoch 0, seq 0)
	// using leaked sendChainKey / recvChainKey / rootKey.
	hdrPrev := fPrev[:FrameHeaderBytes]
	sealedPrev := fPrev[FrameHeaderBytes:]
	n0 := frameNonce(1, 0, 0)
	for _, candChain := range [][32]byte{leakedAtT.SendChainKey, leakedAtT.RecvChainKey, leakedAtT.RootKey} {
		mk, _, _ := advanceChain(candChain, 1, 0, 0)
		if _, err := e2ee.OpenAEAD(mk[:], n0[:], sealedPrev, hdrPrev); err == nil {
			t.Fatalf("A5 PFS violation: leaked state at t decrypted past epoch frame")
		}
		if _, err := e2ee.OpenAEAD(candChain[:], n0[:], sealedPrev, hdrPrev); err == nil {
			t.Fatalf("A5 PFS violation: raw leaked key decrypted past epoch frame")
		}
	}

	// PCS check: trigger fresh X25519 + ML-KEM-768 ratchet step and send epoch t+1 payload.
	sessI.ForcePCSRatchet()
	fFuture, err := sessI.Seal(1, FrameKindData, []byte("FUTURE_POST_COMPROMISE_SECRET"))
	if err != nil {
		t.Fatal(err)
	}
	decFuture, err := sessR.Open(fFuture)
	if err != nil || string(decFuture.Payload) != "FUTURE_POST_COMPROMISE_SECRET" {
		t.Fatalf("epoch t+1 open failed: %v", err)
	}
	if decFuture.Epoch == 0 || decFuture.KEMEpoch == 0 {
		t.Fatalf("expected DH + ML-KEM ratchet epoch advance, got epoch=%d kemEpoch=%d", decFuture.Epoch, decFuture.KEMEpoch)
	}

	// Attacker holding only leakedAtT (rootKey + chainKeys from epoch t) cannot derive epoch t+1 key
	// because fresh ephemeral X25519 + ML-KEM-768 shared secrets were mixed in.
	rHdrLen := int(binary.BigEndian.Uint16(fFuture[14:16]))
	aadFuture := fFuture[:FrameHeaderBytes+rHdrLen]
	sealedFuture := fFuture[FrameHeaderBytes+rHdrLen:]
	nFuture := frameNonce(1, decFuture.Epoch, 0)
	for _, cand := range [][32]byte{leakedAtT.RootKey, leakedAtT.SendChainKey, leakedAtT.RecvChainKey} {
		mk, _, _ := advanceChain(cand, 1, decFuture.Epoch, 0)
		if _, err := e2ee.OpenAEAD(mk[:], nFuture[:], sealedFuture, aadFuture); err == nil {
			t.Fatalf("A5 PCS violation: pre-ratchet leaked state decrypted post-ratchet frame")
		}
	}
}

func TestBTPRotatingDemuxTagsAndSilentDrop(t *testing.T) {
	_, _, _, _, keysI, _ := mustPairSession(t)
	now := time.Unix(1796200000, 0)
	tbl := NewTagTable()
	tbl.nowFn = func() time.Time { return now }
	if err := tbl.RegisterSession("peer-a", keysI.DemuxRoot, 1, now); err != nil {
		t.Fatal(err)
	}

	ep := CurrentDemuxEpoch(now)
	tag0, err := DeriveDemuxTag(keysI.DemuxRoot, 1, ep, 0)
	if err != nil {
		t.Fatal(err)
	}
	tag1, err := DeriveDemuxTag(keysI.DemuxRoot, 1, ep, 1)
	if err != nil {
		t.Fatal(err)
	}
	if tag0 == tag1 {
		t.Fatalf("rotating BTP tags must differ per slot")
	}

	peer, err := tbl.Lookup(tag0[:])
	if err != nil || peer != "peer-a" {
		t.Fatalf("Lookup(tag0) = (%q, %v), want peer-a", peer, err)
	}
	// Consumed one-time tag must be rejected on replay (Silent Drop).
	if _, err := tbl.Lookup(tag0[:]); err != ErrUnknownDemuxTag {
		t.Fatalf("replayed BTP tag must fail with ErrUnknownDemuxTag, got %v", err)
	}
	// F6.2: Crossing a 5-minute epoch boundary automatically refreshes session tags.
	futureTime := now.Add(3 * DemuxEpochDuration)
	tbl.nowFn = func() time.Time { return futureTime }
	futureEp := CurrentDemuxEpoch(futureTime)
	tagFuture, err := DeriveDemuxTag(keysI.DemuxRoot, 1, futureEp, 2)
	if err != nil {
		t.Fatal(err)
	}
	if peer, err := tbl.Lookup(tagFuture[:]); err != nil || peer != "peer-a" {
		t.Fatalf("F6.2 epoch refresh failed: peer=%q err=%v", peer, err)
	}
	// Random probe tag must fail in O(1) with ErrUnknownDemuxTag.
	var probe [DemuxTagSize]byte
	_, _ = rand.Read(probe[:])
	if _, err := tbl.Lookup(probe[:]); err != ErrUnknownDemuxTag {
		t.Fatalf("random probe tag must fail with ErrUnknownDemuxTag, got %v", err)
	}
}

func TestIdentitySaveLoadPermissionEnforcement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys", "peer.key")
	id, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(path, id); err != nil {
		t.Fatal(err)
	}
	if err := checkIdentityFilePermissions(path); err != nil {
		t.Fatalf("saved identity failed permission check: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != IdentityFileMode {
			t.Fatalf("key file mode = %o, want %o", info.Mode().Perm(), IdentityFileMode)
		}
	}
	loaded, err := LoadIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Public().Equal(id.Public()) {
		t.Fatalf("reloaded identity public keys mismatch")
	}
	if runtime.GOOS != "windows" {
		// IF-8: world/group-readable key file must be refused.
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadIdentity(path); err != ErrInsecureFileMode {
			t.Fatalf("expected ErrInsecureFileMode for 0644 file, got %v", err)
		}
	}
}

func TestStreamCoalescerClampingAndCoverTicks(t *testing.T) {
	var mu sync.Mutex
	var batches []CoalescedBatch
	c := NewStreamCoalescer(10*time.Millisecond, true, func(b CoalescedBatch) error {
		mu.Lock()
		batches = append(batches, b)
		mu.Unlock()
		return nil
	})
	if c.Window() != MinCoalesceWindow {
		t.Fatalf("expected clamped window %v, got %v", MinCoalesceWindow, c.Window())
	}
	c.Start()
	c.Push([]byte("hel"))
	c.Push([]byte("lo"))
	time.Sleep(110 * time.Millisecond)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(batches) < 2 {
		t.Fatalf("expected coalesced data + cover ticks, got %d batches", len(batches))
	}
	if string(batches[0].Data) != "hello" || batches[0].Cover {
		t.Fatalf("unexpected first batch: %+v", batches[0])
	}
	foundCover := false
	for _, b := range batches[1:] {
		if b.Cover {
			foundCover = true
			break
		}
	}
	if !foundCover {
		t.Fatalf("expected at least one cover tick during idle interval")
	}
}
