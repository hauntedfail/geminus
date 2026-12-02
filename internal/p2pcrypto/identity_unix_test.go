//go:build !windows

package p2pcrypto

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestUnixPrivateFileHandleEnforcement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.key")
	want := []byte("top-secret-key-material")

	if err := WritePrivateFileAtomic(path, want); err != nil {
		t.Fatalf("WritePrivateFileAtomic: %v", err)
	}

	got, err := ReadPrivateFileChecked(path)
	if err != nil {
		t.Fatalf("ReadPrivateFileChecked valid file: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ReadPrivateFileChecked content mismatch: got %q, want %q", got, want)
	}

	// Non-regular file (directory) must be rejected with ErrInsecureFileMode.
	if _, err := ReadPrivateFileChecked(dir); err != ErrInsecureFileMode {
		t.Fatalf("ReadPrivateFileChecked(dir) = %v, want ErrInsecureFileMode", err)
	}
	if _, err := LoadIdentity(dir); err != ErrInsecureFileMode {
		t.Fatalf("LoadIdentity(dir) = %v, want ErrInsecureFileMode", err)
	}
	// Character device (/dev/null) is also a non-regular file and must be rejected.
	if _, err := ReadPrivateFileChecked("/dev/null"); err != ErrInsecureFileMode {
		t.Fatalf("ReadPrivateFileChecked(/dev/null) = %v, want ErrInsecureFileMode", err)
	}

	// Permissive mode (0640 / 0644) must be rejected.
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPrivateFileChecked(path); err != ErrInsecureFileMode {
		t.Fatalf("ReadPrivateFileChecked(0640) = %v, want ErrInsecureFileMode", err)
	}

	// Restore 0600 and verify owner UID check rejects mismatched owner.
	if err := os.Chmod(path, IdentityFileMode); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkUnixFileInfo(info, uint32(os.Geteuid())); err != nil {
		t.Fatalf("checkUnixFileInfo(current euid) failed: %v", err)
	}
	if err := checkUnixFileInfo(info, uint32(os.Geteuid())+1); err != ErrInsecureFileMode {
		t.Fatalf("checkUnixFileInfo(wrong uid) = %v, want ErrInsecureFileMode", err)
	}

	// Verify handle-based check inspects the already-open descriptor, not a
	// subsequently swapped directory entry at the same path.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	decoy := filepath.Join(dir, "decoy.key")
	if err := os.WriteFile(decoy, []byte("world-readable-decoy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(decoy, path); err != nil {
		t.Fatal(err)
	}
	// The open handle still points to the original 0600 inode -> must pass.
	if err := checkPrivateFileHandle(f); err != nil {
		t.Fatalf("checkPrivateFileHandle on original 0600 handle failed after path swap: %v", err)
	}
	// Opening the swapped path now sees the 0644 decoy -> must fail.
	if _, err := ReadPrivateFileChecked(path); err != ErrInsecureFileMode {
		t.Fatalf("ReadPrivateFileChecked after path swap to 0644 decoy = %v, want ErrInsecureFileMode", err)
	}
}
