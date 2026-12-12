package p2pcrypto

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/e2ee"
)

func TestRatchetCoverOuterHeaderIndistinguishable(t *testing.T) {
	_, _, sessI, sessR, _, _ := mustPairSession(t)

	dataFrame, err := sessI.Seal(1, FrameKindData, []byte("hello"))
	if err != nil {
		t.Fatalf("Seal data: %v", err)
	}
	coverFrame, err := sessI.Seal(1, FrameKindCover, nil)
	if err != nil {
		t.Fatalf("Seal cover: %v", err)
	}

	if dataFrame[1] != coverFrame[1] || dataFrame[1] != 0 {
		t.Fatalf("outer header flags differ or leak cover bit: data=0x%02x cover=0x%02x", dataFrame[1], coverFrame[1])
	}
	if len(dataFrame) != len(coverFrame) {
		t.Fatalf("cover and small data frame bucket sizes differ: data=%d cover=%d", len(dataFrame), len(coverFrame))
	}

	decData, err := sessR.Open(dataFrame)
	if err != nil {
		t.Fatalf("Open data: %v", err)
	}
	if decData.Kind != FrameKindData || string(decData.Payload) != "hello" {
		t.Fatalf("unexpected decoded data frame: kind=%d payload=%q", decData.Kind, decData.Payload)
	}
	decCover, err := sessR.Open(coverFrame)
	if err != nil {
		t.Fatalf("Open cover: %v", err)
	}
	if decCover.Kind != FrameKindCover || len(decCover.Payload) != 0 {
		t.Fatalf("unexpected decoded cover frame: kind=%d payloadLen=%d", decCover.Kind, len(decCover.Payload))
	}

	// Also confirm identical outer flags when carrying a ratchet transition header.
	sessI.ForcePCSRatchet()
	stepCover, err := sessI.Seal(1, FrameKindCover, nil)
	if err != nil {
		t.Fatalf("Seal step cover: %v", err)
	}
	stepData, err := sessI.Seal(1, FrameKindData, []byte("after-step"))
	if err != nil {
		t.Fatalf("Seal step data: %v", err)
	}
	if stepCover[1] != stepData[1] {
		t.Fatalf("transition outer flags differ for cover vs data: cover=0x%02x data=0x%02x", stepCover[1], stepData[1])
	}
	if dec, err := sessR.Open(stepCover); err != nil || dec.Kind != FrameKindCover {
		t.Fatalf("Open step cover failed: dec=%+v err=%v", dec, err)
	}
	if dec, err := sessR.Open(stepData); err != nil || dec.Kind != FrameKindData || string(dec.Payload) != "after-step" {
		t.Fatalf("Open step data failed: dec=%+v err=%v", dec, err)
	}
}

func TestRatchetLostFirstTransitionFrame(t *testing.T) {
	_, _, sessI, sessR, _, _ := mustPairSession(t)

	// Epoch 0 warm-up.
	f0, err := sessI.Seal(1, FrameKindData, []byte("ep0"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessR.Open(f0); err != nil {
		t.Fatal(err)
	}

	// Initiator steps to epoch 1; UDP drops the first transition frame (seq=0).
	sessI.ForcePCSRatchet()
	lostStep0, err := sessI.Seal(1, FrameKindData, []byte("lost-ep1-seq0"))
	if err != nil {
		t.Fatal(err)
	}
	_ = lostStep0 // Simulated UDP loss.
	if !sessI.HasPendingTransition() {
		t.Fatalf("expected pending transition header until peer confirms new epoch")
	}

	// Subsequent frames in epoch 1 still carry the transition header until acked.
	f1, err := sessI.Seal(1, FrameKindData, []byte("ep1-seq1"))
	if err != nil {
		t.Fatal(err)
	}
	f2, err := sessI.Seal(1, FrameKindData, []byte("ep1-seq2"))
	if err != nil {
		t.Fatal(err)
	}

	dec1, err := sessR.Open(f1)
	if err != nil {
		t.Fatalf("Open(ep1-seq1) after losing seq0 failed: %v", err)
	}
	if dec1.Epoch != 1 || dec1.Seq != 1 || string(dec1.Payload) != "ep1-seq1" {
		t.Fatalf("unexpected dec1: %+v", dec1)
	}
	dec2, err := sessR.Open(f2)
	if err != nil || string(dec2.Payload) != "ep1-seq2" {
		t.Fatalf("Open(ep1-seq2) failed: dec=%+v err=%v", dec2, err)
	}

	// Responder replies (advancing to epoch 2), confirming receipt of epoch 1.
	r0, err := sessR.Seal(1, FrameKindData, []byte("resp-ep2"))
	if err != nil {
		t.Fatal(err)
	}
	decR0, err := sessI.Open(r0)
	if err != nil || decR0.Epoch != 2 || string(decR0.Payload) != "resp-ep2" {
		t.Fatalf("Initiator Open(resp-ep2) failed: dec=%+v err=%v", decR0, err)
	}
	if sessI.HasPendingTransition() {
		t.Fatalf("expected pending transition cleared after responder confirmed epoch 2")
	}

	// Bidirectional traffic continues cleanly.
	f3, err := sessI.Seal(1, FrameKindData, []byte("init-ep3"))
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := sessR.Open(f3); err != nil || string(dec.Payload) != "init-ep3" {
		t.Fatalf("Responder Open(init-ep3) failed: dec=%+v err=%v", dec, err)
	}
}

func TestRatchetReorderedTransitionFrames(t *testing.T) {
	_, _, sessI, sessR, _, _ := mustPairSession(t)

	// Seal two frames in epoch 0: deliver seq 0, hold seq 1 to arrive AFTER epoch 1!
	e0s0, err := sessI.Seal(1, FrameKindData, []byte("e0-s0"))
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := sessR.Open(e0s0); err != nil || string(dec.Payload) != "e0-s0" {
		t.Fatalf("Open(e0-s0): %v", err)
	}
	e0s1Delayed, err := sessI.Seal(1, FrameKindData, []byte("e0-s1-delayed"))
	if err != nil {
		t.Fatal(err)
	}

	// Initiator advances to epoch 1 and sends seq 0 and seq 1.
	sessI.ForcePCSRatchet()
	e1s0, err := sessI.Seal(1, FrameKindData, []byte("e1-s0"))
	if err != nil {
		t.Fatal(err)
	}
	e1s1, err := sessI.Seal(1, FrameKindData, []byte("e1-s1"))
	if err != nil {
		t.Fatal(err)
	}

	// Reorder #1: epoch 1 seq 1 arrives BEFORE epoch 1 seq 0.
	dec, err := sessR.Open(e1s1)
	if err != nil || dec.Epoch != 1 || dec.Seq != 1 || string(dec.Payload) != "e1-s1" {
		t.Fatalf("reordered e1-s1 failed: dec=%+v err=%v", dec, err)
	}

	// Reorder #2: late epoch 0 seq 1 arrives AFTER responder already entered epoch 1.
	decLate, err := sessR.Open(e0s1Delayed)
	if err != nil || decLate.Epoch != 0 || decLate.Seq != 1 || string(decLate.Payload) != "e0-s1-delayed" {
		t.Fatalf("reordered previous-epoch frame failed: dec=%+v err=%v", decLate, err)
	}
	// Replaying the late previous-epoch frame must be rejected.
	if _, err := sessR.Open(e0s1Delayed); err != ErrReplayDetected {
		t.Fatalf("replayed previous-epoch frame: got %v, want ErrReplayDetected", err)
	}

	// Reorder #3: epoch 1 seq 0 arrives last and opens via skipped key cache.
	dec0, err := sessR.Open(e1s0)
	if err != nil || dec0.Epoch != 1 || dec0.Seq != 0 || string(dec0.Payload) != "e1-s0" {
		t.Fatalf("reordered e1-s0 failed: dec=%+v err=%v", dec0, err)
	}
	if _, err := sessR.Open(e1s0); err != ErrReplayDetected {
		t.Fatalf("replayed e1-s0: got %v, want ErrReplayDetected", err)
	}
}

func TestRatchetSimultaneousCrossedSteps(t *testing.T) {
	_, _, sessI, sessR, _, _ := mustPairSession(t)

	// Both peers initiate a ratchet step concurrently before receiving each other's step.
	sessI.ForcePCSRatchet()
	sessR.ForcePCSRatchet()

	fI0, err := sessI.Seal(1, FrameKindData, []byte("cross-I-0"))
	if err != nil {
		t.Fatal(err)
	}
	fI1, err := sessI.Seal(1, FrameKindData, []byte("cross-I-1"))
	if err != nil {
		t.Fatal(err)
	}
	fR0, err := sessR.Seal(1, FrameKindData, []byte("cross-R-0"))
	if err != nil {
		t.Fatal(err)
	}
	fR1, err := sessR.Seal(1, FrameKindData, []byte("cross-R-1"))
	if err != nil {
		t.Fatal(err)
	}

	// Both sides must decrypt each other's crossed epoch-1 frames cleanly.
	if dec, err := sessI.Open(fR0); err != nil || string(dec.Payload) != "cross-R-0" {
		t.Fatalf("Initiator Open(cross-R-0) failed: dec=%+v err=%v", dec, err)
	}
	if dec, err := sessR.Open(fI0); err != nil || string(dec.Payload) != "cross-I-0" {
		t.Fatalf("Responder Open(cross-I-0) failed: dec=%+v err=%v", dec, err)
	}
	if dec, err := sessI.Open(fR1); err != nil || string(dec.Payload) != "cross-R-1" {
		t.Fatalf("Initiator Open(cross-R-1) failed: dec=%+v err=%v", dec, err)
	}
	if dec, err := sessR.Open(fI1); err != nil || string(dec.Payload) != "cross-I-1" {
		t.Fatalf("Responder Open(cross-I-1) failed: dec=%+v err=%v", dec, err)
	}

	// Verify subsequent bidirectional frames converge and succeed across multiple rounds.
	for round := 0; round < 4; round++ {
		msgR := []byte("post-cross-R-to-I")
		wR, err := sessR.Seal(1, FrameKindData, msgR)
		if err != nil {
			t.Fatalf("round %d R Seal: %v", round, err)
		}
		if dec, err := sessI.Open(wR); err != nil || !bytes.Equal(dec.Payload, msgR) {
			t.Fatalf("round %d I Open: dec=%+v err=%v", round, dec, err)
		}

		msgI := []byte("post-cross-I-to-R")
		wI, err := sessI.Seal(1, FrameKindData, msgI)
		if err != nil {
			t.Fatalf("round %d I Seal: %v", round, err)
		}
		if dec, err := sessR.Open(wI); err != nil || !bytes.Equal(dec.Payload, msgI) {
			t.Fatalf("round %d R Open: dec=%+v err=%v", round, dec, err)
		}
	}

	// Also verify a second crossed step at a higher epoch (non-zero base epoch) resolves cleanly.
	sessI.ForcePCSRatchet()
	sessR.ForcePCSRatchet()
	fIHi, err := sessI.Seal(1, FrameKindData, []byte("hi-cross-I"))
	if err != nil {
		t.Fatal(err)
	}
	fRHi, err := sessR.Seal(1, FrameKindData, []byte("hi-cross-R"))
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := sessR.Open(fIHi); err != nil || string(dec.Payload) != "hi-cross-I" {
		t.Fatalf("high-epoch cross R Open: %v", err)
	}
	if dec, err := sessI.Open(fRHi); err != nil || string(dec.Payload) != "hi-cross-R" {
		t.Fatalf("high-epoch cross I Open: %v", err)
	}
	fAfter, err := sessR.Seal(1, FrameKindData, []byte("hi-converged"))
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := sessI.Open(fAfter); err != nil || string(dec.Payload) != "hi-converged" {
		t.Fatalf("post high-epoch cross I Open: %v", err)
	}
}

func TestAdversaryA5FullResponderKeyCompromise1RTTPCS(t *testing.T) {
	_, _, sessI, sessR, _, _ := mustPairSession(t)

	// Exchange an epoch-0 frame.
	f0, err := sessI.Seal(1, FrameKindData, []byte("pre-compromise"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessR.Open(f0); err != nil {
		t.Fatal(err)
	}

	// Adversary compromises responder's FULL live state: rootKey + live DH private + live ML-KEM private.
	sessR.mu.Lock()
	stolenRoot := sessR.rootKey
	stolenRespDH := sessR.localDH
	stolenRespKEM := sessR.localKEM
	sessR.mu.Unlock()

	// Half-step 1 (Initiator -> Responder, epoch 1): encapsulated to the compromised responder keys.
	sessI.ForcePCSRatchet()
	f1, err := sessI.Seal(1, FrameKindData, []byte("HALF_STEP_1_VISIBLE_TO_FULL_RESP_COMPROMISE"))
	if err != nil {
		t.Fatal(err)
	}
	dec1, err := sessR.Open(f1)
	if err != nil || dec1.Epoch != 1 {
		t.Fatalf("Responder Open(f1) failed: dec=%+v err=%v", dec1, err)
	}

	// Honestly confirm the adversary holding full responder private state CAN compute half-step 1's root & chain.
	rHdrLen1 := int(binary.BigEndian.Uint16(f1[14:16]))
	peerDH1, kemCT1, _, err := parseRatchetHeader(f1[FrameHeaderBytes : FrameHeaderBytes+rHdrLen1])
	if err != nil {
		t.Fatalf("parseRatchetHeader(f1): %v", err)
	}
	dh1, err := stolenRespDH.ECDH(peerDH1)
	if err != nil {
		t.Fatalf("adversary ECDH(f1): %v", err)
	}
	kemSS1, err := stolenRespKEM.Decapsulate(kemCT1)
	if err != nil {
		t.Fatalf("adversary Decapsulate(f1): %v", err)
	}
	advRoot1, advChain1, err := mixRootRatchet(stolenRoot, dh1, kemSS1, 1)
	if err != nil {
		t.Fatalf("adversary mixRootRatchet(f1): %v", err)
	}
	advMK1, _, err := advanceChain(advChain1, 1, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	n1 := frameNonce(1, 1, 0)
	if _, err := e2ee.OpenAEAD(advMK1[:], n1[:], f1[FrameHeaderBytes+rHdrLen1:], f1[:FrameHeaderBytes+rHdrLen1]); err != nil {
		t.Fatalf("expected full-responder-compromise adversary to decrypt one-sided half-step 1: %v", err)
	}

	// Half-step 2 (Responder -> Initiator, epoch 2): completes 1-RTT by rotating responder's DH + ML-KEM keys.
	f2, err := sessR.Seal(1, FrameKindData, []byte("POST_1RTT_PCS_SECRET_R2I"))
	if err != nil {
		t.Fatal(err)
	}
	dec2, err := sessI.Open(f2)
	if err != nil || dec2.Epoch != 2 || string(dec2.Payload) != "POST_1RTT_PCS_SECRET_R2I" {
		t.Fatalf("Initiator Open(f2) failed: dec=%+v err=%v", dec2, err)
	}

	// Adversary lacks initiator's fresh private key from f1 and responder's fresh private key from f2;
	// verify f2 cannot be decrypted with any pre-1-RTT key material.
	rHdrLen2 := int(binary.BigEndian.Uint16(f2[14:16]))
	aad2 := f2[:FrameHeaderBytes+rHdrLen2]
	sealed2 := f2[FrameHeaderBytes+rHdrLen2:]
	n2 := frameNonce(2, dec2.Epoch, 0)
	for _, cand := range [][32]byte{stolenRoot, advRoot1, advChain1} {
		mk, _, _ := advanceChain(cand, 2, dec2.Epoch, 0)
		if _, err := e2ee.OpenAEAD(mk[:], n2[:], sealed2, aad2); err == nil {
			t.Fatalf("A5 1-RTT PCS violation: adversary decrypted responder half-step 2 frame")
		}
	}

	// Subsequent Initiator -> Responder step (epoch 3) now encapsulates to responder's fresh rotated keys.
	f3, err := sessI.Seal(1, FrameKindData, []byte("POST_1RTT_PCS_SECRET_I2R"))
	if err != nil {
		t.Fatal(err)
	}
	dec3, err := sessR.Open(f3)
	if err != nil || dec3.Epoch != 3 || string(dec3.Payload) != "POST_1RTT_PCS_SECRET_I2R" {
		t.Fatalf("Responder Open(f3) failed: dec=%+v err=%v", dec3, err)
	}

	// Adversary attempts to apply stolen responder DH+KEM keys to f3's transition header -> must fail.
	rHdrLen3 := int(binary.BigEndian.Uint16(f3[14:16]))
	peerDH3, kemCT3, _, err := parseRatchetHeader(f3[FrameHeaderBytes : FrameHeaderBytes+rHdrLen3])
	if err != nil {
		t.Fatal(err)
	}
	wrongDH3, err := stolenRespDH.ECDH(peerDH3)
	if err != nil {
		t.Fatal(err)
	}
	wrongSS3, err := stolenRespKEM.Decapsulate(kemCT3)
	if err != nil {
		t.Fatal(err)
	}
	for _, baseRoot := range [][32]byte{stolenRoot, advRoot1} {
		_, wrongChain3, err := mixRootRatchet(baseRoot, wrongDH3, wrongSS3, dec3.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		wrongMK3, _, _ := advanceChain(wrongChain3, 1, dec3.Epoch, 0)
		n3 := frameNonce(1, dec3.Epoch, 0)
		if _, err := e2ee.OpenAEAD(wrongMK3[:], n3[:], f3[FrameHeaderBytes+rHdrLen3:], f3[:FrameHeaderBytes+rHdrLen3]); err == nil {
			t.Fatalf("A5 1-RTT PCS violation: stolen pre-ratchet responder keys decrypted post-1-RTT frame")
		}
	}
}

func TestBTPStaticIntroRefreshAcrossEpochsEPlus2(t *testing.T) {
	idI, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idR, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	pairSecret, err := PairStaticIntroSecret(idI, idR.Public())
	if err != nil {
		t.Fatal(err)
	}

	start := time.Unix(1796200000, 0)
	cur := start
	tbl := NewTagTable()
	tbl.nowFn = func() time.Time { return cur }

	if err := tbl.RegisterStaticEpochTag("peer-idle", pairSecret, DirHandshakeInitToResp, start); err != nil {
		t.Fatal(err)
	}

	// Responder sits idle >10 minutes (epoch E+2) with NO established session.
	cur = start.Add(2 * DemuxEpochDuration)
	ep2 := CurrentDemuxEpoch(cur)
	tagE2, err := DeriveHandshakeDemuxTag(pairSecret, DirHandshakeInitToResp, ep2, 0)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := tbl.Lookup(tagE2[:])
	if err != nil || peer != "peer-idle" {
		t.Fatalf("idle responder failed epoch E+2 intro lookup: peer=%q err=%v", peer, err)
	}
	// One-time consumption must still prevent replay.
	if _, err := tbl.Lookup(tagE2[:]); err != ErrUnknownDemuxTag {
		t.Fatalf("replayed E+2 intro tag must fail with ErrUnknownDemuxTag, got %v", err)
	}

	// Advancing to E+3 via explicit Refresh must NOT resurrect consumed tagE2.
	cur = start.Add(3 * DemuxEpochDuration)
	if err := tbl.Refresh(cur); err != nil {
		t.Fatal(err)
	}
	if _, err := tbl.Lookup(tagE2[:]); err != ErrUnknownDemuxTag {
		t.Fatalf("consumed E+2 intro tag was resurrected after Refresh: got %v", err)
	}

	// Expired epoch E tag must have been evicted.
	ep0 := CurrentDemuxEpoch(start)
	tagE0, err := DeriveHandshakeDemuxTag(pairSecret, DirHandshakeInitToResp, ep0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tbl.Lookup(tagE0[:]); err != ErrUnknownDemuxTag {
		t.Fatalf("expired epoch E intro tag should be evicted, got %v", err)
	}

	// Fresh epoch E+4 via explicit Refresh resolves cleanly.
	cur = start.Add(4 * DemuxEpochDuration)
	if err := tbl.Refresh(cur); err != nil {
		t.Fatal(err)
	}
	ep4 := CurrentDemuxEpoch(cur)
	tagE4, err := DeriveHandshakeDemuxTag(pairSecret, DirHandshakeInitToResp, ep4, IntroSlotBlockSize)
	if err != nil {
		t.Fatal(err)
	}
	if peer, err := tbl.Lookup(tagE4[:]); err != nil || peer != "peer-idle" {
		t.Fatalf("epoch E+4 intro lookup failed after Refresh: peer=%q err=%v", peer, err)
	}
}

func TestBTPIntroRandomSlotUniquenessInSameEpoch(t *testing.T) {
	idI, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idR, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	pairSecret, err := PairStaticIntroSecret(idI, idR.Public())
	if err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1796203000, 0)
	ep := CurrentDemuxEpoch(now)
	tbl := NewTagTable()
	tbl.nowFn = func() time.Time { return now }
	if err := tbl.RegisterStaticEpochTag("peer-multi", pairSecret, DirHandshakeInitToResp, now); err != nil {
		t.Fatal(err)
	}

	// Consume slot 0..3 first (simulating a prior endpoint that already used slot 0).
	for slot := uint32(0); slot < 4; slot++ {
		tag, err := DeriveHandshakeDemuxTag(pairSecret, DirHandshakeInitToResp, ep, slot)
		if err != nil {
			t.Fatal(err)
		}
		if peer, err := tbl.Lookup(tag[:]); err != nil || peer != "peer-multi" {
			t.Fatalf("initial slot %d lookup failed: peer=%q err=%v", slot, peer, err)
		}
	}

	// Two fresh endpoint instances in the same 5-minute epoch select randomized starting slot blocks.
	start1, err := randomIntroSlotStartAt(now)
	if err != nil {
		t.Fatal(err)
	}
	start2, err := randomIntroSlotStartAt(now)
	if err != nil {
		t.Fatal(err)
	}
	if start1 == 0 || start2 == 0 {
		t.Fatalf("RandomIntroSlotStart must be non-zero-biased: start1=%d start2=%d", start1, start2)
	}
	if start1 == start2 {
		t.Fatalf("two fresh intro sequences in the same epoch collided on start slot %d", start1)
	}
	if start1%IntroSlotBlockSize != 0 || start2%IntroSlotBlockSize != 0 {
		t.Fatalf("start slots not block-aligned: start1=%d start2=%d", start1, start2)
	}

	seenTags := make(map[DemuxTag]struct{})
	for _, start := range []uint32{start1, start2} {
		for offset := uint32(0); offset < 4; offset++ {
			tag, err := DeriveHandshakeDemuxTag(pairSecret, DirHandshakeInitToResp, ep, start+offset)
			if err != nil {
				t.Fatal(err)
			}
			if _, dup := seenTags[tag]; dup {
				t.Fatalf("duplicate intro tag produced across fresh sequences")
			}
			seenTags[tag] = struct{}{}
			peer, err := tbl.Lookup(tag[:])
			if err != nil || peer != "peer-multi" {
				t.Fatalf("responder failed to resolve fresh intro slot %d: peer=%q err=%v", start+offset, peer, err)
			}
		}
	}
}

func TestSaveIdentityDoesNotChmodExistingParentDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory mode bits not applicable on Windows")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	id, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	if err := SaveIdentity(filepath.Join(dir, "peer.key"), id); err != nil {
		t.Fatalf("SaveIdentity into existing 0755 dir failed: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("existing parent dir mode was altered: got %o, want 0755", info.Mode().Perm())
	}

	// Newly created child directory should be created with 0700 while leaving existing parent 0755.
	subDir := filepath.Join(dir, "newkeys")
	if err := SaveIdentity(filepath.Join(subDir, "peer.key"), id); err != nil {
		t.Fatalf("SaveIdentity into new subdir failed: %v", err)
	}
	parentInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if parentInfo.Mode().Perm() != 0o755 {
		t.Fatalf("existing ancestor dir mode was altered: got %o, want 0755", parentInfo.Mode().Perm())
	}
	subInfo, err := os.Stat(subDir)
	if err != nil {
		t.Fatal(err)
	}
	if subInfo.Mode().Perm() != IdentityDirMode {
		t.Fatalf("newly created key dir mode = %o, want %o", subInfo.Mode().Perm(), IdentityDirMode)
	}
}

func TestSaveIdentityConcurrentSavesSafe(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "concurrent.key")
	idA, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idB, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(path, idA); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var saveSuccessMu sync.Mutex
	saveSuccesses := 0
	errCh := make(chan error, 64)
	for g := 0; g < 8; g++ {
		id := idA
		if g%2 == 1 {
			id = idB
		}
		wg.Add(1)
		go func(myID *PeerIdentity) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if err := SaveIdentity(path, myID); err != nil {
					if runtime.GOOS == "windows" && isSharingViolation(err) {
						// On Windows, concurrent os.Open readers omit FILE_SHARE_DELETE;
						// transient sharing conflicts beyond the retry budget must leave
						// the installed file uncorrupted.
					} else {
						errCh <- err
						return
					}
				} else {
					saveSuccessMu.Lock()
					saveSuccesses++
					saveSuccessMu.Unlock()
				}
				loaded, err := LoadIdentity(path)
				if err != nil {
					errCh <- err
					return
				}
				if !loaded.Public().Equal(idA.Public()) && !loaded.Public().Equal(idB.Public()) {
					errCh <- ErrInvalidIdentity
					return
				}
			}
		}(id)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent SaveIdentity/LoadIdentity error: %v", err)
	}
	if saveSuccesses == 0 {
		t.Fatalf("expected at least one concurrent SaveIdentity to succeed")
	}

	// After concurrent readers exit, replacement must always succeed cleanly.
	if err := SaveIdentity(path, idB); err != nil {
		t.Fatalf("final SaveIdentity failed: %v", err)
	}
	finalLoaded, err := LoadIdentity(path)
	if err != nil {
		t.Fatalf("final LoadIdentity failed: %v", err)
	}
	if !finalLoaded.Public().Equal(idB.Public()) {
		t.Fatalf("final identity mismatch after concurrent saves")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".p2p-id-") {
			t.Fatalf("leaked temporary identity file: %s", ent.Name())
		}
	}
}

func TestRatchetSkippedKeyRejectedAfterTwoReceiveTransitions(t *testing.T) {
	_, _, sessI, sessR, _, _ := mustPairSession(t)

	// Epoch 0: seal seq 0, 1, 2; deliver seq 2 first so seq 0 and seq 1 are cached in skipped.
	ep0Seq0, err := sessI.Seal(1, FrameKindData, []byte("ep0-seq0"))
	if err != nil {
		t.Fatal(err)
	}
	ep0Seq1, err := sessI.Seal(1, FrameKindData, []byte("ep0-seq1"))
	if err != nil {
		t.Fatal(err)
	}
	ep0Seq2, err := sessI.Seal(1, FrameKindData, []byte("ep0-seq2"))
	if err != nil {
		t.Fatal(err)
	}
	dec2, err := sessR.Open(ep0Seq2)
	if err != nil || string(dec2.Payload) != "ep0-seq2" {
		t.Fatalf("Open(ep0-seq2): dec=%+v err=%v", dec2, err)
	}

	// First receive transition: Initiator steps to epoch 1, Responder opens it (prevRecv.epoch == 0).
	sessI.ForcePCSRatchet()
	ep1Seq0, err := sessI.Seal(1, FrameKindData, []byte("ep1-seq0"))
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := sessR.Open(ep1Seq0); err != nil || dec.Epoch != 1 {
		t.Fatalf("Open(ep1-seq0): dec=%+v err=%v", dec, err)
	}

	// Late delivery within the retained prevRecv window (epoch 0) must still succeed.
	if dec, err := sessR.Open(ep0Seq1); err != nil || dec.Epoch != 0 || dec.Seq != 1 || string(dec.Payload) != "ep0-seq1" {
		t.Fatalf("late delivery within prevRecv window failed: dec=%+v err=%v", dec, err)
	}

	// Complete a round-trip so Responder advances through a second receive transition
	// (recvEpoch=3, prevRecv.epoch=1; epoch 0 is now strictly older than prevRecv).
	respEp2, err := sessR.Seal(1, FrameKindData, []byte("resp-ep2"))
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := sessI.Open(respEp2); err != nil || dec.Epoch != 2 {
		t.Fatalf("Initiator Open(resp-ep2): dec=%+v err=%v", dec, err)
	}
	ep3Seq0, err := sessI.Seal(1, FrameKindData, []byte("ep3-seq0"))
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := sessR.Open(ep3Seq0); err != nil || dec.Epoch != 3 {
		t.Fatalf("Responder Open(ep3-seq0): dec=%+v err=%v", dec, err)
	}

	// Verify epoch-0 skipped key was pruned when prevRecv advanced past epoch 0.
	sessR.mu.Lock()
	_, stillCached := sessR.skipped[skippedKeyID{epoch: 0, seq: 0}]
	sessR.mu.Unlock()
	if stillCached {
		t.Fatalf("stale epoch-0 skipped key was not pruned after advancing past prevRecv window")
	}

	// Delayed epoch-0 seq 0 must be rejected with ErrEpochRollback.
	if _, err := sessR.Open(ep0Seq0); err != ErrEpochRollback {
		t.Fatalf("delayed ep0-seq0 after two receive transitions = %v, want ErrEpochRollback", err)
	}

	// Defense in depth: even if a stale entry existed in s.skipped, Open must
	// enforce the prevRecv epoch lower bound BEFORE consulting s.skipped.
	sessR.mu.Lock()
	sessR.skipped[skippedKeyID{epoch: 0, seq: 0}] = [32]byte{0x42}
	sessR.mu.Unlock()
	if _, err := sessR.Open(ep0Seq0); err != ErrEpochRollback {
		t.Fatalf("stale skipped entry bypassed prevRecv epoch lower bound: got %v, want ErrEpochRollback", err)
	}
}

func TestRatchetRepeatedForcePCSWhilePendingUnconfirmed(t *testing.T) {
	_, _, sessI, sessR, _, _ := mustPairSession(t)

	// Epoch 0 warm-up.
	f0, err := sessI.Seal(1, FrameKindData, []byte("ep0"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessR.Open(f0); err != nil {
		t.Fatal(err)
	}

	// Initiator steps to epoch 1; first transition frame is lost in transit.
	sessI.ForcePCSRatchet()
	lostEp1Seq0, err := sessI.Seal(1, FrameKindData, []byte("lost-ep1-seq0"))
	if err != nil {
		t.Fatal(err)
	}
	_ = lostEp1Seq0
	if !sessI.HasPendingTransition() {
		t.Fatalf("expected pending send transition after first step")
	}

	// Repeated ForcePCSRatchet before peer confirms epoch 1 must NOT replace
	// pendingSend; it must set deferredSendStep and keep re-attaching epoch 1.
	sessI.ForcePCSRatchet()
	sessI.ForcePCSRatchet()

	retransEp1Seq1, err := sessI.Seal(1, FrameKindData, []byte("retrans-ep1-seq1"))
	if err != nil {
		t.Fatal(err)
	}
	snap := sessI.SnapshotState()
	if snap.SendEpoch != 1 {
		t.Fatalf("SendEpoch jumped to %d while epoch 1 was unconfirmed, want 1", snap.SendEpoch)
	}
	if !sessI.HasPendingTransition() {
		t.Fatalf("pendingSend was prematurely cleared before peer confirmation")
	}
	sessI.mu.Lock()
	deferred := sessI.deferredSendStep
	sessI.mu.Unlock()
	if !deferred {
		t.Fatalf("expected deferredSendStep=true after repeated ForcePCSRatchet")
	}

	// Responder recovers cleanly from the retransmitted epoch-1 frame.
	dec1, err := sessR.Open(retransEp1Seq1)
	if err != nil || dec1.Epoch != 1 || dec1.Seq != 1 || string(dec1.Payload) != "retrans-ep1-seq1" {
		t.Fatalf("Responder failed to open retransmitted ep1-seq1: dec=%+v err=%v", dec1, err)
	}

	// Responder replies on epoch 2, confirming Initiator's epoch 1.
	respEp2, err := sessR.Seal(1, FrameKindData, []byte("resp-ep2"))
	if err != nil {
		t.Fatal(err)
	}
	dec2, err := sessI.Open(respEp2)
	if err != nil || dec2.Epoch != 2 || string(dec2.Payload) != "resp-ep2" {
		t.Fatalf("Initiator failed to open resp-ep2: dec=%+v err=%v", dec2, err)
	}
	if sessI.HasPendingTransition() {
		t.Fatalf("expected pendingSend cleared after peer confirmed epoch 2")
	}

	// Deferred step must now trigger automatically on Initiator's next Seal (epoch 3).
	ep3, err := sessI.Seal(1, FrameKindData, []byte("deferred-ep3"))
	if err != nil {
		t.Fatal(err)
	}
	dec3, err := sessR.Open(ep3)
	if err != nil || dec3.Epoch != 3 || string(dec3.Payload) != "deferred-ep3" {
		t.Fatalf("Responder failed to open deferred ep3: dec=%+v err=%v", dec3, err)
	}
}

func TestStreamCoalescerSerializesTickerAndFlush(t *testing.T) {
	inEmitA := make(chan struct{})
	releaseA := make(chan struct{})

	var mu sync.Mutex
	var emitted []string
	var onceA sync.Once

	c := NewStreamCoalescer(MinCoalesceWindow, false, func(b CoalescedBatch) error {
		s := string(b.Data)
		if s == "batch-A" {
			onceA.Do(func() { close(inEmitA) })
			<-releaseA
		}
		mu.Lock()
		emitted = append(emitted, s)
		mu.Unlock()
		return nil
	})
	c.Push([]byte("batch-A"))
	c.Start()

	// Wait until the ticker goroutine has detached batch-A and entered emitFn.
	select {
	case <-inEmitA:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for ticker emission of batch-A")
	}

	// Push must remain non-blocking while emitFn("batch-A") is still running.
	pushDone := make(chan struct{})
	go func() {
		c.Push([]byte("batch-B"))
		close(pushDone)
	}()
	select {
	case <-pushDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Push blocked while emitFn was in progress")
	}

	// Call Flush concurrently while ticker is paused inside emitFn("batch-A").
	flushDone := make(chan error, 1)
	go func() {
		flushDone <- c.Flush()
	}()

	// Give Flush a brief window; it must NOT overtake batch-A.
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	premature := len(emitted)
	mu.Unlock()
	if premature != 0 {
		t.Fatalf("Flush overtook in-flight ticker emission: emitted=%v", emitted)
	}

	close(releaseA)
	select {
	case err := <-flushDone:
		if err != nil {
			t.Fatalf("Flush returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Flush after releasing batch-A")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 2 || emitted[0] != "batch-A" || emitted[1] != "batch-B" {
		t.Fatalf("emitted order mismatch: got %v, want [batch-A batch-B]", emitted)
	}
}
