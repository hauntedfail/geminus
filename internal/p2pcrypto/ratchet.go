package p2pcrypto

import (
	"crypto/ecdh"
	"crypto/mlkem"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"

	"github.com/SIDECHANNEL1/geminus/internal/e2ee"
)

const (
	ratchetVersion uint8 = 1

	flagHasDH    uint8 = 1 << 0
	flagHasKEMCT uint8 = 1 << 1
	flagHasKEMEK uint8 = 1 << 2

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
//
// Post-Compromise Security (PCS) healing model:
// A one-sided outgoing ratchet step replaces only the sender's root key and
// sending chain key, healing subsequent outbound frames (the sending direction
// only) against compromise of prior symmetric root/chain keys or of the
// sender's prior ephemeral private keys. The sender's receive chain is NOT
// replaced by that step: peer frames sealed before the peer performs its own
// ratchet step continue using the prior receive chain and remain exposed if
// that chain was compromised. Furthermore, if an adversary compromised the
// receiver's live X25519 + ML-KEM-768 private keys together with the root key,
// the adversary can still compute the shared secrets for the first half-step
// encapsulated to those compromised public keys. Full bidirectional PCS
// recovery (and recovery against full responder DH+KEM private-key compromise)
// therefore requires 1-RTT (two half-steps, one in each direction) so both
// peers rotate their DH + ML-KEM-768 keypairs and replace both send and
// receive chains.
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

	localDH          *ecdh.PrivateKey
	localKEM         *mlkem.DecapsulationKey768
	remoteDH         *ecdh.PublicKey
	remoteKEM        *mlkem.EncapsulationKey768
	needSendStep     bool
	deferredSendStep bool
	sentInEpoch      uint64
	kemInterval      uint64

	pendingSend *pendingSendTransition
	prevRecv    prevRecvWindow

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

// RatchetStats returns non-secret epoch and sequence counters for live session inspection.
func (s *Session) RatchetStats() (sendEpoch, recvEpoch, kemEpoch uint16, sendSeq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sendEpoch, s.recvEpoch, s.kemEpoch, s.sendSeq
}

// ForcePCSRatchet schedules a DH + ML-KEM-768 ratchet half-step on the next
// Seal (or defers it until any currently unconfirmed outgoing transition is
// confirmed by the peer). A single outgoing half-step heals only the sending
// direction against symmetric or sender-ephemeral compromise; bidirectional
// PCS recovery (and recovery from responder DH+KEM private-key compromise)
// requires 1-RTT (this step plus the peer's responding step).
func (s *Session) ForcePCSRatchet() {
	s.mu.Lock()
	if s.pendingSend != nil {
		s.deferredSendStep = true
	} else {
		s.needSendStep = true
	}
	s.mu.Unlock()
}

// HasPendingTransition reports whether the latest outgoing ratchet transition
// header is still being re-attached while awaiting peer epoch confirmation.
func (s *Session) HasPendingTransition() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingSend != nil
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
// Cover frames (FrameKindCover) are indistinguishable from data frames in the
// unencrypted outer header; frame kind is carried solely inside the AEAD-
// authenticated encrypted prefix.
func (s *Session) Seal(streamClass, kind uint8, payload []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	flags, frameKEMEpoch, ratchetHdr, err := s.prepareSendTransitionLocked()
	if err != nil {
		return nil, err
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
	binary.BigEndian.PutUint16(hdr[4:6], frameKEMEpoch)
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
