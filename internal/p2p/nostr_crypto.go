package p2p

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
)

// Minimal stdlib-only secp256k1 + BIP-340 Schnorr implementation used solely
// with fresh ephemeral throwaway keys to satisfy NIP-01 Nostr relay event
// admission. All peer authentication and Post-Quantum confidentiality remain
// in Layer 2 (Noise_IK + Double Ratchet) and Layer 3 (Ed25519 owner records).

var (
	secpP, _             = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEFFFFFC2F", 16)
	secpN, _             = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141", 16)
	secpGx, _            = new(big.Int).SetString("79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798", 16)
	secpGy, _            = new(big.Int).SetString("483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8", 16)
	secpSqrtExp          = new(big.Int).Rsh(new(big.Int).Add(secpP, big.NewInt(1)), 2) // (p+1)/4
	secpSeven            = big.NewInt(7)
	secpThree            = big.NewInt(3)
	secpTwo              = big.NewInt(2)
	secpOne              = big.NewInt(1)
	secpZero             = big.NewInt(0)
	errInvalidKey        = errors.New("p2p: invalid secp256k1 key")
	errInvalidNostrEvent = errors.New("p2p: invalid nostr event")
)

type secpPoint struct {
	x, y *big.Int
	inf  bool
}

func secpG() secpPoint {
	return secpPoint{x: new(big.Int).Set(secpGx), y: new(big.Int).Set(secpGy)}
}

func secpDouble(a secpPoint) secpPoint {
	if a.inf || a.y.Sign() == 0 {
		return secpPoint{inf: true}
	}
	// lambda = (3*x^2) / (2*y) mod p
	num := new(big.Int).Mul(a.x, a.x)
	num.Mod(num, secpP)
	num.Mul(num, secpThree)
	num.Mod(num, secpP)

	den := new(big.Int).Mul(secpTwo, a.y)
	den.Mod(den, secpP)
	denInv := new(big.Int).ModInverse(den, secpP)
	if denInv == nil {
		return secpPoint{inf: true}
	}
	lam := new(big.Int).Mul(num, denInv)
	lam.Mod(lam, secpP)

	xr := new(big.Int).Mul(lam, lam)
	xr.Sub(xr, new(big.Int).Mul(secpTwo, a.x))
	xr.Mod(xr, secpP)

	yr := new(big.Int).Sub(a.x, xr)
	yr.Mul(yr, lam)
	yr.Sub(yr, a.y)
	yr.Mod(yr, secpP)
	return secpPoint{x: xr, y: yr}
}

func secpAdd(a, b secpPoint) secpPoint {
	if a.inf {
		return b
	}
	if b.inf {
		return a
	}
	if a.x.Cmp(b.x) == 0 {
		if a.y.Cmp(b.y) == 0 {
			return secpDouble(a)
		}
		return secpPoint{inf: true}
	}
	num := new(big.Int).Sub(b.y, a.y)
	num.Mod(num, secpP)
	den := new(big.Int).Sub(b.x, a.x)
	den.Mod(den, secpP)
	denInv := new(big.Int).ModInverse(den, secpP)
	if denInv == nil {
		return secpPoint{inf: true}
	}
	lam := new(big.Int).Mul(num, denInv)
	lam.Mod(lam, secpP)

	xr := new(big.Int).Mul(lam, lam)
	xr.Sub(xr, a.x)
	xr.Sub(xr, b.x)
	xr.Mod(xr, secpP)

	yr := new(big.Int).Sub(a.x, xr)
	yr.Mul(yr, lam)
	yr.Sub(yr, a.y)
	yr.Mod(yr, secpP)
	return secpPoint{x: xr, y: yr}
}

func secpScalarMul(p secpPoint, k *big.Int) secpPoint {
	if p.inf || k.Sign() == 0 {
		return secpPoint{inf: true}
	}
	res := secpPoint{inf: true}
	cur := p
	for i := 0; i < k.BitLen(); i++ {
		if k.Bit(i) == 1 {
			res = secpAdd(res, cur)
		}
		cur = secpDouble(cur)
	}
	return res
}

func secpLiftX(x *big.Int) (secpPoint, bool) {
	if x.Sign() < 0 || x.Cmp(secpP) >= 0 {
		return secpPoint{inf: true}, false
	}
	c := new(big.Int).Exp(x, secpThree, secpP)
	c.Add(c, secpSeven)
	c.Mod(c, secpP)
	y := new(big.Int).Exp(c, secpSqrtExp, secpP)
	check := new(big.Int).Mul(y, y)
	check.Mod(check, secpP)
	if check.Cmp(c) != 0 {
		return secpPoint{inf: true}, false
	}
	if y.Bit(0) != 0 {
		y.Sub(secpP, y)
	}
	return secpPoint{x: new(big.Int).Set(x), y: y}, true
}

func bip340TaggedHash(tag string, parts ...[]byte) [32]byte {
	tagHash := sha256.Sum256([]byte(tag))
	h := sha256.New()
	h.Write(tagHash[:])
	h.Write(tagHash[:])
	for _, p := range parts {
		h.Write(p)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func pad32(n *big.Int) [32]byte {
	var out [32]byte
	b := n.Bytes()
	copy(out[32-len(b):], b)
	return out
}

func nostrGenerateKeypair() ([32]byte, [32]byte, error) {
	for {
		var priv [32]byte
		if _, err := rand.Read(priv[:]); err != nil {
			return [32]byte{}, [32]byte{}, err
		}
		d := new(big.Int).SetBytes(priv[:])
		if d.Cmp(secpOne) < 0 || d.Cmp(secpN) >= 0 {
			continue
		}
		pt := secpScalarMul(secpG(), d)
		if pt.inf {
			continue
		}
		return priv, pad32(pt.x), nil
	}
}

// nostrSchnorrSign produces a 64-byte BIP-340 Schnorr signature for msg using
// private scalar priv and 32-byte auxiliary randomness aux.
func nostrSchnorrSign(priv [32]byte, msg [32]byte, aux [32]byte) ([64]byte, error) {
	d0 := new(big.Int).SetBytes(priv[:])
	if d0.Cmp(secpOne) < 0 || d0.Cmp(secpN) >= 0 {
		return [64]byte{}, errInvalidKey
	}
	P := secpScalarMul(secpG(), d0)
	if P.inf {
		return [64]byte{}, errInvalidKey
	}
	d := new(big.Int).Set(d0)
	if P.y.Bit(0) != 0 {
		d.Sub(secpN, d)
	}
	px := pad32(P.x)
	dBytes := pad32(d)

	auxHash := bip340TaggedHash("BIP0340/aux", aux[:])
	var t [32]byte
	for i := 0; i < 32; i++ {
		t[i] = dBytes[i] ^ auxHash[i]
	}
	randHash := bip340TaggedHash("BIP0340/nonce", t[:], px[:], msg[:])
	k0 := new(big.Int).SetBytes(randHash[:])
	k0.Mod(k0, secpN)
	if k0.Sign() == 0 {
		return [64]byte{}, errors.New("p2p: zero schnorr nonce")
	}
	R := secpScalarMul(secpG(), k0)
	if R.inf {
		return [64]byte{}, errors.New("p2p: invalid schnorr nonce point")
	}
	k := new(big.Int).Set(k0)
	if R.y.Bit(0) != 0 {
		k.Sub(secpN, k)
	}
	rx := pad32(R.x)
	eHash := bip340TaggedHash("BIP0340/challenge", rx[:], px[:], msg[:])
	e := new(big.Int).SetBytes(eHash[:])
	e.Mod(e, secpN)

	s := new(big.Int).Mul(e, d)
	s.Add(s, k)
	s.Mod(s, secpN)
	sBytes := pad32(s)

	var sig [64]byte
	copy(sig[:32], rx[:])
	copy(sig[32:], sBytes[:])
	return sig, nil
}

// nostrSchnorrVerify checks a BIP-340 Schnorr signature against 32-byte x-only pubkey.
func nostrSchnorrVerify(pubX [32]byte, msg [32]byte, sig [64]byte) bool {
	P, ok := secpLiftX(new(big.Int).SetBytes(pubX[:]))
	if !ok {
		return false
	}
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if r.Cmp(secpP) >= 0 || s.Cmp(secpN) >= 0 {
		return false
	}
	eHash := bip340TaggedHash("BIP0340/challenge", sig[:32], pubX[:], msg[:])
	e := new(big.Int).SetBytes(eHash[:])
	e.Mod(e, secpN)

	sG := secpScalarMul(secpG(), s)
	negE := new(big.Int).Sub(secpN, e)
	negE.Mod(negE, secpN)
	negEP := secpScalarMul(P, negE)
	R := secpAdd(sG, negEP)
	if R.inf || R.y.Bit(0) != 0 || R.x.Cmp(r) != 0 {
		return false
	}
	return true
}

// nostrEvent represents a NIP-01 Nostr JSON event.
type nostrEvent struct {
	ID        string     `json:"id"`
	PubKey    string     `json:"pubkey"`
	CreatedAt int64      `json:"created_at"`
	Kind      int        `json:"kind"`
	Tags      [][]string `json:"tags"`
	Content   string     `json:"content"`
	Sig       string     `json:"sig"`
}

func nostrComputeEventID(pubHex string, createdAt int64, kind int, tags [][]string, content string) ([32]byte, error) {
	if tags == nil {
		tags = [][]string{}
	}
	arr := []any{0, pubHex, createdAt, kind, tags, content}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(arr); err != nil {
		return [32]byte{}, err
	}
	// Strip trailing newline added by json.Encoder.Encode.
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return sha256.Sum256(raw), nil
}

func nostrSignEphemeralEvent(kind int, tags [][]string, content string, now int64) (nostrEvent, error) {
	priv, pubX, err := nostrGenerateKeypair()
	if err != nil {
		return nostrEvent{}, err
	}
	pubHex := hex.EncodeToString(pubX[:])
	idBytes, err := nostrComputeEventID(pubHex, now, kind, tags, content)
	if err != nil {
		return nostrEvent{}, err
	}
	var aux [32]byte
	if _, err := rand.Read(aux[:]); err != nil {
		return nostrEvent{}, err
	}
	sigBytes, err := nostrSchnorrSign(priv, idBytes, aux)
	if err != nil {
		return nostrEvent{}, err
	}
	return nostrEvent{
		ID:        hex.EncodeToString(idBytes[:]),
		PubKey:    pubHex,
		CreatedAt: now,
		Kind:      kind,
		Tags:      tags,
		Content:   content,
		Sig:       hex.EncodeToString(sigBytes[:]),
	}, nil
}

func decodeLowerHexExact(s string, wantBytes int) ([]byte, error) {
	if len(s) != wantBytes*2 {
		return nil, fmt.Errorf("%w: unexpected hex length %d (want %d)", errInvalidNostrEvent, len(s), wantBytes*2)
	}
	raw, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid hex: %w", errInvalidNostrEvent, err)
	}
	if hex.EncodeToString(raw) != s {
		return nil, fmt.Errorf("%w: non-canonical hex case", errInvalidNostrEvent)
	}
	return raw, nil
}

// nostrVerifyEvent strictly verifies NIP-01 canonical lowercase hex fields,
// SHA-256 event ID commitment, and BIP-340 Schnorr signature validity.
func nostrVerifyEvent(ev nostrEvent) error {
	idRaw, err := decodeLowerHexExact(ev.ID, 32)
	if err != nil {
		return fmt.Errorf("p2p: nostr: event id: %w", err)
	}
	pubRaw, err := decodeLowerHexExact(ev.PubKey, 32)
	if err != nil {
		return fmt.Errorf("p2p: nostr: event pubkey: %w", err)
	}
	sigRaw, err := decodeLowerHexExact(ev.Sig, 64)
	if err != nil {
		return fmt.Errorf("p2p: nostr: event sig: %w", err)
	}
	computed, err := nostrComputeEventID(ev.PubKey, ev.CreatedAt, ev.Kind, ev.Tags, ev.Content)
	if err != nil {
		return fmt.Errorf("p2p: nostr: compute event id: %w", err)
	}
	if !bytes.Equal(computed[:], idRaw) {
		return fmt.Errorf("p2p: nostr: event id mismatch: %w", errInvalidNostrEvent)
	}
	var pub32 [32]byte
	var sig64 [64]byte
	copy(pub32[:], pubRaw)
	copy(sig64[:], sigRaw)
	if !nostrSchnorrVerify(pub32, computed, sig64) {
		return fmt.Errorf("p2p: nostr: invalid bip340 signature: %w", errInvalidNostrEvent)
	}
	return nil
}
