package p2pwire

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/SIDECHANNEL1/geminus/internal/e2ee"
)

const (
	storeDirMode  = 0o700
	storeFileMode = 0o600
)

var (
	ErrStorePermission = errors.New("p2pwire: local session store file permissions too permissive")
	ErrStoreCorrupt    = errors.New("p2pwire: encrypted local store authentication failed")
)

// LocalStore persists bridge-owned P2P conversation transcripts encrypted at
// rest with RFC 8439 ChaCha20-Poly1305 under strict 0700/0600 permissions (IF-8).
// Plaintext secrets and prompts never touch disk or error messages.
type LocalStore struct {
	mu      sync.Mutex
	dir     string
	key     [e2ee.KeySize]byte
	writeFn func(f *os.File, b []byte) (int, error)
}

// OpenLocalStore creates or opens an encrypted profile-scoped store directory.
func OpenLocalStore(dir string, key []byte) (*LocalStore, error) {
	if len(key) != e2ee.KeySize {
		return nil, e2ee.ErrInvalidKey
	}
	if err := os.MkdirAll(dir, storeDirMode); err != nil {
		return nil, fmt.Errorf("p2pwire: create store dir: %w", err)
	}
	if err := os.Chmod(dir, storeDirMode); err != nil {
		return nil, fmt.Errorf("p2pwire: chmod store dir: %w", err)
	}
	s := &LocalStore{dir: dir}
	copy(s.key[:], key)
	return s, nil
}

func (s *LocalStore) sessionFile(sessionID string) (string, string, error) {
	clean := strings.TrimSpace(sessionID)
	if clean == "" || strings.ContainsAny(clean, `/\..`) {
		return "", "", ErrInvalidEnvelope
	}
	return clean, filepath.Join(s.dir, clean+".enc.jsonl"), nil
}

type encryptedLine struct {
	N string `json:"n"`
	C string `json:"c"`
}

// Append encrypts and appends one JSON record for sessionID with 0600 permissions.
func (s *LocalStore) Append(sessionID string, record any) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	cleanID, path, err := s.sessionFile(sessionID)
	if err != nil {
		return err
	}
	plain, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("p2pwire: encode record: %w", err)
	}
	defer func() {
		for i := range plain {
			plain[i] = 0
		}
	}()

	var nonce [e2ee.NonceSize]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	aad := []byte("p2p-store-v1:" + cleanID)
	ct, err := e2ee.SealAEAD(s.key[:], nonce[:], plain, aad)
	if err != nil {
		return err
	}
	lineBytes, err := json.Marshal(encryptedLine{
		N: base64.StdEncoding.EncodeToString(nonce[:]),
		C: base64.StdEncoding.EncodeToString(ct),
	})
	if err != nil {
		return err
	}
	lineBytes = append(lineBytes, '\n')

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, storeFileMode)
	if err != nil {
		return fmt.Errorf("p2pwire: open store file: %w", err)
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return fmt.Errorf("p2pwire: stat store file: %w", statErr)
	}
	origSize := info.Size()

	writeFn := s.writeFn
	if writeFn == nil {
		writeFn = func(file *os.File, b []byte) (int, error) {
			return file.Write(b)
		}
	}
	n, wErr := writeFn(f, lineBytes)
	if wErr != nil || n != len(lineBytes) {
		_ = f.Truncate(origSize)
		_ = f.Close()
		if wErr == nil {
			wErr = io.ErrShortWrite
		}
		return fmt.Errorf("p2pwire: write store file: %w", wErr)
	}
	if cErr := f.Close(); cErr != nil {
		return fmt.Errorf("p2pwire: close store file: %w", cErr)
	}
	return os.Chmod(path, storeFileMode)
}

// ReadAll decrypts and returns all raw JSON records for sessionID, refusing
// files with permissive modes or corrupted AEAD tags.
func (s *LocalStore) ReadAll(sessionID string) ([][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cleanID, path, err := s.sessionFile(sessionID)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, ErrStorePermission
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	aad := []byte("p2p-store-v1:" + cleanID)
	var out [][]byte
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var el encryptedLine
		if err := json.Unmarshal([]byte(line), &el); err != nil {
			return nil, ErrStoreCorrupt
		}
		nonce, err := base64.StdEncoding.DecodeString(el.N)
		if err != nil {
			return nil, ErrStoreCorrupt
		}
		ct, err := base64.StdEncoding.DecodeString(el.C)
		if err != nil {
			return nil, ErrStoreCorrupt
		}
		plain, err := e2ee.OpenAEAD(s.key[:], nonce, ct, aad)
		if err != nil {
			return nil, ErrStoreCorrupt
		}
		out = append(out, plain)
	}
	return out, nil
}
