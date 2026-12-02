//go:build !windows

package p2pcrypto

import (
	"fmt"
	"os"
	"syscall"
)

func createPrivateTempFile(dir, pattern string) (*os.File, error) {
	// On Unix, os.CreateTemp creates the file with O_RDWR|O_CREATE|O_EXCL and
	// mode 0600 (subject only to umask, so never more permissive than 0600).
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, fmt.Errorf("p2pcrypto: create temp private file: %w", err)
	}
	// Enforce 0600 on the open descriptor in case a restrictive umask altered
	// owner permissions.
	if err := f.Chmod(IdentityFileMode); err != nil {
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
		return nil, fmt.Errorf("p2pcrypto: chmod private file: %w", err)
	}
	return f, nil
}

func replacePrivateFile(tmpPath, dstPath string) error {
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return fmt.Errorf("p2pcrypto: install private file: %w", err)
	}
	return nil
}

func isSharingViolation(error) bool {
	return false
}

// checkPrivateFileHandle verifies on the already-open file handle that the
// file is a regular file owned by the current effective UID with no group or
// world permission bits set.
func checkPrivateFileHandle(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("p2pcrypto: stat private file: %w", err)
	}
	return checkUnixFileInfo(info, uint32(os.Geteuid()))
}

func checkUnixFileInfo(info os.FileInfo, wantUID uint32) error {
	if !info.Mode().IsRegular() {
		return ErrInsecureFileMode
	}
	if info.Mode().Perm()&0o077 != 0 {
		return ErrInsecureFileMode
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return ErrInsecureFileMode
	}
	if st.Uid != wantUID {
		return ErrInsecureFileMode
	}
	return nil
}
