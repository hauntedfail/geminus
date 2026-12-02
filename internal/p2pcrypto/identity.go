// Package p2pcrypto implements the Layer 2 end-to-end cryptographic session,
// Hybrid PQ Noise_IK handshake (X25519 + ML-KEM-768), Signal-style Double
// Ratchet with epochal ML-KEM-768 re-encapsulation, strict bucket padding,
// LLM stream coalescing, and Briar/Bramble-style rotating ephemeral demux tags.
// Zero third-party dependencies: pure Go standard library plus internal/e2ee.
package p2pcrypto

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	// IdentityDirMode enforces owner-only access on key directories (IF-8).
	IdentityDirMode = 0o700
	// IdentityFileMode enforces owner-only read/write on private key files (IF-8).
	IdentityFileMode = 0o600
)

var (
	ErrInsecureFileMode = errors.New("p2pcrypto: private key file permissions too permissive")
	ErrInvalidIdentity  = errors.New("p2pcrypto: invalid peer identity material")
	ErrSamePeerPair     = errors.New("p2pcrypto: pairwise domain requires distinct peers")
)

// PeerPublic holds the pinned static public keys of one peer.
// No CA/PKI chain or shared group secret is ever used.
type PeerPublic struct {
	SignPub []byte `json:"sign_pub"`
	DHPub   []byte `json:"dh_pub"`
	KEMPub  []byte `json:"kem_pub"`
}

// PeerIdentity holds a local peer's private and public static keypairs.
type PeerIdentity struct {
	SignPriv ed25519.PrivateKey
	SignPub  ed25519.PublicKey
	DHPriv   *ecdh.PrivateKey
	DHPub    *ecdh.PublicKey
	KEMPriv  *mlkem.DecapsulationKey768
	KEMPub   *mlkem.EncapsulationKey768
}

// GenerateIdentity creates a fresh Ed25519 + X25519 + ML-KEM-768 peer identity.
func GenerateIdentity() (*PeerIdentity, error) {
	signPub, signPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("p2pcrypto: ed25519 keygen: %w", err)
	}
	dhPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("p2pcrypto: x25519 keygen: %w", err)
	}
	kemPriv, err := mlkem.GenerateKey768()
	if err != nil {
		return nil, fmt.Errorf("p2pcrypto: ml-kem-768 keygen: %w", err)
	}
	return &PeerIdentity{
		SignPriv: signPriv,
		SignPub:  signPub,
		DHPriv:   dhPriv,
		DHPub:    dhPriv.PublicKey(),
		KEMPriv:  kemPriv,
		KEMPub:   kemPriv.EncapsulationKey(),
	}, nil
}

// Public returns the pinned public key bundle for this identity.
func (id *PeerIdentity) Public() PeerPublic {
	return PeerPublic{
		SignPub: append([]byte(nil), id.SignPub...),
		DHPub:   append([]byte(nil), id.DHPub.Bytes()...),
		KEMPub:  append([]byte(nil), id.KEMPub.Bytes()...),
	}
}

// Fingerprint returns a 32-byte SHA-256 fingerprint over all three static public keys.
func (p PeerPublic) Fingerprint() [32]byte {
	h := sha256.New()
	h.Write([]byte("p2p-peer-fp-v1:"))
	h.Write(p.SignPub)
	h.Write(p.DHPub)
	h.Write(p.KEMPub)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// Validate checks key sizes and parses the X25519 and ML-KEM-768 public keys.
func (p PeerPublic) Validate() (*ecdh.PublicKey, *mlkem.EncapsulationKey768, error) {
	if len(p.SignPub) != ed25519.PublicKeySize {
		return nil, nil, ErrInvalidIdentity
	}
	dhPub, err := ecdh.X25519().NewPublicKey(p.DHPub)
	if err != nil {
		return nil, nil, ErrInvalidIdentity
	}
	kemPub, err := mlkem.NewEncapsulationKey768(p.KEMPub)
	if err != nil {
		return nil, nil, ErrInvalidIdentity
	}
	return dhPub, kemPub, nil
}

// Equal reports whether two PeerPublic bundles match identically.
func (p PeerPublic) Equal(other PeerPublic) bool {
	return bytes.Equal(p.SignPub, other.SignPub) &&
		bytes.Equal(p.DHPub, other.DHPub) &&
		bytes.Equal(p.KEMPub, other.KEMPub)
}

type storedIdentity struct {
	Version  int    `json:"version"`
	SignSeed string `json:"sign_seed"`
	DHPriv   string `json:"dh_priv"`
	KEMSeed  string `json:"kem_seed"`
}

// WritePrivateFileAtomic writes data to path with owner-only file protection
// (0600 on Unix; creation-time protected owner-only DACL on Windows). Missing
// parent directories are created with IdentityDirMode (0700); existing parent
// directories are left unmodified.
//
// Replacement semantics:
//   - On Unix, the staging file is synced, closed, and installed atomically
//     via os.Rename.
//   - On Windows, Go does not guarantee unconditional atomic replacement over
//     an open destination file because os.Open omits FILE_SHARE_DELETE. The
//     staging file is created with a protected owner-only security descriptor
//     before any bytes are written, synced, closed, and installed via
//     MoveFileExW (MOVEFILE_REPLACE_EXISTING) with bounded retry on transient
//     sharing conflicts. If a reader holds the destination open past the retry
//     budget, the staging file is removed, the existing destination remains
//     intact, and the error is returned.
func WritePrivateFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, IdentityDirMode); err != nil {
		return fmt.Errorf("p2pcrypto: create key dir: %w", err)
	}
	f, err := createPrivateTempFile(dir, ".p2p-id-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("p2pcrypto: write private file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("p2pcrypto: sync private file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("p2pcrypto: close private file: %w", err)
	}
	if err := replacePrivateFile(tmp, path); err != nil {
		return err
	}
	renamed = true
	return nil
}

// ReadPrivateFileChecked opens path once, verifies on the open file handle
// that the target is a regular file owned by the current user with owner-only
// permissions/ACL (eliminating path-based TOCTOU races), and reads its
// contents from that same handle.
func ReadPrivateFileChecked(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("p2pcrypto: open private file: %w", err)
	}
	defer f.Close()

	if err := checkPrivateFileHandle(f); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("p2pcrypto: read private file: %w", err)
	}
	return raw, nil
}

// SaveIdentity persists a PeerIdentity with 0600 / creation-time owner-only
// ACL file protection via WritePrivateFileAtomic. Missing parent directories
// are created with 0700 mode; existing parent directories are left unmodified.
func SaveIdentity(path string, id *PeerIdentity) error {
	if id == nil || len(id.SignPriv) != ed25519.PrivateKeySize || id.DHPriv == nil || id.KEMPriv == nil {
		return ErrInvalidIdentity
	}
	rec := storedIdentity{
		Version:  1,
		SignSeed: base64.StdEncoding.EncodeToString(id.SignPriv.Seed()),
		DHPriv:   base64.StdEncoding.EncodeToString(id.DHPriv.Bytes()),
		KEMSeed:  base64.StdEncoding.EncodeToString(id.KEMPriv.Bytes()),
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("p2pcrypto: encode identity: %w", err)
	}
	defer Zeroize(data)

	return WritePrivateFileAtomic(path, data)
}

// LoadIdentity loads a PeerIdentity through ReadPrivateFileChecked and refuses
// non-regular files, files not owned by the current user, or files accessible
// to other principals.
func LoadIdentity(path string) (*PeerIdentity, error) {
	raw, err := ReadPrivateFileChecked(path)
	if err != nil {
		return nil, err
	}
	defer Zeroize(raw)

	var rec storedIdentity
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Version != 1 {
		return nil, ErrInvalidIdentity
	}
	signSeed, err := base64.StdEncoding.DecodeString(rec.SignSeed)
	if err != nil || len(signSeed) != ed25519.SeedSize {
		return nil, ErrInvalidIdentity
	}
	defer Zeroize(signSeed)
	dhRaw, err := base64.StdEncoding.DecodeString(rec.DHPriv)
	if err != nil {
		return nil, ErrInvalidIdentity
	}
	defer Zeroize(dhRaw)
	kemSeed, err := base64.StdEncoding.DecodeString(rec.KEMSeed)
	if err != nil {
		return nil, ErrInvalidIdentity
	}
	defer Zeroize(kemSeed)

	signPriv := ed25519.NewKeyFromSeed(signSeed)
	signPub := signPriv.Public().(ed25519.PublicKey)
	dhPriv, err := ecdh.X25519().NewPrivateKey(dhRaw)
	if err != nil {
		return nil, ErrInvalidIdentity
	}
	kemPriv, err := mlkem.NewDecapsulationKey768(kemSeed)
	if err != nil {
		return nil, ErrInvalidIdentity
	}
	return &PeerIdentity{
		SignPriv: signPriv,
		SignPub:  signPub,
		DHPriv:   dhPriv,
		DHPub:    dhPriv.PublicKey(),
		KEMPriv:  kemPriv,
		KEMPub:   kemPriv.EncapsulationKey(),
	}, nil
}

// PairDomain returns the canonical order-independent domain separator for two
// distinct peers, matching the Lean 4 `pairDomain` isolation theorem.
func PairDomain(pubA, pubB ed25519.PublicKey) ([]byte, error) {
	if len(pubA) != ed25519.PublicKeySize || len(pubB) != ed25519.PublicKeySize {
		return nil, ErrInvalidIdentity
	}
	cmp := bytes.Compare(pubA, pubB)
	if cmp == 0 {
		return nil, ErrSamePeerPair
	}
	h := sha256.New()
	h.Write([]byte("p2p-pair-domain-v1:"))
	if cmp < 0 {
		h.Write(pubA)
		h.Write(pubB)
	} else {
		h.Write(pubB)
		h.Write(pubA)
	}
	return h.Sum(nil), nil
}

// Zeroize overwrites sensitive byte slices in place.
func Zeroize(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
