package p2pcrypto

import (
	"crypto/ecdh"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"

	"github.com/hauntedfail/geminus/internal/e2ee"
)

const (
	ratchetVersion uint8 = 1

	flagHasDH    uint8 = 1 << 0
	flagHasKEMCT uint8 = 1 << 1
	flagHasKEMEK uint8 = 1 << 2
	flagCover    uint8 = 1 << 3

	// ReplayWindowSize bounds out-of-order acceptance per epoch (matches Lean 4 model).
	ReplayWindowSize = 64
	// MaxSkippedKeys caps cached out-of-order message keys to prevent memory DoS.
	MaxSkippedKeys = 128
	// DefaultKEMRatchetInterval triggers a fresh X25519 + ML-KEM-768 PCS ratchet every N sent frames.
	DefaultKEMRatchetInterval = 16
)

var (
	ErrReplayDetected   = errors.New("p2pcrypto: replayed or below-window frame rejected")
	ErrRatchetAuthFail  = errors.New("p2pcrypto: ratchet frame authentication failed")
	ErrEpochRollback    = errors.New("p2pcrypto: ratchet epoch rollback rejected")
	ErrMalformedFrame   = errors.New("p2pcrypto: malformed ratchet frame")
	ErrNonBucketedFrame = errors.New("p2pcrypto: wire frame violates strict bucket padding")
)

// DecodedFrame is returned by Session.Open after AEAD verification, replay check,
// and padding removal.
type DecodedFrame struct {
	StreamClass uint8
	Kind        uint8
	Epoch       uint16
	KEMEpoch    uint16
	Seq         uint64
	Payload     []byte
}

type skippedKeyID struct {
	epoch uint16
	seq   uint64
}

// ReplayTracker enforces the monotonic replay-window invariant proven in Lean 4.
type ReplayTracker struct {
	windowSize  uint64
	initialized bool
	high        uint64
	seen        map[uint64]struct{}
}

func newReplayTracker(windowSize uint64) *ReplayTracker {
	return &ReplayTracker{
		windowSize: windowSize,
		seen:       make(map[uint64]struct{}),
	}
}

func (r *ReplayTracker) checkAndAccept(seq uint64) error {
	if !r.initialized {
		r.initialized = true
		r.high = seq
		r.seen[seq] = struct{}{}
		return nil
	}
	if _, dup := r.seen[seq]; dup {
		return ErrReplayDetected
	}
	if seq+r.windowSize < r.high {
		return ErrReplayDetected
	}
	if seq > r.high {
		r.high = seq
		if r.high > r.windowSize {
			floor := r.high - r.windowSize
			for s := range r.seen {
				if s < floor {
					delete(r.seen, s)
				}
			}
		}
	}
	r.seen[seq] = struct{}{}
	return nil
}

// Session implements a Signal-style Double Ratchet augmented with SPQR-aligned
// periodic ML-KEM-768 re-encapsulation for post-quantum PCS.
type Session struct {
	mu sync.Mutex

	sessionID   [32]byte
	isInitiator bool
	rootKey     [32]byte

	sendChainKey [32]byte
	recvChainKey [32]byte
	sendEpoch    uint16
	recvEpoch    uint16
	kemEpoch     uint16
	sendSeq      uint64
	recvNextSeq  uint64

	localDH      *ecdh.PrivateKey
	localKEM     *mlkem.DecapsulationKey768
	remoteDH     *ecdh.PublicKey
	remoteKEM    *mlkem.EncapsulationKey768
	needSendStep bool
	sentInEpoch  uint64
	kemInterval  uint64

	replay  map[uint16]*ReplayTracker
	skipped map[skippedKeyID][32]byte
}

// NewSession constructs a ratcheting Layer 2 session from Hybrid PQ Noise_IK keys.
func NewSession(keys *SessionKeys, isInitiator bool) *Session {
	s := &Session{
		sessionID:   keys.SessionID,
		isInitiator: isInitiator,
		rootKey:     keys.RootKey,
		localDH:     keys.LocalEphemDH,
		localKEM:    keys.LocalEphemKEM,
		remoteDH:    keys.RemoteEphemDH,
		remoteKEM:   keys.RemoteEphemKEM,
		kemInterval: DefaultKEMRatchetInterval,
		replay:      make(map[uint16]*ReplayTracker),
		skipped:     make(map[skippedKeyID][32]byte),
	}
	if isInitiator {
		s.sendChainKey = keys.InitSendChainKey
		s.recvChainKey = keys.RespSendChainKey
	} else {
		s.sendChainKey = keys.RespSendChainKey
		s.recvChainKey = keys.InitSendChainKey
	}
	return s
}

// ForcePCSRatchet schedules an immediate DH + ML-KEM-768 ratchet step on the next Seal.
func (s *Session) ForcePCSRatchet() {
	s.mu.Lock()
	s.needSendStep = true
	s.mu.Unlock()
}

// SessionID returns the 32-byte handshake transcript binding ID.
func (s *Session) SessionID() [32]byte {
	return s.sessionID
}

// StateSnapshot captures live symmetric ratchet keys at the current instant.
// Intended for A5 PFS/PCS adversarial verification tests.
type StateSnapshot struct {
	RootKey      [32]byte
	SendChainKey [32]byte
	RecvChainKey [32]byte
	SendEpoch    uint16
	RecvEpoch    uint16
	KEMEpoch     uint16
}

// SnapshotState returns a copy of current live chain/root keys (for A5 audit tests).
func (s *Session) SnapshotState() StateSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return StateSnapshot{
		RootKey:      s.rootKey,
		SendChainKey: s.sendChainKey,
		RecvChainKey: s.recvChainKey,
		SendEpoch:    s.sendEpoch,
		RecvEpoch:    s.recvEpoch,
		KEMEpoch:     s.kemEpoch,
	}
}

func advanceChain(chainKey [32]byte, dir byte, epoch uint16, seq uint64) (msgKey, nextChain [32]byte, err error) {
	var salt [11]byte
	salt[0] = dir
	binary.BigEndian.PutUint16(salt[1:3], epoch)
	binary.BigEndian.PutUint64(salt[3:11], seq)
	msgKey, err = hkdfKey32(chainKey[:], salt[:], "p2p-ratchet-v1:msg-key")
	if err != nil {
		return msgKey, nextChain, err
	}
	nextChain, err = hkdfKey32(chainKey[:], salt[:], "p2p-ratchet-v1:chain-next")
	return msgKey, nextChain, err
}

func mixRootRatchet(rootKey [32]byte, dhOut, kemSS []byte, epoch uint16) (newRoot, newChain [32]byte, err error) {
	ikm := make([]byte, 0, len(dhOut)+len(kemSS))
	ikm = append(ikm, dhOut...)
	ikm = append(ikm, kemSS...)
	defer Zeroize(ikm)

	var salt [34]byte
	copy(salt[:32], rootKey[:])
	binary.BigEndian.PutUint16(salt[32:34], epoch)

	newRoot, err = hkdfKey32(ikm, salt[:], "p2p-ratchet-v1:root-next")
	if err != nil {
		return newRoot, newChain, err
	}
	newChain, err = hkdfKey32(ikm, salt[:], "p2p-ratchet-v1:chain-init")
	return newRoot, newChain, err
}

func frameNonce(dir byte, epoch uint16, seq uint64) [12]byte {
	var n [12]byte
	n[0] = dir
	binary.BigEndian.PutUint16(n[2:4], epoch)
	binary.BigEndian.PutUint64(n[4:12], seq)
	return n
}

func (s *Session) sendDirByte() byte {
	if s.isInitiator {
		return 1
	}
	return 2
}

func (s *Session) recvDirByte() byte {
	if s.isInitiator {
		return 2
	}
	return 1
}

// Seal encrypts, authenticates, and strictly bucket-pads a Layer 2 frame.
func (s *Session) Seal(streamClass, kind uint8, payload []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var flags uint8
	if kind == FrameKindCover {
		flags |= flagCover
	}

	var ratchetHdr []byte
	if (s.needSendStep || (s.kemInterval > 0 && s.sentInEpoch >= s.kemInterval)) && s.remoteDH != nil && s.remoteKEM != nil {
		newDH, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		newKEM, err := mlkem.GenerateKey768()
		if err != nil {
			return nil, err
		}
		dhOut, err := newDH.ECDH(s.remoteDH)
		if err != nil {
			return nil, err
		}
		defer Zeroize(dhOut)
		kemSS, kemCT := s.remoteKEM.Encapsulate()
		defer Zeroize(kemSS)

		s.sendEpoch++
		s.kemEpoch++
		newRoot, newChain, err := mixRootRatchet(s.rootKey, dhOut, kemSS, s.sendEpoch)
		if err != nil {
			return nil, err
		}
		Zeroize(s.rootKey[:])
		Zeroize(s.sendChainKey[:])
		s.rootKey = newRoot
		s.sendChainKey = newChain
		s.localDH = newDH
		s.localKEM = newKEM
		s.sendSeq = 0
		s.sentInEpoch = 0
		s.needSendStep = false

		flags |= flagHasDH | flagHasKEMCT | flagHasKEMEK
		ratchetHdr = make([]byte, 0, x25519KeySize+mlkem768CTSize+mlkem768EKSize)
		ratchetHdr = append(ratchetHdr, newDH.PublicKey().Bytes()...)
		ratchetHdr = append(ratchetHdr, kemCT...)
		ratchetHdr = append(ratchetHdr, newKEM.EncapsulationKey().Bytes()...)
	}

	seq := s.sendSeq
	msgKey, nextChain, err := advanceChain(s.sendChainKey, s.sendDirByte(), s.sendEpoch, seq)
	if err != nil {
		return nil, err
	}
	Zeroize(s.sendChainKey[:])
	s.sendChainKey = nextChain
	s.sendSeq++
	s.sentInEpoch++
	defer Zeroize(msgKey[:])

	hdr := make([]byte, FrameHeaderBytes)
	hdr[0] = ratchetVersion
	hdr[1] = flags
	binary.BigEndian.PutUint16(hdr[2:4], s.sendEpoch)
	binary.BigEndian.PutUint16(hdr[4:6], s.kemEpoch)
	binary.BigEndian.PutUint64(hdr[6:14], seq)
	binary.BigEndian.PutUint16(hdr[14:16], uint16(len(ratchetHdr)))
	bind := sha256.New()
	bind.Write(s.sessionID[:])
	bind.Write(hdr[0:16])
	copy(hdr[16:24], bind.Sum(nil)[:8])

	aad := make([]byte, len(hdr)+len(ratchetHdr))
	copy(aad, hdr)
	copy(aad[len(hdr):], ratchetHdr)

	plain, err := packPaddedPlaintext(streamClass, kind, payload, len(ratchetHdr))
	if err != nil {
		return nil, err
	}
	defer Zeroize(plain)

	nonce := frameNonce(s.sendDirByte(), s.sendEpoch, seq)
	ct, err := e2ee.SealAEAD(msgKey[:], nonce[:], plain, aad)
	if err != nil {
		return nil, err
	}

	wire := make([]byte, len(aad)+len(ct))
	copy(wire, aad)
	copy(wire[len(aad):], ct)
	return wire, nil
}

// Open verifies bucket alignment, replay window, ratchet transition, and AEAD
// authenticity, returning the unpadded Layer 2 frame.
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

	if sk, ok := s.skipped[skippedKeyID{epoch: epoch, seq: seq}]; ok {
		nonce := frameNonce(s.recvDirByte(), epoch, seq)
		plain, err := e2ee.OpenAEAD(sk[:], nonce[:], sealed, aad)
		if err != nil {
			return nil, ErrRatchetAuthFail
		}
		defer Zeroize(plain)
		Zeroize(sk[:])
		delete(s.skipped, skippedKeyID{epoch: epoch, seq: seq})
		return s.finishOpen(epoch, kemEpoch, seq, plain)
	}

	if epoch < s.recvEpoch {
		return nil, ErrEpochRollback
	}

	candRoot := s.rootKey
	candRecvChain := s.recvChainKey
	candRecvNextSeq := s.recvNextSeq
	candRemoteDH := s.remoteDH
	candRemoteKEM := s.remoteKEM
	candEpoch := s.recvEpoch
	ratchetAdvanced := false

	if epoch > s.recvEpoch {
		if flags&(flagHasDH|flagHasKEMCT|flagHasKEMEK) != (flagHasDH | flagHasKEMCT | flagHasKEMEK) {
			return nil, ErrMalformedFrame
		}
		wantRHdr := x25519KeySize + mlkem768CTSize + mlkem768EKSize
		if rHdrLen != wantRHdr || s.localDH == nil || s.localKEM == nil {
			return nil, ErrMalformedFrame
		}
		rHdr := wire[FrameHeaderBytes : FrameHeaderBytes+rHdrLen]
		peerDH, err := ecdh.X25519().NewPublicKey(rHdr[:x25519KeySize])
		if err != nil {
			return nil, ErrRatchetAuthFail
		}
		kemCT := rHdr[x25519KeySize : x25519KeySize+mlkem768CTSize]
		peerKEM, err := mlkem.NewEncapsulationKey768(rHdr[x25519KeySize+mlkem768CTSize:])
		if err != nil {
			return nil, ErrRatchetAuthFail
		}
		dhOut, err := s.localDH.ECDH(peerDH)
		if err != nil {
			return nil, ErrRatchetAuthFail
		}
		defer Zeroize(dhOut)
		kemSS, err := s.localKEM.Decapsulate(kemCT)
		if err != nil {
			return nil, ErrRatchetAuthFail
		}
		defer Zeroize(kemSS)

		candRoot, candRecvChain, err = mixRootRatchet(s.rootKey, dhOut, kemSS, epoch)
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
		for k, v := range newSkipped {
			Zeroize(v[:])
			delete(newSkipped, k)
		}
		return nil, ErrRatchetAuthFail
	}
	defer Zeroize(plain)

	rt := s.replay[candEpoch]
	if rt == nil {
		rt = newReplayTracker(ReplayWindowSize)
		s.replay[candEpoch] = rt
	}
	if err := rt.checkAndAccept(seq); err != nil {
		return nil, err
	}

	if ratchetAdvanced {
		Zeroize(s.rootKey[:])
		s.rootKey = candRoot
		s.recvEpoch = candEpoch
		s.kemEpoch = kemEpoch
		s.remoteDH = candRemoteDH
		s.remoteKEM = candRemoteKEM
		s.needSendStep = true
	}
	Zeroize(s.recvChainKey[:])
	s.recvChainKey = tempChain
	s.recvNextSeq = seq + 1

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
	return s.finishOpen(candEpoch, kemEpoch, seq, plain)
}

func (s *Session) finishOpen(epoch, kemEpoch uint16, seq uint64, plain []byte) (*DecodedFrame, error) {
	sc, kind, payload, err := unpackPaddedPlaintext(plain)
	if err != nil {
		return nil, err
	}
	return &DecodedFrame{
		StreamClass: sc,
		Kind:        kind,
		Epoch:       epoch,
		KEMEpoch:    kemEpoch,
		Seq:         seq,
		Payload:     payload,
	}, nil
}
