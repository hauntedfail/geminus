package p2pcrypto

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/SIDECHANNEL1/geminus/internal/e2ee"
)

const (
	handshakeVersion uint8 = 1
	hsMsg1Type       uint8 = 1
	hsMsg2Type       uint8 = 2

	x25519KeySize  = 32
	mlkem768EKSize = mlkem.EncapsulationKeySize768
	mlkem768CTSize = mlkem.CiphertextSize768

	// msg1 plaintext: SignPub(32) + DHPub(32) + KEMPub(1184) + EphemKEMPub(1184) + Sign(64) = 2496 bytes.
	hsMsg1PlainLen = ed25519.PublicKeySize + x25519KeySize + mlkem768EKSize + mlkem768EKSize + ed25519.SignatureSize
	// msg2 plaintext: RespEphemKEMPub(1184) + Sign(64) = 1248 bytes.
	hsMsg2PlainLen = mlkem768EKSize + ed25519.SignatureSize
)

var (
	ErrHandshakeInvalid  = errors.New("p2pcrypto: invalid handshake message")
	ErrPeerUnauthorized  = errors.New("p2pcrypto: peer static identity not in allowlist")
	ErrHandshakeAuthFail = errors.New("p2pcrypto: handshake authentication failed")
)

// SessionKeys are the pairwise cryptographic keys derived from Hybrid PQ Noise_IK.
type SessionKeys struct {
	SessionID        [32]byte
	RootKey          [32]byte
	InitSendChainKey [32]byte
	RespSendChainKey [32]byte
	DemuxRoot        [32]byte
	RemoteEphemDH    *ecdh.PublicKey
	RemoteEphemKEM   *mlkem.EncapsulationKey768
	LocalEphemDH     *ecdh.PrivateKey
	LocalEphemKEM    *mlkem.DecapsulationKey768
}

// InitiatorHandshake holds ephemeral initiator state between msg1 and msg2.
type InitiatorHandshake struct {
	local     *PeerIdentity
	remote    PeerPublic
	remoteDH  *ecdh.PublicKey
	ephemDH   *ecdh.PrivateKey
	ephemKEM  *mlkem.DecapsulationKey768
	dhES      []byte
	ssS       []byte
	msg1Hash  [32]byte
	completed bool
}

func hkdfKey32(secret, salt []byte, info string) ([32]byte, error) {
	var out [32]byte
	k, err := hkdf.Key(sha256.New, secret, salt, info, 32)
	if err != nil {
		return out, err
	}
	copy(out[:], k)
	Zeroize(k)
	return out, nil
}

func hkdfNonce12(secret, salt []byte, info string) ([12]byte, error) {
	var out [12]byte
	k, err := hkdf.Key(sha256.New, secret, salt, info, 12)
	if err != nil {
		return out, err
	}
	copy(out[:], k)
	Zeroize(k)
	return out, nil
}

// NewInitiatorHandshake constructs Hybrid PQ Noise_IK msg1 (strictly bucket-padded
// to 4096 bytes) concealing the initiator's static identity from passive observers.
func NewInitiatorHandshake(local *PeerIdentity, remote PeerPublic) (*InitiatorHandshake, []byte, error) {
	if local == nil {
		return nil, nil, ErrInvalidIdentity
	}
	remoteDH, remoteKEM, err := remote.Validate()
	if err != nil {
		return nil, nil, err
	}
	ephemDH, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("p2pcrypto: ephem x25519: %w", err)
	}
	ephemKEM, err := mlkem.GenerateKey768()
	if err != nil {
		return nil, nil, fmt.Errorf("p2pcrypto: ephem ml-kem-768: %w", err)
	}

	dhES, err := ephemDH.ECDH(remoteDH)
	if err != nil {
		return nil, nil, fmt.Errorf("p2pcrypto: dh_es: %w", err)
	}
	ssS, ctS := remoteKEM.Encapsulate()

	ikm1 := make([]byte, 0, len(dhES)+len(ssS))
	ikm1 = append(ikm1, dhES...)
	ikm1 = append(ikm1, ssS...)
	defer Zeroize(ikm1)

	hdrLen := 4 + x25519KeySize + mlkem768CTSize
	targetWire := BucketSizeForWire(hdrLen + hsMsg1PlainLen + AEADTagBytes)
	padLen := targetWire - (hdrLen + hsMsg1PlainLen + AEADTagBytes)

	hdr := make([]byte, hdrLen)
	hdr[0] = handshakeVersion
	hdr[1] = hsMsg1Type
	binary.BigEndian.PutUint16(hdr[2:4], uint16(padLen))
	copy(hdr[4:4+x25519KeySize], ephemDH.PublicKey().Bytes())
	copy(hdr[4+x25519KeySize:], ctS)

	k1, err := hkdfKey32(ikm1, hdr, "p2p-pqnoise-ik-v1:msg1-key")
	if err != nil {
		return nil, nil, err
	}
	defer Zeroize(k1[:])
	n1, err := hkdfNonce12(ikm1, hdr, "p2p-pqnoise-ik-v1:msg1-nonce")
	if err != nil {
		return nil, nil, err
	}

	sigInput := sha256.New()
	sigInput.Write([]byte("p2p-pqnoise-ik-v1:init-sig:"))
	sigInput.Write(hdr)
	sigInput.Write(local.SignPub)
	sigInput.Write(local.DHPub.Bytes())
	sigInput.Write(local.KEMPub.Bytes())
	sigInput.Write(ephemKEM.EncapsulationKey().Bytes())
	sigInput.Write(remote.SignPub)
	initSig := ed25519.Sign(local.SignPriv, sigInput.Sum(nil))

	plain := make([]byte, hsMsg1PlainLen+padLen)
	off := 0
	off += copy(plain[off:], local.SignPub)
	off += copy(plain[off:], local.DHPub.Bytes())
	off += copy(plain[off:], local.KEMPub.Bytes())
	off += copy(plain[off:], ephemKEM.EncapsulationKey().Bytes())
	off += copy(plain[off:], initSig)
	if padLen > 0 {
		if _, err := rand.Read(plain[off:]); err != nil {
			return nil, nil, err
		}
	}
	defer Zeroize(plain)

	ct, err := e2ee.SealAEAD(k1[:], n1[:], plain, hdr)
	if err != nil {
		return nil, nil, err
	}
	msg1 := make([]byte, len(hdr)+len(ct))
	copy(msg1, hdr)
	copy(msg1[len(hdr):], ct)

	h := &InitiatorHandshake{
		local:    local,
		remote:   remote,
		remoteDH: remoteDH,
		ephemDH:  ephemDH,
		ephemKEM: ephemKEM,
		dhES:     dhES,
		ssS:      ssS,
		msg1Hash: sha256.Sum256(msg1),
	}
	return h, msg1, nil
}

// AcceptResponderHandshake verifies msg1 against the explicit pinned allowlist,
// performs ephemeral X25519 + ML-KEM-768 key agreement, and returns derived
// SessionKeys, the authenticated remote PeerPublic, and bucket-padded msg2.
func AcceptResponderHandshake(
	local *PeerIdentity,
	allowedPeers []PeerPublic,
	msg1 []byte,
) (*SessionKeys, PeerPublic, []byte, error) {
	hdrLen := 4 + x25519KeySize + mlkem768CTSize
	if local == nil || !IsValidBucket(len(msg1)) || len(msg1) < hdrLen+hsMsg1PlainLen+AEADTagBytes {
		return nil, PeerPublic{}, nil, ErrHandshakeInvalid
	}
	hdr := msg1[:hdrLen]
	if hdr[0] != handshakeVersion || hdr[1] != hsMsg1Type {
		return nil, PeerPublic{}, nil, ErrHandshakeInvalid
	}
	padLen := int(binary.BigEndian.Uint16(hdr[2:4]))
	if hdrLen+hsMsg1PlainLen+padLen+AEADTagBytes != len(msg1) {
		return nil, PeerPublic{}, nil, ErrHandshakeInvalid
	}

	initEphemDH, err := ecdh.X25519().NewPublicKey(hdr[4 : 4+x25519KeySize])
	if err != nil {
		return nil, PeerPublic{}, nil, ErrHandshakeInvalid
	}
	ctS := hdr[4+x25519KeySize:]
	ssS, err := local.KEMPriv.Decapsulate(ctS)
	if err != nil {
		return nil, PeerPublic{}, nil, ErrHandshakeAuthFail
	}
	defer Zeroize(ssS)
	dhES, err := local.DHPriv.ECDH(initEphemDH)
	if err != nil {
		return nil, PeerPublic{}, nil, ErrHandshakeAuthFail
	}
	defer Zeroize(dhES)

	ikm1 := make([]byte, 0, len(dhES)+len(ssS))
	ikm1 = append(ikm1, dhES...)
	ikm1 = append(ikm1, ssS...)
	defer Zeroize(ikm1)

	k1, err := hkdfKey32(ikm1, hdr, "p2p-pqnoise-ik-v1:msg1-key")
	if err != nil {
		return nil, PeerPublic{}, nil, err
	}
	defer Zeroize(k1[:])
	n1, err := hkdfNonce12(ikm1, hdr, "p2p-pqnoise-ik-v1:msg1-nonce")
	if err != nil {
		return nil, PeerPublic{}, nil, err
	}

	plain, err := e2ee.OpenAEAD(k1[:], n1[:], msg1[hdrLen:], hdr)
	if err != nil || len(plain) != hsMsg1PlainLen+padLen {
		return nil, PeerPublic{}, nil, ErrHandshakeAuthFail
	}
	defer Zeroize(plain)

	off := 0
	initSignPub := append([]byte(nil), plain[off:off+ed25519.PublicKeySize]...)
	off += ed25519.PublicKeySize
	initDHBytes := append([]byte(nil), plain[off:off+x25519KeySize]...)
	off += x25519KeySize
	initKEMBytes := append([]byte(nil), plain[off:off+mlkem768EKSize]...)
	off += mlkem768EKSize
	initEphemKEMBytes := plain[off : off+mlkem768EKSize]
	off += mlkem768EKSize
	initSig := plain[off : off+ed25519.SignatureSize]

	remote := PeerPublic{
		SignPub: initSignPub,
		DHPub:   initDHBytes,
		KEMPub:  initKEMBytes,
	}
	authorized := false
	for _, p := range allowedPeers {
		if p.Equal(remote) {
			authorized = true
			break
		}
	}
	if !authorized {
		return nil, PeerPublic{}, nil, ErrPeerUnauthorized
	}

	remoteDH, _, err := remote.Validate()
	if err != nil {
		return nil, PeerPublic{}, nil, ErrHandshakeAuthFail
	}
	initEphemKEM, err := mlkem.NewEncapsulationKey768(initEphemKEMBytes)
	if err != nil {
		return nil, PeerPublic{}, nil, ErrHandshakeAuthFail
	}

	sigInput := sha256.New()
	sigInput.Write([]byte("p2p-pqnoise-ik-v1:init-sig:"))
	sigInput.Write(hdr)
	sigInput.Write(remote.SignPub)
	sigInput.Write(remote.DHPub)
	sigInput.Write(remote.KEMPub)
	sigInput.Write(initEphemKEMBytes)
	sigInput.Write(local.SignPub)
	if !ed25519.Verify(remote.SignPub, sigInput.Sum(nil), initSig) {
		return nil, PeerPublic{}, nil, ErrHandshakeAuthFail
	}

	respEphemDH, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, PeerPublic{}, nil, err
	}
	respEphemKEM, err := mlkem.GenerateKey768()
	if err != nil {
		return nil, PeerPublic{}, nil, err
	}
	ssE, ctE := initEphemKEM.Encapsulate()
	defer Zeroize(ssE)

	dhEE, err := respEphemDH.ECDH(initEphemDH)
	if err != nil {
		return nil, PeerPublic{}, nil, err
	}
	defer Zeroize(dhEE)
	dhSE, err := respEphemDH.ECDH(remoteDH)
	if err != nil {
		return nil, PeerPublic{}, nil, err
	}
	defer Zeroize(dhSE)

	msg1Hash := sha256.Sum256(msg1)
	hdr2Len := 4 + x25519KeySize + mlkem768CTSize
	targetWire2 := BucketSizeForWire(hdr2Len + hsMsg2PlainLen + AEADTagBytes)
	padLen2 := targetWire2 - (hdr2Len + hsMsg2PlainLen + AEADTagBytes)

	hdr2 := make([]byte, hdr2Len)
	hdr2[0] = handshakeVersion
	hdr2[1] = hsMsg2Type
	binary.BigEndian.PutUint16(hdr2[2:4], uint16(padLen2))
	copy(hdr2[4:4+x25519KeySize], respEphemDH.PublicKey().Bytes())
	copy(hdr2[4+x25519KeySize:], ctE)

	ikmFinal := combineHandshakeIKM(dhES, dhEE, dhSE, ssS, ssE)
	defer Zeroize(ikmFinal)

	salt2 := sha256.New()
	salt2.Write(msg1Hash[:])
	salt2.Write(hdr2)
	tHash := salt2.Sum(nil)

	k2, err := hkdfKey32(ikmFinal, tHash, "p2p-pqnoise-ik-v1:msg2-key")
	if err != nil {
		return nil, PeerPublic{}, nil, err
	}
	defer Zeroize(k2[:])
	n2, err := hkdfNonce12(ikmFinal, tHash, "p2p-pqnoise-ik-v1:msg2-nonce")
	if err != nil {
		return nil, PeerPublic{}, nil, err
	}

	respSigIn := sha256.New()
	respSigIn.Write([]byte("p2p-pqnoise-ik-v1:resp-sig:"))
	respSigIn.Write(tHash)
	respSigIn.Write(respEphemKEM.EncapsulationKey().Bytes())
	respSigIn.Write(remote.SignPub)
	respSig := ed25519.Sign(local.SignPriv, respSigIn.Sum(nil))

	plain2 := make([]byte, hsMsg2PlainLen+padLen2)
	copy(plain2[0:mlkem768EKSize], respEphemKEM.EncapsulationKey().Bytes())
	copy(plain2[mlkem768EKSize:hsMsg2PlainLen], respSig)
	if padLen2 > 0 {
		if _, err := rand.Read(plain2[hsMsg2PlainLen:]); err != nil {
			return nil, PeerPublic{}, nil, err
		}
	}
	defer Zeroize(plain2)

	ct2, err := e2ee.SealAEAD(k2[:], n2[:], plain2, hdr2)
	if err != nil {
		return nil, PeerPublic{}, nil, err
	}
	msg2 := make([]byte, len(hdr2)+len(ct2))
	copy(msg2, hdr2)
	copy(msg2[len(hdr2):], ct2)

	keys, err := deriveSessionKeys(ikmFinal, msg1Hash[:], msg2)
	if err != nil {
		return nil, PeerPublic{}, nil, err
	}
	keys.RemoteEphemDH = initEphemDH
	keys.RemoteEphemKEM = initEphemKEM
	keys.LocalEphemDH = respEphemDH
	keys.LocalEphemKEM = respEphemKEM
	return keys, remote, msg2, nil
}

// Close marks the handshake completed and zeroizes any remaining ephemeral
// shared secrets. Safe to call multiple times.
func (h *InitiatorHandshake) Close() {
	if h == nil {
		return
	}
	h.completed = true
	Zeroize(h.dhES)
	Zeroize(h.ssS)
}

// Complete authenticates msg2, verifies the responder's Ed25519 transcript
// signature, and derives the matching pairwise SessionKeys. It always zeroizes
// the handshake state before returning.
func (h *InitiatorHandshake) Complete(msg2 []byte) (*SessionKeys, error) {
	defer h.Close()
	return h.TryComplete(msg2)
}

// TryComplete authenticates msg2 and derives pairwise SessionKeys without
// zeroizing handshake state on mismatch, allowing bounded skipping of stale
// pre-queued relay frames. Callers MUST always defer h.Close().
func (h *InitiatorHandshake) TryComplete(msg2 []byte) (*SessionKeys, error) {
	if h == nil || h.completed {
		return nil, ErrHandshakeInvalid
	}

	hdr2Len := 4 + x25519KeySize + mlkem768CTSize
	if !IsValidBucket(len(msg2)) || len(msg2) < hdr2Len+hsMsg2PlainLen+AEADTagBytes {
		return nil, ErrHandshakeInvalid
	}
	hdr2 := msg2[:hdr2Len]
	if hdr2[0] != handshakeVersion || hdr2[1] != hsMsg2Type {
		return nil, ErrHandshakeInvalid
	}
	padLen2 := int(binary.BigEndian.Uint16(hdr2[2:4]))
	if hdr2Len+hsMsg2PlainLen+padLen2+AEADTagBytes != len(msg2) {
		return nil, ErrHandshakeInvalid
	}

	respEphemDH, err := ecdh.X25519().NewPublicKey(hdr2[4 : 4+x25519KeySize])
	if err != nil {
		return nil, ErrHandshakeInvalid
	}
	ctE := hdr2[4+x25519KeySize:]
	ssE, err := h.ephemKEM.Decapsulate(ctE)
	if err != nil {
		return nil, ErrHandshakeAuthFail
	}
	defer Zeroize(ssE)

	dhEE, err := h.ephemDH.ECDH(respEphemDH)
	if err != nil {
		return nil, ErrHandshakeAuthFail
	}
	defer Zeroize(dhEE)
	dhSE, err := h.local.DHPriv.ECDH(respEphemDH)
	if err != nil {
		return nil, ErrHandshakeAuthFail
	}
	defer Zeroize(dhSE)

	ikmFinal := combineHandshakeIKM(h.dhES, dhEE, dhSE, h.ssS, ssE)
	defer Zeroize(ikmFinal)

	salt2 := sha256.New()
	salt2.Write(h.msg1Hash[:])
	salt2.Write(hdr2)
	tHash := salt2.Sum(nil)

	k2, err := hkdfKey32(ikmFinal, tHash, "p2p-pqnoise-ik-v1:msg2-key")
	if err != nil {
		return nil, err
	}
	defer Zeroize(k2[:])
	n2, err := hkdfNonce12(ikmFinal, tHash, "p2p-pqnoise-ik-v1:msg2-nonce")
	if err != nil {
		return nil, err
	}

	plain2, err := e2ee.OpenAEAD(k2[:], n2[:], msg2[hdr2Len:], hdr2)
	if err != nil || len(plain2) != hsMsg2PlainLen+padLen2 {
		return nil, ErrHandshakeAuthFail
	}
	defer Zeroize(plain2)

	respEphemKEMBytes := plain2[0:mlkem768EKSize]
	respSig := plain2[mlkem768EKSize:hsMsg2PlainLen]
	respEphemKEM, err := mlkem.NewEncapsulationKey768(respEphemKEMBytes)
	if err != nil {
		return nil, ErrHandshakeAuthFail
	}

	respSigIn := sha256.New()
	respSigIn.Write([]byte("p2p-pqnoise-ik-v1:resp-sig:"))
	respSigIn.Write(tHash)
	respSigIn.Write(respEphemKEMBytes)
	respSigIn.Write(h.local.SignPub)
	if !ed25519.Verify(h.remote.SignPub, respSigIn.Sum(nil), respSig) {
		return nil, ErrHandshakeAuthFail
	}

	keys, err := deriveSessionKeys(ikmFinal, h.msg1Hash[:], msg2)
	if err != nil {
		return nil, err
	}
	keys.RemoteEphemDH = respEphemDH
	keys.RemoteEphemKEM = respEphemKEM
	keys.LocalEphemDH = h.ephemDH
	keys.LocalEphemKEM = h.ephemKEM
	h.Close()
	return keys, nil
}

func combineHandshakeIKM(dhES, dhEE, dhSE, ssS, ssE []byte) []byte {
	out := make([]byte, 0, len(dhES)+len(dhEE)+len(dhSE)+len(ssS)+len(ssE))
	out = append(out, dhES...)
	out = append(out, dhEE...)
	out = append(out, dhSE...)
	out = append(out, ssS...)
	out = append(out, ssE...)
	return out
}

func deriveSessionKeys(ikm, msg1Hash, msg2 []byte) (*SessionKeys, error) {
	msg2Hash := sha256.Sum256(msg2)
	th := sha256.New()
	th.Write([]byte("p2p-pqnoise-ik-v1:transcript:"))
	th.Write(msg1Hash)
	th.Write(msg2Hash[:])
	transcript := th.Sum(nil)

	var sk SessionKeys
	copy(sk.SessionID[:], transcript)
	var err error
	if sk.RootKey, err = hkdfKey32(ikm, transcript, "p2p-pqnoise-ik-v1:root"); err != nil {
		return nil, err
	}
	if sk.InitSendChainKey, err = hkdfKey32(ikm, transcript, "p2p-pqnoise-ik-v1:c2s"); err != nil {
		return nil, err
	}
	if sk.RespSendChainKey, err = hkdfKey32(ikm, transcript, "p2p-pqnoise-ik-v1:s2c"); err != nil {
		return nil, err
	}
	if sk.DemuxRoot, err = hkdfKey32(ikm, transcript, "p2p-pqnoise-ik-v1:btp-demux"); err != nil {
		return nil, err
	}
	return &sk, nil
}
