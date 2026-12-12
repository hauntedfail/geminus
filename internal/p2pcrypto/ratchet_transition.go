package p2pcrypto

import (
	"crypto/ecdh"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"

	"github.com/SIDECHANNEL1/geminus/internal/e2ee"
)

type pendingSendTransition struct {
	epoch        uint16
	kemEpoch     uint16
	ratchetHdr   []byte
	prevRoot     [32]byte
	prevLocalDH  *ecdh.PrivateKey
	prevLocalKEM *mlkem.DecapsulationKey768
}

type prevRecvWindow struct {
	valid    bool
	epoch    uint16
	chainKey [32]byte
	nextSeq  uint64
}

func maxEpoch(a, b uint16) uint16 {
	if a >= b {
		return a
	}
	return b
}

func (s *Session) clearPendingSendLocked() {
	if s.pendingSend == nil {
		return
	}
	Zeroize(s.pendingSend.prevRoot[:])
	s.pendingSend.prevLocalDH = nil
	s.pendingSend.prevLocalKEM = nil
	s.pendingSend.ratchetHdr = nil
	s.pendingSend = nil
	if s.deferredSendStep {
		s.needSendStep = true
		s.deferredSendStep = false
	}
}

// prepareSendTransitionLocked initiates a fresh X25519 + ML-KEM-768 ratchet step
// when scheduled and no outgoing transition is awaiting peer confirmation, or
// re-attaches the unacknowledged pending transition header so a lost or reordered
// UDP transition datagram never wedges the session.
//
// PCS healing note: a single outgoing half-step replaces only the sender's root
// and sending chain keys, healing the sending direction against symmetric-only
// or sender-ephemeral compromise. Peer frames sealed before the peer takes its
// own step still use the prior receive chain, and recovery from full responder
// DH+KEM private-key compromise also requires the peer's step — completing
// 1-RTT (two half-steps, one in each direction) for full bidirectional PCS.
func (s *Session) prepareSendTransitionLocked() (flags uint8, kemEpoch uint16, ratchetHdr []byte, err error) {
	if s.pendingSend != nil {
		if s.needSendStep {
			s.deferredSendStep = true
			s.needSendStep = false
		}
		return flagHasDH | flagHasKEMCT | flagHasKEMEK, s.pendingSend.kemEpoch, s.pendingSend.ratchetHdr, nil
	}
	canAutoStep := s.kemInterval > 0 && s.sentInEpoch >= s.kemInterval
	shouldStep := (s.needSendStep || canAutoStep) && s.remoteDH != nil && s.remoteKEM != nil
	if !shouldStep {
		return 0, s.kemEpoch, nil, nil
	}

	newDH, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return 0, 0, nil, err
	}
	newKEM, err := mlkem.GenerateKey768()
	if err != nil {
		return 0, 0, nil, err
	}
	dhOut, err := newDH.ECDH(s.remoteDH)
	if err != nil {
		return 0, 0, nil, err
	}
	defer Zeroize(dhOut)
	kemSS, kemCT := s.remoteKEM.Encapsulate()
	defer Zeroize(kemSS)

	nextEpoch := maxEpoch(s.sendEpoch, s.recvEpoch) + 1
	nextKEM := maxEpoch(s.kemEpoch, nextEpoch)
	newRoot, newChain, err := mixRootRatchet(s.rootKey, dhOut, kemSS, nextEpoch)
	if err != nil {
		return 0, 0, nil, err
	}

	prevRoot := s.rootKey
	prevLocalDH := s.localDH
	prevLocalKEM := s.localKEM
	s.clearPendingSendLocked()

	ratchetHdr = make([]byte, 0, x25519KeySize+mlkem768CTSize+mlkem768EKSize)
	ratchetHdr = append(ratchetHdr, newDH.PublicKey().Bytes()...)
	ratchetHdr = append(ratchetHdr, kemCT...)
	ratchetHdr = append(ratchetHdr, newKEM.EncapsulationKey().Bytes()...)

	s.pendingSend = &pendingSendTransition{
		epoch:        nextEpoch,
		kemEpoch:     nextKEM,
		ratchetHdr:   ratchetHdr,
		prevRoot:     prevRoot,
		prevLocalDH:  prevLocalDH,
		prevLocalKEM: prevLocalKEM,
	}

	Zeroize(s.rootKey[:])
	Zeroize(s.sendChainKey[:])
	s.rootKey = newRoot
	s.sendChainKey = newChain
	s.localDH = newDH
	s.localKEM = newKEM
	s.sendEpoch = nextEpoch
	s.kemEpoch = nextKEM
	s.sendSeq = 0
	s.sentInEpoch = 0
	s.needSendStep = false

	return flagHasDH | flagHasKEMCT | flagHasKEMEK, nextKEM, ratchetHdr, nil
}

func parseRatchetHeader(rHdr []byte) (*ecdh.PublicKey, []byte, *mlkem.EncapsulationKey768, error) {
	wantRHdr := x25519KeySize + mlkem768CTSize + mlkem768EKSize
	if len(rHdr) != wantRHdr {
		return nil, nil, nil, ErrMalformedFrame
	}
	peerDH, err := ecdh.X25519().NewPublicKey(rHdr[:x25519KeySize])
	if err != nil {
		return nil, nil, nil, ErrRatchetAuthFail
	}
	kemCT := rHdr[x25519KeySize : x25519KeySize+mlkem768CTSize]
	peerKEM, err := mlkem.NewEncapsulationKey768(rHdr[x25519KeySize+mlkem768CTSize:])
	if err != nil {
		return nil, nil, nil, ErrRatchetAuthFail
	}
	return peerDH, kemCT, peerKEM, nil
}

func (s *Session) storeSkippedLocked(newSkipped map[skippedKeyID][32]byte) {
	for id, k := range newSkipped {
		if len(s.skipped) >= MaxSkippedKeys {
			for oldID, oldK := range s.skipped {
				Zeroize(oldK[:])
				delete(s.skipped, oldID)
				break
			}
		}
		s.skipped[id] = k
	}
}

func (s *Session) pruneOldReceiveStateLocked() {
	if !s.prevRecv.valid {
		return
	}
	minKeep := s.prevRecv.epoch
	for id, k := range s.skipped {
		if id.epoch < minKeep {
			Zeroize(k[:])
			delete(s.skipped, id)
		}
	}
	for ep := range s.replay {
		if ep < minKeep {
			delete(s.replay, ep)
		}
	}
}

func (s *Session) openPrevEpochLocked(epoch, kemEpoch uint16, seq uint64, sealed, aad []byte) (*DecodedFrame, error) {
	if seq < s.prevRecv.nextSeq {
		return nil, ErrReplayDetected
	}
	if seq-s.prevRecv.nextSeq > ReplayWindowSize {
		return nil, ErrReplayDetected
	}

	tempChain := s.prevRecv.chainKey
	newSkipped := make(map[skippedKeyID][32]byte)
	var msgKey [32]byte
	for cur := s.prevRecv.nextSeq; cur <= seq; cur++ {
		mk, nc, err := advanceChain(tempChain, s.recvDirByte(), epoch, cur)
		if err != nil {
			zeroSkippedMap(newSkipped)
			return nil, ErrRatchetAuthFail
		}
		if cur < seq {
			newSkipped[skippedKeyID{epoch: epoch, seq: cur}] = mk
		} else {
			msgKey = mk
		}
		Zeroize(tempChain[:])
		tempChain = nc
	}
	defer Zeroize(msgKey[:])

	nonce := frameNonce(s.recvDirByte(), epoch, seq)
	plain, err := e2ee.OpenAEAD(msgKey[:], nonce[:], sealed, aad)
	if err != nil {
		zeroSkippedMap(newSkipped)
		return nil, ErrRatchetAuthFail
	}
	defer Zeroize(plain)

	rt := s.replay[epoch]
	if rt == nil {
		rt = newReplayTracker(ReplayWindowSize)
		s.replay[epoch] = rt
	}
	if err := rt.checkAndAccept(seq); err != nil {
		zeroSkippedMap(newSkipped)
		return nil, err
	}

	Zeroize(s.prevRecv.chainKey[:])
	s.prevRecv.chainKey = tempChain
	s.prevRecv.nextSeq = seq + 1
	s.storeSkippedLocked(newSkipped)
	return s.finishOpen(epoch, kemEpoch, seq, plain)
}

func zeroSkippedMap(m map[skippedKeyID][32]byte) {
	for k, v := range m {
		Zeroize(v[:])
		delete(m, k)
	}
}

// Open verifies bucket alignment, replay window, ratchet transition (including
// retransmitted transitions, reordered previous-epoch frames, and deterministic
// tie-breaking for simultaneous crossed ratchet steps), and AEAD authenticity,
// returning the unpadded Layer 2 frame.
func (s *Session) Open(wire []byte) (*DecodedFrame, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !IsValidBucket(len(wire)) {
		return nil, ErrNonBucketedFrame
	}
	if len(wire) < FrameHeaderBytes+PlainPrefixBytes+AEADTagBytes {
		return nil, ErrMalformedFrame
	}
	hdr := wire[:FrameHeaderBytes]
	if hdr[0] != ratchetVersion {
		return nil, ErrMalformedFrame
	}
	flags := hdr[1]
	epoch := binary.BigEndian.Uint16(hdr[2:4])
	kemEpoch := binary.BigEndian.Uint16(hdr[4:6])
	seq := binary.BigEndian.Uint64(hdr[6:14])
	rHdrLen := int(binary.BigEndian.Uint16(hdr[14:16]))

	if FrameHeaderBytes+rHdrLen+PlainPrefixBytes+AEADTagBytes > len(wire) {
		return nil, ErrMalformedFrame
	}
	aad := wire[:FrameHeaderBytes+rHdrLen]
	sealed := wire[FrameHeaderBytes+rHdrLen:]

	bind := sha256.New()
	bind.Write(s.sessionID[:])
	bind.Write(hdr[0:16])
	wantBind := bind.Sum(nil)[:8]
	var diff byte
	for i := 0; i < 8; i++ {
		diff |= hdr[16+i] ^ wantBind[i]
	}
	if diff != 0 {
		return nil, ErrRatchetAuthFail
	}

	if epoch < s.recvEpoch {
		if !s.prevRecv.valid || epoch != s.prevRecv.epoch {
			return nil, ErrEpochRollback
		}
	}

	if sk, ok := s.skipped[skippedKeyID{epoch: epoch, seq: seq}]; ok {
		nonce := frameNonce(s.recvDirByte(), epoch, seq)
		plain, err := e2ee.OpenAEAD(sk[:], nonce[:], sealed, aad)
		if err != nil {
			return nil, ErrRatchetAuthFail
		}
		defer Zeroize(plain)
		if rt := s.replay[epoch]; rt != nil {
			if err := rt.checkAndAccept(seq); err != nil {
				return nil, err
			}
		}
		Zeroize(sk[:])
		delete(s.skipped, skippedKeyID{epoch: epoch, seq: seq})
		return s.finishOpen(epoch, kemEpoch, seq, plain)
	}

	if epoch < s.recvEpoch {
		return s.openPrevEpochLocked(epoch, kemEpoch, seq, sealed, aad)
	}

	candRoot := s.rootKey
	candRecvChain := s.recvChainKey
	candRecvNextSeq := s.recvNextSeq
	candRemoteDH := s.remoteDH
	candRemoteKEM := s.remoteKEM
	candEpoch := s.recvEpoch
	ratchetAdvanced := false
	isCrossed := false

	if epoch > s.recvEpoch {
		if flags&(flagHasDH|flagHasKEMCT|flagHasKEMEK) != (flagHasDH | flagHasKEMCT | flagHasKEMEK) {
			return nil, ErrMalformedFrame
		}
		peerDH, kemCT, peerKEM, err := parseRatchetHeader(wire[FrameHeaderBytes : FrameHeaderBytes+rHdrLen])
		if err != nil {
			return nil, err
		}

		baseRoot := s.rootKey
		useDH := s.localDH
		useKEM := s.localKEM
		if s.pendingSend != nil && epoch == s.pendingSend.epoch {
			isCrossed = true
			baseRoot = s.pendingSend.prevRoot
			useDH = s.pendingSend.prevLocalDH
			useKEM = s.pendingSend.prevLocalKEM
		}
		if useDH == nil || useKEM == nil {
			return nil, ErrMalformedFrame
		}

		dhOut, err := useDH.ECDH(peerDH)
		if err != nil {
			return nil, ErrRatchetAuthFail
		}
		defer Zeroize(dhOut)
		kemSS, err := useKEM.Decapsulate(kemCT)
		if err != nil {
			return nil, ErrRatchetAuthFail
		}
		defer Zeroize(kemSS)

		candRoot, candRecvChain, err = mixRootRatchet(baseRoot, dhOut, kemSS, epoch)
		if err != nil {
			return nil, ErrRatchetAuthFail
		}
		candRecvNextSeq = 0
		candRemoteDH = peerDH
		candRemoteKEM = peerKEM
		candEpoch = epoch
		ratchetAdvanced = true
	}

	if seq < candRecvNextSeq {
		return nil, ErrReplayDetected
	}
	if seq-candRecvNextSeq > ReplayWindowSize {
		return nil, ErrReplayDetected
	}

	tempChain := candRecvChain
	newSkipped := make(map[skippedKeyID][32]byte)
	var msgKey [32]byte
	for cur := candRecvNextSeq; cur <= seq; cur++ {
		mk, nc, err := advanceChain(tempChain, s.recvDirByte(), candEpoch, cur)
		if err != nil {
			zeroSkippedMap(newSkipped)
			return nil, ErrRatchetAuthFail
		}
		if cur < seq {
			newSkipped[skippedKeyID{epoch: candEpoch, seq: cur}] = mk
		} else {
			msgKey = mk
		}
		Zeroize(tempChain[:])
		tempChain = nc
	}
	defer Zeroize(msgKey[:])

	nonce := frameNonce(s.recvDirByte(), candEpoch, seq)
	plain, err := e2ee.OpenAEAD(msgKey[:], nonce[:], sealed, aad)
	if err != nil {
		zeroSkippedMap(newSkipped)
		return nil, ErrRatchetAuthFail
	}
	defer Zeroize(plain)

	rt := s.replay[candEpoch]
	if rt == nil {
		rt = newReplayTracker(ReplayWindowSize)
		s.replay[candEpoch] = rt
	}
	if err := rt.checkAndAccept(seq); err != nil {
		zeroSkippedMap(newSkipped)
		return nil, err
	}

	if ratchetAdvanced {
		Zeroize(s.prevRecv.chainKey[:])
		s.prevRecv = prevRecvWindow{
			valid:    true,
			epoch:    s.recvEpoch,
			chainKey: s.recvChainKey,
			nextSeq:  s.recvNextSeq,
		}

		if isCrossed {
			if s.isInitiator {
				// Deterministic tie-breaker: Initiator's branch wins. Keep
				// Initiator's rootKey, localDH/KEM, and pendingSend until
				// Responder advances to epoch+1 on top of this branch.
				s.remoteDH = candRemoteDH
				s.remoteKEM = candRemoteKEM
				Zeroize(candRoot[:])
			} else {
				// Responder yields to Initiator's winning branch and immediately
				// schedules its next step built on Initiator's root and keys.
				Zeroize(s.rootKey[:])
				s.rootKey = candRoot
				s.remoteDH = candRemoteDH
				s.remoteKEM = candRemoteKEM
				s.clearPendingSendLocked()
				s.needSendStep = true
			}
		} else {
			if s.pendingSend != nil && candEpoch > s.pendingSend.epoch {
				s.clearPendingSendLocked()
			}
			Zeroize(s.rootKey[:])
			s.rootKey = candRoot
			s.remoteDH = candRemoteDH
			s.remoteKEM = candRemoteKEM
			s.needSendStep = true
		}
		s.recvEpoch = candEpoch
		if kemEpoch > s.kemEpoch {
			s.kemEpoch = kemEpoch
		}
		s.pruneOldReceiveStateLocked()
	}

	Zeroize(s.recvChainKey[:])
	s.recvChainKey = tempChain
	s.recvNextSeq = seq + 1
	s.storeSkippedLocked(newSkipped)
	return s.finishOpen(candEpoch, kemEpoch, seq, plain)
}
